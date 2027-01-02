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

// Target identifies one app registration, the managed destination files it
// owns, and the desired external revision signal. AppName and Path are
// required and are validated before any mutation. Files lists additional
// explicitly managed non-secret files the reconciler owns and restores
// alongside the Compose file, and External carries the operator's non-secret
// signal for externally managed configuration or secret revisions.
type Target struct {
	// AppName is the TrueNAS app_name identity used by query, create, and
	// redeploy. It must satisfy the middleware naming rules.
	AppName string

	// Path is the absolute dataset path of the desired Compose file. The
	// reconciler owns this path and restores it when missing or changed.
	Path string

	// Files lists additional explicitly managed non-secret files the
	// reconciler owns and restores alongside the Compose file, such as
	// environment files referenced by the Compose document. Each path is
	// validated with the same rules as Path and must not duplicate it or
	// another managed file. A nil or empty slice keeps the single-Compose-file
	// behavior. Only files declared here and the Compose file are ever
	// reconciled; every other file on the target, including externally managed
	// secret files, is left untouched.
	Files []ManagedFile

	// External is the operator's non-secret signal for externally managed
	// configuration or secret revisions. The zero value means no external
	// signal, preserving the single-Compose-file behavior.
	External ExternalSignal

	// SecretCapable reports that the desired Compose document references
	// deployment-time variables, so its rendered bytes may carry resolved
	// secret inputs. The caller derives this from render evidence: the set
	// of variable names the document referenced. Any reference, resolved or
	// warned-unset, makes the target secret-capable; a document with no
	// references renders to its authored bytes and is ordinary. When true,
	// the Compose destination is protected from the first byte (trusted
	// parent, verified root ownership, protected mode before and after the
	// write) and content-converged passes still verify, and tighten, that
	// protection. When false, the destination is written through the
	// ordinary path, which never changes a mode.
	SecretCapable bool
}

// ManagedFile is one explicitly managed non-secret file the reconciler owns.
// The reconciler restores it when missing or changed and verifies the write by
// read-back. It never treats the content as a secret, and it never overwrites a
// file that is not declared here; externally managed secret files stay under
// the delivery mechanism's control. Path is the absolute dataset destination
// and must satisfy the same rules as Target.Path. Content is the desired bytes.
type ManagedFile struct {
	// Path is the absolute dataset path of the managed file.
	Path string

	// Content is the desired file content.
	Content []byte

	// SecretCapable reports whether this file's content may carry secret
	// bytes, so its write and its converged state must be protected. The
	// Compose entry of a managed set carries the target's flag. Declared
	// additional files are contractually non-secret and stay ordinary: the
	// reconciler manages them verbatim and has no render evidence for
	// their content.
	SecretCapable bool
}

// ExternalSignal is the operator's non-secret signal for externally managed
// configuration or secret revisions. The operator's delivery mechanism owns
// delivering the actual values to TrueNAS and securing them; the reconciler
// consumes only a non-secret revision identifier and the delivery
// acknowledgment. It never ingests secret values or hashes of secret contents.
type ExternalSignal struct {
	// Revision is an opaque, non-secret identifier of the desired external
	// revision. The delivery mechanism changes it when it publishes a new
	// desired revision, even when the Compose file and Git revision are
	// unchanged. It must never carry a secret value or a hash of secret
	// contents; the reconciler records it as supplied and cannot verify that
	// claim, so the delivery mechanism owns keeping it non-secret.
	Revision string

	// Delivered is the delivery acknowledgment. The delivery mechanism sets it
	// true only after it has confirmed the revision's values reached TrueNAS.
	// The reconciler treats an external revision as a desired change only when
	// delivery is acknowledged and the revision is non-empty, so an
	// unacknowledged or incomplete signal does not trigger a redeploy and
	// periodic runs stay no-ops while converged.
	Delivered bool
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

// ErrInvalidTarget identifies a target rejected by validation. Errors
// returned by Target.Validate wrap it, so a caller can report an invalid
// target as a usage error without parsing messages.
var ErrInvalidTarget = errors.New("reconcile: invalid target")

// Validate checks the target against the middleware rules and the configured
// path policy. It is the same validation Reconcile runs before any network
// call, exposed so a caller can validate a target before constructing a
// client and report an invalid target before any TrueNAS call. The returned
// error wraps ErrInvalidTarget.
func (t Target) Validate(opts Options) error {
	err := t.validate(opts)
	if err == nil {
		return nil
	}
	// Every validate message already carries the package prefix; fold it into
	// the sentinel so the composite reads "reconcile: invalid target: <why>".
	return fmt.Errorf("%w: %s", ErrInvalidTarget, strings.TrimPrefix(err.Error(), "reconcile: "))
}

// DefaultSettleTimeout is used when Options.SettleTimeout is zero.
const DefaultSettleTimeout = 2 * time.Minute

// DefaultPollInterval is used when Options.PollInterval is zero.
const DefaultPollInterval = 250 * time.Millisecond

// validate checks the target against the middleware rules and the configured
// path policy. It runs before any network call so an invalid target never
// reaches the TrueNAS API. Every managed file path is validated with the same
// rules as the Compose destination, and a managed file may not duplicate the
// Compose destination or another managed file, because two declarations of one
// path would make the desired content ambiguous.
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
	if err := validatePath(t.Path, opts.AllowedRoot); err != nil {
		return err
	}
	seen := map[string]bool{t.Path: true}
	for i, mf := range t.Files {
		if err := validatePath(mf.Path, opts.AllowedRoot); err != nil {
			return fmt.Errorf("reconcile: managed file %d: %w", i, err)
		}
		if seen[mf.Path] {
			return fmt.Errorf("reconcile: managed file %d duplicates destination %q", i, mf.Path)
		}
		seen[mf.Path] = true
	}
	return nil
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
