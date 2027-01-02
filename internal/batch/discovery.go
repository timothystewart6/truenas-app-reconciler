// Package batch runs one reconciler invocation across every managed app
// discovered under a desired Compose directory, for one TrueNAS machine.
// Discovery is offline and fail-safe: unsafe or incomplete batch input aborts
// the whole run before any TrueNAS call, while per-app input problems reject
// only that app and leave its last good file untouched. Each accepted app
// then goes through the same one-shot reconcile core as single-app mode, so
// every per-app decision (ownership, settle, pending claims, runtime repair,
// deferral) is unchanged; batch mode adds the shared inventory, bounded
// concurrency, serialized mutations, and one aggregate outcome.
package batch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/timothystewart6/truenas-app-reconciler/internal/interp"
	"github.com/timothystewart6/truenas-app-reconciler/internal/reconcile"
	"gopkg.in/yaml.v3"
)

// composeFileName is the per-app desired Compose file name. Each managed app
// stays in its own standard Compose file so Renovate can find the images, and
// the directory name is the TrueNAS app name; there is no second inventory.
const composeFileName = "compose.yaml"

// DiscoveredTarget is one managed app discovered offline: the validated
// reconcile target plus its desired Compose bytes in rendered form, so
// comments, line endings, and resolved variable values survive to the target.
type DiscoveredTarget struct {
	Target  reconcile.Target
	Desired []byte
}

// RejectedApp records a per-app input rejected during discovery. The app's
// last good file on the TrueNAS target is never touched: the rejection
// happens before any upload, and the rest of the batch continues.
type RejectedApp struct {
	Name string
	Err  error
}

// Discovery is the offline result of scanning the desired directory. Targets
// are in sorted app-name order; Rejected lists the per-app input rejections,
// also in sorted order. Warnings carries one app-qualified line per unset
// variable reference met while rendering, and ReferencedVars lists every
// variable name any accepted app referenced, sorted and deduplicated, so the
// caller can redact resolved values from outcome output.
type Discovery struct {
	Targets        []DiscoveredTarget
	Rejected       []RejectedApp
	Warnings       []string
	ReferencedVars []string
}

// Discover scans appsDir one level deep and maps every
// <apps-dir>/<name>/compose.yaml to the app name and the destination
// <dest-root>/<name>/compose.yaml, rendering deployment-time variable
// references in each desired Compose document against env before validation.
// reserved names the variables no document may reference. It is fully
// offline: no TrueNAS call is made and no file is written.
//
// The scan fails as a whole, before any mutation, on unsafe or incomplete
// input: a relative or unreadable apps-dir, a symlinked app directory or
// Compose file, a non-regular Compose file, duplicate destinations, or an
// empty discovery. Per-app input problems (an invalid app name, an empty or
// malformed desired Compose document, an invalid variable expression) reject
// only that app into Rejected, keeping its last good file, and the scan
// continues, so one bad app never blocks the other 59.
func Discover(appsDir, destRoot string, env map[string]string, reserved map[string]bool) (Discovery, error) {
	var disc Discovery
	var referenced []string
	appsDir = filepath.Clean(appsDir)
	destRoot = filepath.Clean(destRoot)
	if !filepath.IsAbs(appsDir) {
		return disc, fmt.Errorf("batch: apps-dir must be an absolute path, got %q", appsDir)
	}
	if !filepath.IsAbs(destRoot) {
		return disc, fmt.Errorf("batch: destination-root must be an absolute path, got %q", destRoot)
	}
	entries, err := os.ReadDir(appsDir)
	if err != nil {
		return disc, fmt.Errorf("batch: read desired directory %q: %w", appsDir, err)
	}
	seenDest := map[string]string{}
	candidates := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.Type()&fs.ModeSymlink != 0 {
			return disc, fmt.Errorf("batch: %q is a symlink; batch discovery rejects symlinked app directories", name)
		}
		if !entry.IsDir() {
			// Only one level of app directories is managed. Stray top-level
			// files are not apps and are ignored, never reconciled.
			continue
		}
		composeLocal := filepath.Join(appsDir, name, composeFileName)
		info, err := os.Lstat(composeLocal)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				// A directory without a desired Compose file is not a
				// managed app; it is left alone, never inferred as anything.
				continue
			}
			return disc, fmt.Errorf("batch: inspect %q: %w", composeLocal, err)
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return disc, fmt.Errorf("batch: %q is a symlink; batch discovery rejects symlinked Compose files", composeLocal)
		}
		if !info.Mode().IsRegular() {
			return disc, fmt.Errorf("batch: %q is not a regular file; batch discovery rejects non-regular Compose files", composeLocal)
		}
		candidates++
		desired, err := os.ReadFile(composeLocal)
		if err != nil {
			return disc, fmt.Errorf("batch: read %q: %w", composeLocal, err)
		}
		// Deployment-time variable injection happens at this offline boundary:
		// the rendered, deploy-stable bytes are what gets validated, uploaded,
		// and digested. An invalid expression rejects only this app.
		rendered, err := interp.Render(desired, env, reserved)
		if err != nil {
			disc.Rejected = append(disc.Rejected, RejectedApp{Name: name, Err: fmt.Errorf("batch: app %q: %w; keeping its last good file and skipping it", name, err)})
			continue
		}
		for _, w := range rendered.Warnings {
			disc.Warnings = append(disc.Warnings, fmt.Sprintf("app %q: %s", name, w))
		}
		referenced = append(referenced, rendered.Referenced...)
		target := reconcile.Target{
			AppName: name,
			Path:    filepath.Join(destRoot, name, composeFileName),
			// Render evidence classifies the app: any variable reference,
			// resolved or warned-unset, makes the rendered Compose
			// potentially secret-capable and its destination protected.
			// No references means the rendered bytes are the authored
			// bytes and the destination stays ordinary.
			SecretCapable: len(rendered.Referenced) > 0,
		}
		// The library's single source of truth validates the app name and the
		// canonical destination under the enforced root.
		if err := target.Validate(reconcile.Options{AllowedRoot: destRoot}); err != nil {
			disc.Rejected = append(disc.Rejected, RejectedApp{Name: name, Err: err})
			continue
		}
		if err := validateDesiredCompose(name, rendered.Rendered); err != nil {
			disc.Rejected = append(disc.Rejected, RejectedApp{Name: name, Err: err})
			continue
		}
		if other, dup := seenDest[target.Path]; dup {
			return disc, fmt.Errorf("batch: apps %q and %q map to the same destination %q", other, name, target.Path)
		}
		seenDest[target.Path] = name
		disc.Targets = append(disc.Targets, DiscoveredTarget{Target: target, Desired: rendered.Rendered})
	}
	if candidates == 0 {
		return disc, fmt.Errorf("batch: no apps discovered under %q; an empty desired directory never matches the managed inventory", appsDir)
	}
	sort.Strings(referenced)
	seen := map[string]bool{}
	for _, name := range referenced {
		if !seen[name] {
			seen[name] = true
			disc.ReferencedVars = append(disc.ReferencedVars, name)
		}
	}
	return disc, nil
}

// validateDesiredCompose rejects empty or malformed per-app input before any
// upload: the bytes must parse as YAML, be a non-empty mapping, and declare a
// services mapping. The error never quotes file content, so a rejected app
// cannot leak document bytes into the log. A rejected app keeps its last good
// file on the target untouched.
func validateDesiredCompose(name string, desired []byte) error {
	if len(strings.TrimSpace(string(desired))) == 0 {
		return fmt.Errorf("batch: app %q has an empty desired Compose file; keeping its last good file and skipping it", name)
	}
	var doc any
	if err := yaml.Unmarshal(desired, &doc); err != nil {
		// The parse error is deliberately not quoted: upstream YAML errors
		// can echo document context, and the outcome log never carries file
		// content. The operator inspects the local file directly.
		return fmt.Errorf("batch: app %q has malformed desired Compose YAML; keeping its last good file and skipping it", name)
	}
	mapping, ok := doc.(map[string]any)
	if !ok {
		return fmt.Errorf("batch: app %q desired Compose document is not a YAML mapping; keeping its last good file and skipping it", name)
	}
	services, ok := mapping["services"]
	if !ok {
		return fmt.Errorf("batch: app %q desired Compose document declares no services; keeping its last good file and skipping it", name)
	}
	if _, ok := services.(map[string]any); !ok {
		return fmt.Errorf("batch: app %q desired Compose document has a non-mapping services key; keeping its last good file and skipping it", name)
	}
	return nil
}
