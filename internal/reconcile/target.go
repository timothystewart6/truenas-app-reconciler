package reconcile

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

// appNamePattern mirrors the middleware app_name validation: lowercase
// alphanumerics and hyphens, starting with a letter and not ending with a
// hyphen. The middleware also caps the name at 40 characters.
var appNamePattern = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

// maxAppNameLength is the middleware's app_name length cap.
const maxAppNameLength = 40

// Target identifies one app registration and the single managed Compose file
// it includes. Both fields are required and are validated before any mutation.
type Target struct {
	// AppName is the TrueNAS app_name identity used by query, create, and
	// redeploy. It must satisfy the middleware naming rules.
	AppName string

	// Path is the absolute dataset path of the desired Compose file. The
	// reconciler owns this path and restores it when missing or changed.
	Path string
}

// Options configures a Reconciler.
type Options struct {
	// AllowedRoot, when set, constrains Target.Path to live under this
	// dataset root. An empty value accepts any absolute, canonical path.
	AllowedRoot string

	// SettleTimeout bounds how long a reconcile waits for an app left in a
	// transitional state (DEPLOYING, STOPPING) by an earlier interrupted run
	// to reach a settled state before the reconciler refuses to mutate. Zero
	// uses DefaultSettleTimeout.
	SettleTimeout time.Duration

	// PollInterval is how often settle re-reads app state. Zero uses
	// DefaultPollInterval. Tests can lower it to keep runs fast.
	PollInterval time.Duration
}

// DefaultSettleTimeout is used when Options.SettleTimeout is zero.
const DefaultSettleTimeout = 2 * time.Minute

// DefaultPollInterval is used when Options.PollInterval is zero.
const DefaultPollInterval = 250 * time.Millisecond

// validate checks the target against the middleware rules and the configured
// path policy. It runs before any network call so an invalid target never
// reaches the TrueNAS API.
func (t Target) validate(opts Options) error {
	if t.AppName == "" {
		return errors.New("reconcile: app name is required")
	}
	if len(t.AppName) > maxAppNameLength {
		return fmt.Errorf("reconcile: app name %q exceeds %d characters", t.AppName, maxAppNameLength)
	}
	if !appNamePattern.MatchString(t.AppName) {
		return fmt.Errorf("reconcile: app name %q is not a valid TrueNAS app name", t.AppName)
	}
	return validatePath(t.Path, opts.AllowedRoot)
}

// validatePath enforces the safe-path rules for the destination file before
// any mutation. The path must be absolute, canonical (no "." or ".." segments,
// no trailing slash), and not the filesystem root. When a root is configured,
// the path must live strictly under it. The path must also not end in the
// reserved apply-state suffix (stateFileSuffix): the reconciler derives one
// target's state sidecar from another's destination, so an operator-configured
// destination that carries the suffix would alias a sidecar and corrupt apply
// state. Rejecting it up front keeps the destination namespace disjoint from
// the apply-state namespace.
//
// These are syntactic checks only. The middleware API exposes no stat or
// realpath call, so dataset membership and symlink resolution cannot be
// verified here; the operator declares the destination and the reconciler
// enforces its own scope on top of that declaration.
func validatePath(p, root string) error {
	if p == "" {
		return errors.New("reconcile: destination path is required")
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("reconcile: destination path must be absolute: %q", p)
	}
	cleaned := path.Clean(p)
	if cleaned != p {
		return fmt.Errorf("reconcile: destination path %q is not canonical", p)
	}
	if cleaned == "/" {
		return errors.New("reconcile: destination path must not be the filesystem root")
	}
	if strings.HasSuffix(p, stateFileSuffix) {
		return fmt.Errorf("reconcile: destination path %q uses the reserved apply-state suffix %q", p, stateFileSuffix)
	}
	if root != "" {
		rootClean := path.Clean(root)
		if !strings.HasPrefix(rootClean, "/") {
			return fmt.Errorf("reconcile: allowed root must be absolute: %q", root)
		}
		if rootClean != "/" {
			if p == rootClean {
				return fmt.Errorf("reconcile: destination path must be under the allowed root %q, not the root itself", root)
			}
			if !strings.HasPrefix(p, rootClean+"/") {
				return fmt.Errorf("reconcile: destination path %q is outside the allowed root %q", p, root)
			}
		}
	}
	return nil
}
