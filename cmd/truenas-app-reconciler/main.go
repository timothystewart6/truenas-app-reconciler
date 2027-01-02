// Command truenas-app-reconciler is the minimal one-shot entry point for the
// reconciler library. One invocation reconciles one explicitly declared app,
// or in batch mode every app discovered under a desired Compose directory for
// one TrueNAS machine: it compares the desired Compose file and any
// additionally managed non-secret files against the TrueNAS target, repairs
// drift through the supported middleware API, verifies the result, prints a
// human-readable outcome, and exits nonzero on failure.
//
// Credentials and deployment-time variable values are injected at runtime
// through the environment and are never accepted as flags, never logged, and
// redacted from any error output. Compose documents may reference environment
// variables with Compose interpolation; the command resolves them at the
// invocation boundary, escapes every dollar sign for deploy-stable re-parsing
// on TrueNAS, and stores the rendered form (see docs/entrypoint.md). The
// reconciler's own TRUENAS_* connection variables are reserved and may never
// be referenced from a Compose document. Externally managed secret files stay
// under the operator's delivery mechanism, which signals a new revision
// through the atomic marker file described in docs/entrypoint.md. The command
// is packaged into a minimal non-root container, and a documented Doco CD
// mapping schedules it; see docs/packaging.md and docs/dococd.md.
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
	"time"

	"github.com/timothystewart6/truenas-app-reconciler/internal/batch"
	"github.com/timothystewart6/truenas-app-reconciler/internal/interp"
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

// reservedInterpVars are the variables a Compose document may never
// reference: they carry the reconciler's own connection credentials, so
// interpolating one would write a credential into the stored file. Any
// reference is a usage error reported before any TrueNAS call.
var reservedInterpVars = map[string]bool{
	"TRUENAS_URL":               true,
	"TRUENAS_USERNAME":          true,
	"TRUENAS_API_KEY":           true,
	"TRUENAS_TRANSFER_API_KEY":  true,
	"TRUENAS_TRANSFER_USERNAME": true,
	"TRUENAS_API_VERSION":       true,
}

const usageText = `Usage: truenas-app-reconciler -app NAME -path DEST -compose FILE [flags]

Reconcile one TrueNAS custom app against one desired Compose file and any
additional managed non-secret files, then exit. In batch mode, reconcile
every app discovered under a desired Compose directory for one TrueNAS
machine, then exit with one aggregate outcome.

Flags:
  -app string                  TrueNAS app name to reconcile (required)
  -path string                 absolute dataset path of the managed Compose file (required)
  -compose string              local path of the desired Compose file (required)
  -managed-file DEST=SOURCE    additionally managed non-secret file, DEST is the
                               absolute dataset path and SOURCE a local file; repeatable
  -allowed-root string         optional dataset root every managed path must live under
  -apps-dir string             batch mode: directory of per-app desired Compose files,
                               one <name>/compose.yaml per app (required with
                               -destination-root)
  -destination-root string     batch mode: absolute dataset root each discovered app's
                               Compose file maps under (required with -apps-dir)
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

Deploy-time variable injection:
Compose files may reference environment variables with Compose interpolation
($VAR, ${VAR}, ${VAR:-default}, ${VAR:?required}, and the other documented
forms). Variables resolve from the process environment at invocation time,
every dollar sign in the result is escaped so the TrueNAS-side re-parse is an
identity, and the rendered form is what gets stored and digested. The
TRUENAS_* connection variables above are reserved and may never be referenced.
A missing required variable, a reserved reference, or a malformed expression
exits 2 before any TrueNAS call; an unset plain variable warns and blanks.
Managed files (-managed-file) are managed verbatim and never interpolated.
See docs/entrypoint.md.

Batch mode (-apps-dir with -destination-root) discovers every
<apps-dir>/<name>/compose.yaml offline, maps it to app NAME and destination
<destination-root>/<name>/compose.yaml, and reconciles each app through the
same one-shot semantics, sharing one client and one inventory scan. It cannot
be mixed with single-app flags (-app, -path, -compose, -managed-file,
-external-revision-marker) or -allowed-root; batch mode enforces the
canonical destination root. Unsafe or incomplete batch input (symlinks,
non-regular files, duplicate destinations, empty discovery, unreadable scan)
exits 2 before any TrueNAS call; an empty or malformed per-app Compose file or
an invalid variable expression rejects only that app, keeps its last good
file, and exits 1.

Connection settings come from the environment, never from flags:
  TRUENAS_URL                  TrueNAS base URL, for example https://truenas.example
  TRUENAS_USERNAME             account the app API key belongs to
  TRUENAS_API_KEY              app identity API key (APPS_READ, APPS_WRITE;
                               batch mode also requires DOCKER_READ)
  TRUENAS_TRANSFER_API_KEY     optional FULL_ADMIN transfer identity key; defaults to the app key
  TRUENAS_TRANSFER_USERNAME    optional transfer account; defaults to TRUENAS_USERNAME
  TRUENAS_API_VERSION          optional pinned API version, for example 25.10.5

Exit codes: 0 converged or a reported maintenance pause, 1 reconcile failed, deferred, or cancelled, 2 invalid invocation or unsafe batch input.`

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
	os.Exit(run(ctx, os.Stdout, os.Stderr, os.Args[1:], os.Getenv, os.Environ))
}

// run executes one reconcile invocation and returns the process exit code.
// It is split from main so tests can drive the real entry point end to end
// against a local fake API with injectable streams and environment. A nil
// environ means no variables are available for interpolation.
func run(ctx context.Context, stdout, stderr io.Writer, args []string, getenv func(string) string, environ func() []string) int {
	fs := flag.NewFlagSet("truenas-app-reconciler", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usageText) }
	var managed managedFileFlag
	appName := fs.String("app", "", "TrueNAS app name to reconcile")
	destPath := fs.String("path", "", "absolute dataset path of the managed Compose file")
	composeSrc := fs.String("compose", "", "local path of the desired Compose file")
	fs.Var(&managed, "managed-file", "additional managed non-secret file as DEST=SOURCE")
	allowedRoot := fs.String("allowed-root", "", "optional dataset root for every managed path")
	appsDir := fs.String("apps-dir", "", "batch mode: directory of per-app desired Compose files")
	destRoot := fs.String("destination-root", "", "batch mode: absolute dataset root for discovered apps")
	lockDir := fs.String("lock-dir", "", "optional runner-local cross-process exclusion lock directory")
	maintenancePause := fs.Bool("maintenance-pause", false, "operator maintenance hold: make no changes and exit")
	markerPath := fs.String("external-revision-marker", "", "atomic external revision marker published by the delivery process")
	settleTimeout := fs.Duration("settle-timeout", 0, "optional bound on waiting for a transitional app to settle")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	// Mode gating: single-app mode and batch mode are exclusive, and batch
	// mode needs both of its flags. An incomplete or mixed invocation is a
	// usage error reported before any TrueNAS call.
	batchRequested := *appsDir != "" || *destRoot != ""
	singleRequested := *appName != "" || *destPath != "" || *composeSrc != "" || len(managed) > 0 || *markerPath != ""
	if batchRequested && singleRequested {
		fmt.Fprintln(stderr, "reconcile: batch mode (-apps-dir/-destination-root) cannot be mixed with single-app flags")
		fs.Usage()
		return exitUsage
	}
	if batchRequested {
		if *appsDir == "" || *destRoot == "" {
			fmt.Fprintln(stderr, "reconcile: -apps-dir and -destination-root are both required for batch mode")
			fs.Usage()
			return exitUsage
		}
		if *allowedRoot != "" {
			fmt.Fprintln(stderr, "reconcile: -allowed-root is single-app mode only; batch mode enforces -destination-root")
			fs.Usage()
			return exitUsage
		}
		return runBatch(ctx, stdout, stderr, getenv, *appsDir, *destRoot, *lockDir, *maintenancePause, *settleTimeout, environ)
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
	// Deployment-time variable injection happens at this invocation boundary:
	// every variable reference in the desired document is resolved from the
	// process environment, every dollar sign in the result is escaped so the
	// TrueNAS-side re-parse is an identity, and the rendered bytes are what
	// get compared, stored, and digested. An invalid expression, a missing
	// required variable, or a reserved reference is a usage error reported
	// before any TrueNAS call. Managed files are not interpolated: like
	// Compose env_file content, they are managed verbatim.
	interpEnv := interpEnvFrom(environ)
	rendered, err := interp.Render(desired, interpEnv, reservedInterpVars)
	if err != nil {
		fmt.Fprintf(stderr, "reconcile: %v\n", err)
		return exitUsage
	}
	for _, w := range rendered.Warnings {
		fmt.Fprintf(stderr, "reconcile: warning: %s\n", w)
	}
	desired = rendered.Rendered
	// Resolved variable values join the credential redaction set, so an
	// upstream error that echoed one cannot leak it into outcome output.
	secrets := append([]string{apiKey, transferKey}, referencedValues(interpEnv, rendered.Referenced)...)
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
		// Render evidence is the classification: any variable reference in
		// the desired document, resolved or warned-unset, makes the rendered
		// Compose potentially secret-capable, so the destination takes the
		// protection flow. A document with no references renders to its
		// authored bytes and stays ordinary.
		SecretCapable: len(rendered.Referenced) > 0,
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
		fmt.Fprintf(stderr, "reconcile: %s\n", redact(err.Error(), secrets...))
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
			fmt.Fprintf(stderr, "reconcile: cancelled: app %q: %s\n", *appName, redact(strings.TrimSpace(err.Error()), secrets...))
			return exitFailed
		}
		fmt.Fprintf(stderr, "reconcile: failed: app %q: %s\n", *appName, redact(strings.TrimSpace(err.Error()), secrets...))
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

// runBatch executes one batch invocation: discover every managed app offline,
// validate the invocation, honor a maintenance pause, take the runner-local
// exclusion locks, then reconcile every discovered app through one shared
// client and one paged inventory scan, and print one aggregate outcome.
func runBatch(ctx context.Context, stdout, stderr io.Writer, getenv func(string) string, appsDir, destRoot, lockDir string, maintenancePause bool, settleTimeout time.Duration, environ func() []string) int {
	baseURL := getenv("TRUENAS_URL")
	username := getenv("TRUENAS_USERNAME")
	apiKey := getenv("TRUENAS_API_KEY")
	transferKey := getenv("TRUENAS_TRANSFER_API_KEY")
	if baseURL == "" || username == "" || apiKey == "" {
		fmt.Fprintln(stderr, "reconcile: TRUENAS_URL, TRUENAS_USERNAME, and TRUENAS_API_KEY must be set in the environment")
		return exitUsage
	}
	// Discovery is fully offline and fail-safe: unsafe or incomplete batch
	// input aborts before any TrueNAS call, and per-app input problems,
	// including invalid variable expressions, reject only that app while the
	// rest of the scan continues. Every app's Compose document is rendered
	// with deployment-time variable injection at this same boundary.
	interpEnv := interpEnvFrom(environ)
	disc, err := batch.Discover(appsDir, destRoot, interpEnv, reservedInterpVars)
	if err != nil {
		fmt.Fprintf(stderr, "reconcile: %s\n", err)
		return exitUsage
	}
	for _, w := range disc.Warnings {
		fmt.Fprintf(stderr, "reconcile: warning: %s\n", w)
	}
	secrets := append([]string{apiKey, transferKey}, referencedValues(interpEnv, disc.ReferencedVars)...)
	// A maintenance pause is an explicit operator hold: the pass reads no app
	// state and changes nothing, and reports the pause as a success distinct
	// from convergence. Rejected apps are input failures and are reported
	// instead of being masked by the pause exit.
	if maintenancePause {
		if len(disc.Rejected) > 0 {
			// A paused run never reaches the outcome printer, so rejected
			// apps are reported once, here.
			for _, rej := range disc.Rejected {
				fmt.Fprintf(stderr, "reconcile: rejected: app %q: %s\n", rej.Name, rej.Err)
			}
			fmt.Fprintf(stderr, "reconcile: batch paused, but %d discovered app(s) were rejected as invalid input\n", len(disc.Rejected))
			return exitFailed
		}
		fmt.Fprintf(stdout, "paused: batch of %d discovered apps is under a maintenance pause; no files were written and no app state was changed\n", len(disc.Targets))
		return exitOK
	}
	// Cross-process exclusion is a caller precondition of the library. When a
	// lock directory is configured, take the runner-local flock(2) locks for
	// every discovered target here, in one globally sorted order shared by
	// every invocation on the runner, before any TrueNAS call.
	releaseLocks, err := acquireBatchLocks(ctx, lockDir, targetsOf(disc))
	if err != nil {
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "reconcile: batch cancelled: %s\n", ctx.Err())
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

	recOpts := reconcile.Options{
		AllowedRoot:   destRoot,
		SettleTimeout: settleTimeout,
	}
	res, runErr := batch.Run(ctx, client, disc, recOpts, batch.Options{})
	printBatchOutcome(stdout, stderr, res, secrets...)
	if runErr != nil {
		if ctx.Err() != nil {
			fmt.Fprintf(stderr, "reconcile: batch cancelled: %s\n", ctx.Err())
			return exitFailed
		}
		fmt.Fprintf(stderr, "reconcile: batch failed: %s\n", redact(strings.TrimSpace(runErr.Error()), secrets...))
		return exitFailed
	}
	if ctx.Err() != nil {
		fmt.Fprintf(stderr, "reconcile: batch cancelled: %s\n", ctx.Err())
		return exitFailed
	}
	if res.Outstanding() {
		return exitFailed
	}
	return exitOK
}

// targetsOf extracts the reconcile targets from a discovery result.
func targetsOf(disc batch.Discovery) []reconcile.Target {
	targets := make([]reconcile.Target, 0, len(disc.Targets))
	for _, dt := range disc.Targets {
		targets = append(targets, dt.Target)
	}
	return targets
}

// printBatchOutcome prints the batch log: one line per app that was applied,
// deferred, failed, rejected, or never attempted, and one final summary line
// with the counts and elapsed time. Unchanged detail stays out of the log and
// is counted in the summary, so a steady-state batch of 60 apps stays quiet.
// File content and credentials never appear in any line.
func printBatchOutcome(stdout, stderr io.Writer, res batch.Result, secrets ...string) {
	counts := res.Counts()
	for _, o := range res.Outcomes {
		switch o.Status {
		case batch.StatusApplied:
			for _, a := range o.Actions {
				fmt.Fprintf(stdout, "applied: app %q: %s %s\n", o.App, a.Kind, actionDetail(a))
			}
			fmt.Fprintf(stdout, "converged: app %q reconciled, final state %s\n", o.App, o.FinalState)
			if o.RuntimeCheckSkipped != "" {
				fmt.Fprintf(stdout, "note: app %q runtime container verification was skipped: %s\n", o.App, o.RuntimeCheckSkipped)
			}
		case batch.StatusDeferred:
			fmt.Fprintf(stderr, "deferred: app %q: %s\n", o.App, redact(strings.TrimSpace(o.Err.Error()), secrets...))
		case batch.StatusFailed:
			fmt.Fprintf(stderr, "failed: app %q: %s\n", o.App, redact(strings.TrimSpace(o.Err.Error()), secrets...))
		case batch.StatusRejected:
			fmt.Fprintf(stderr, "rejected: app %q: %s\n", o.App, redact(strings.TrimSpace(o.Err.Error()), secrets...))
		case batch.StatusUnattempted:
			if o.Err != nil {
				fmt.Fprintf(stderr, "not attempted: app %q: %s\n", o.App, redact(strings.TrimSpace(o.Err.Error()), secrets...))
			} else {
				fmt.Fprintf(stderr, "not attempted: app %q: the run stopped before this app\n", o.App)
			}
		case batch.StatusConverged:
			// Unchanged detail stays at debug level: converged apps are
			// counted in the summary and never logged individually, but a
			// skipped runtime check is always disclosed, exactly as in
			// single-app mode, so a converged outcome can never imply a
			// detailed runtime verification that did not happen.
			if o.RuntimeCheckSkipped != "" {
				fmt.Fprintf(stdout, "note: app %q runtime container verification was skipped: %s\n", o.App, o.RuntimeCheckSkipped)
			}
		}
	}
	fmt.Fprintf(stdout, "batch: %d apps in %s: %d converged, %d applied, %d deferred, %d rejected, %d failed, %d not attempted\n",
		len(res.Outcomes), res.Elapsed.Round(10*time.Millisecond),
		counts[batch.StatusConverged], counts[batch.StatusApplied], counts[batch.StatusDeferred],
		counts[batch.StatusRejected], counts[batch.StatusFailed], counts[batch.StatusUnattempted])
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

// interpEnvFrom builds the deployment-time interpolation variable map from the
// process environment. A nil environ means no variables are available, so
// every reference is unset: plain references warn and blank, required
// references fail the invocation.
func interpEnvFrom(environ func() []string) map[string]string {
	if environ == nil {
		return nil
	}
	return interp.FromEnv(environ())
}

// referencedValues returns the resolved values of the named variables so the
// outcome printer can redact them alongside the API credentials. Each value is
// added in both its raw form and its dollar-escaped form, because the rendered
// document stores the escaped form and an upstream error can echo either one;
// a raw-only set would miss the escaped bytes the stored file actually carries.
// Empty values are skipped: they redact nothing.
func referencedValues(env map[string]string, names []string) []string {
	var values []string
	for _, name := range names {
		value, ok := env[name]
		if !ok || value == "" {
			continue
		}
		values = append(values, value)
		if escaped := interp.EscapeDollars(value); escaped != value {
			values = append(values, escaped)
		}
	}
	return values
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
