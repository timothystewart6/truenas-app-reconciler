// Command truenas-app-reconciler is the minimal one-shot entry point for the
// reconciler library. One invocation reconciles one explicitly declared app:
// it compares the desired Compose file and any additionally managed non-secret
// files against the TrueNAS target, repairs drift through the supported
// middleware API, verifies the result, prints a human-readable outcome, and
// exits nonzero on failure.
//
// Credentials are injected at runtime through the environment and are never
// accepted as flags, never logged, and redacted from any error output. The
// command never reads or writes secret values: externally managed secrets stay
// under the operator's delivery mechanism, which signals a new revision through
// the atomic marker file described in docs/entrypoint.md. The command is
// packaged into a minimal non-root container, and a documented Doco CD mapping
// schedules it; see docs/packaging.md and docs/dococd.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/timothystewart6/truenas-app-reconciler/internal/reconcile"
	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

// Exit codes. Zero means the target is verified converged or a maintenance
// pause was reported without any change, one means the reconcile failed
// against TrueNAS or was cancelled, and two means the invocation itself was
// invalid (bad flags, missing configuration, or an unreadable local input
// file) before any TrueNAS call.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

const usageText = `Usage: truenas-app-reconciler -app NAME -path DEST -compose FILE [flags]

Reconcile one TrueNAS custom app against one desired Compose file and any
additional managed non-secret files, then exit.

Flags:
  -app string                  TrueNAS app name to reconcile (required)
  -path string                 absolute dataset path of the managed Compose file (required)
  -compose string              local path of the desired Compose file (required)
  -managed-file DEST=SOURCE    additionally managed non-secret file, DEST is the
                               absolute dataset path and SOURCE a local file; repeatable
  -allowed-root string         optional dataset root every managed path must live under
  -maintenance-pause           operator maintenance hold: perform no writes
                               and no app mutations, report the pause, and exit 0
  -lock-dir string             optional runner-local directory for cross-process
                               exclusion locks (one flock(2) per app name and
                               per managed path, shared by every invocation on
                               one runner)
  -external-revision-marker string
                               optional path of the atomic external revision marker
                               published by the delivery process (see docs/entrypoint.md)
  -settle-timeout duration     optional bound on waiting for a transitional app to settle

Connection settings come from the environment, never from flags:
  TRUENAS_URL                  TrueNAS base URL, for example https://truenas.example
  TRUENAS_USERNAME             account the app API key belongs to
  TRUENAS_API_KEY              app identity API key (APPS_READ, APPS_WRITE)
  TRUENAS_TRANSFER_API_KEY     optional FULL_ADMIN transfer identity key; defaults to the app key
  TRUENAS_TRANSFER_USERNAME    optional transfer account; defaults to TRUENAS_USERNAME
  TRUENAS_API_VERSION          optional pinned API version, for example 25.10.5

Exit codes: 0 converged or a reported maintenance pause, 1 reconcile failed or cancelled, 2 invalid invocation.`

// managedFileFlag collects repeated -managed-file DEST=SOURCE values.
type managedFileFlag []string

func (m *managedFileFlag) String() string { return strings.Join(*m, ",") }

func (m *managedFileFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Stdout, os.Stderr, os.Args[1:], os.Getenv))
}

// run executes one reconcile invocation and returns the process exit code.
// It is split from main so tests can drive the real entry point end to end
// against a local fake API with injectable streams and environment.
func run(ctx context.Context, stdout, stderr io.Writer, args []string, getenv func(string) string) int {
	fs := flag.NewFlagSet("truenas-app-reconciler", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usageText) }
	var managed managedFileFlag
	appName := fs.String("app", "", "TrueNAS app name to reconcile")
	destPath := fs.String("path", "", "absolute dataset path of the managed Compose file")
	composeSrc := fs.String("compose", "", "local path of the desired Compose file")
	fs.Var(&managed, "managed-file", "additional managed non-secret file as DEST=SOURCE")
	allowedRoot := fs.String("allowed-root", "", "optional dataset root for every managed path")
	lockDir := fs.String("lock-dir", "", "optional runner-local cross-process exclusion lock directory")
	maintenancePause := fs.Bool("maintenance-pause", false, "operator maintenance hold: make no changes and exit")
	markerPath := fs.String("external-revision-marker", "", "atomic external revision marker published by the delivery process")
	settleTimeout := fs.Duration("settle-timeout", 0, "optional bound on waiting for a transitional app to settle")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *appName == "" || *destPath == "" || *composeSrc == "" {
		fmt.Fprintln(stderr, "reconcile: -app, -path, and -compose are required")
		fs.Usage()
		return exitUsage
	}

	baseURL := getenv("TRUENAS_URL")
	username := getenv("TRUENAS_USERNAME")
	apiKey := getenv("TRUENAS_API_KEY")
	transferKey := getenv("TRUENAS_TRANSFER_API_KEY")
	if baseURL == "" || username == "" || apiKey == "" {
		fmt.Fprintln(stderr, "reconcile: TRUENAS_URL, TRUENAS_USERNAME, and TRUENAS_API_KEY must be set in the environment")
		return exitUsage
	}

	desired, err := os.ReadFile(*composeSrc)
	if err != nil {
		fmt.Fprintf(stderr, "reconcile: read desired Compose file: %v\n", err)
		return exitUsage
	}
	files, code := readManagedFiles(managed, stderr)
	if code != exitOK {
		return code
	}
	external := readExternalMarker(*markerPath, stderr)

	target := reconcile.Target{
		AppName:  *appName,
		Path:     *destPath,
		Files:    files,
		External: external,
	}
	// Validate the target through the library's single source of truth before
	// constructing a client, so an invalid target is a usage error reported
	// before any TrueNAS call.
	opts := reconcile.Options{
		AllowedRoot:   *allowedRoot,
		SettleTimeout: *settleTimeout,
	}
	if err := target.Validate(opts); err != nil {
		fmt.Fprintf(stderr, "%s\n", err)
		return exitUsage
	}
	// A maintenance pause is an explicit operator hold: the pass changes
	// nothing (no file writes, no create, no redeploy) and reports the pause
	// as a success distinct from convergence. It runs after the ordinary
	// invocation validation, so an invalid invocation still exits 2 before any
	// TrueNAS call, and it never reads app state or claims drift.
	if *maintenancePause {
		fmt.Fprintf(stdout, "paused: app %q is under a maintenance pause; no files were written and no app state was changed\n", target.AppName)
		return exitOK
	}
	// Cross-process exclusion is a caller precondition of the library. When a
	// lock directory is configured, take the runner-local flock(2) locks here,
	// in the library's fixed order, before any TrueNAS call.
	releaseLocks, err := acquireLocks(ctx, *lockDir, target)
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "reconcile: cancelled: app %q: %s\n", *appName, ctx.Err())
			return exitFailed
		}
		fmt.Fprintf(stderr, "reconcile: %s\n", err)
		return exitUsage
	}
	defer releaseLocks()
	client, err := truenas.New(truenas.Config{
		BaseURL:    baseURL,
		APIVersion: getenv("TRUENAS_API_VERSION"),
		App:        truenas.Identity{Username: username, APIKey: apiKey},
		Transfer:   truenas.Identity{Username: getenv("TRUENAS_TRANSFER_USERNAME"), APIKey: transferKey},
	})
	if err != nil {
		fmt.Fprintf(stderr, "reconcile: %s\n", redact(err.Error(), apiKey, transferKey))
		return exitUsage
	}
	defer client.Close()

	reconciler := reconcile.New(client, opts)
	res, err := reconciler.Reconcile(ctx, target, desired)
	if err != nil {
		// Cancellation is a failed run: report it distinctly so an operator or
		// scheduler can tell an interrupted pass from a TrueNAS-side failure.
		// Either way the applied state was not claimed, and a later invocation
		// recovers through the durable pending claim.
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "reconcile: cancelled: app %q: %s\n", *appName, redact(strings.TrimSpace(err.Error()), apiKey, transferKey))
			return exitFailed
		}
		fmt.Fprintf(stderr, "reconcile: failed: app %q: %s\n", *appName, redact(strings.TrimSpace(err.Error()), apiKey, transferKey))
		return exitFailed
	}

	if len(res.Actions) == 0 {
		fmt.Fprintf(stdout, "converged: app %q already matches the desired state (state %s), no changes\n", target.AppName, res.FinalState)
		if res.RuntimeCheckSkipped != "" {
			fmt.Fprintf(stdout, "note: runtime container verification was skipped: %s\n", res.RuntimeCheckSkipped)
		}
	} else {
		for _, a := range res.Actions {
			fmt.Fprintf(stdout, "applied: %s %s\n", a.Kind, actionDetail(a))
		}
		fmt.Fprintf(stdout, "converged: app %q reconciled, final state %s\n", target.AppName, res.FinalState)
	}
	return exitOK
}

// actionDetail renders the human-readable target of one action. It never
// includes file content.
func actionDetail(a reconcile.Action) string {
	switch a.Kind {
	case reconcile.CreateAppAction:
		return a.App
	default:
		if a.Path != "" {
			return a.Path
		}
		return a.App
	}
}

// readManagedFiles reads each DEST=SOURCE declaration into a managed file.
func readManagedFiles(decls []string, stderr io.Writer) ([]reconcile.ManagedFile, int) {
	var files []reconcile.ManagedFile
	for _, decl := range decls {
		dest, source, ok := strings.Cut(decl, "=")
		if !ok || dest == "" || source == "" {
			fmt.Fprintf(stderr, "reconcile: -managed-file must be DEST=SOURCE, got %q\n", decl)
			return nil, exitUsage
		}
		content, err := os.ReadFile(source)
		if err != nil {
			fmt.Fprintf(stderr, "reconcile: read managed file source %q: %v\n", source, err)
			return nil, exitUsage
		}
		files = append(files, reconcile.ManagedFile{Path: dest, Content: content})
	}
	return files, exitOK
}

// readExternalMarker maps the documented operator-delivery marker onto the
// reconciler's external signal at the invocation boundary. The delivery process
// publishes an opaque non-secret revision by atomically replacing the marker
// file (write-to-temp-then-rename) with the revision string as its whole
// content, only after the revision's values reached TrueNAS. The signal is
// complete exactly when the marker exists and carries a non-empty trimmed
// revision. An absent, unreadable, or empty marker is no signal, so a periodic
// run without delivery never triggers an apply. The library never reads the
// marker itself.
func readExternalMarker(markerPath string, stderr io.Writer) reconcile.ExternalSignal {
	if markerPath == "" {
		return reconcile.ExternalSignal{}
	}
	content, err := os.ReadFile(markerPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			// A present but unreadable marker is reported and treated as no
			// signal rather than failing the run, since an unreadable marker
			// must never trigger an apply either.
			fmt.Fprintf(stderr, "reconcile: external revision marker %q is unreadable, treating it as no signal: %v\n", markerPath, err)
		}
		return reconcile.ExternalSignal{}
	}
	revision := strings.TrimSpace(string(content))
	if revision == "" {
		return reconcile.ExternalSignal{}
	}
	return reconcile.ExternalSignal{Revision: revision, Delivered: true}
}

// redact removes known secret values from a message so an upstream error can
// never echo a credential into the outcome or failure output.
func redact(s string, secrets ...string) string {
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[redacted]")
		}
	}
	return s
}
