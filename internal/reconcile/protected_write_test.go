package reconcile

import (
	"context"
	"errors"
	"path"
	"strings"
	"testing"
)

// driftedCompose is content that differs from testCompose, so a pass sees
// file drift and must restore the destination through writeVerified.
var driftedCompose = []byte("services:\n  web:\n    image: nginx:old\n")

// firstExactIndex returns the index of the first recorded call equal to
// call, or -1 when it was never made.
func firstExactIndex(f *fakeClient, call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.calls {
		if c == call {
			return i
		}
	}
	return -1
}

// hasExactCall reports whether the fake recorded the exact call string, so
// assertions never leak into apply-state paths that share the destination's
// directory or name prefix.
func hasExactCall(f *fakeClient, call string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == call {
			return true
		}
	}
	return false
}

// fileMode reports the POSIX permission bits the fake currently holds for a
// path (the middleware-mode surface the protection policy asserts on).
func fileMode(f *fakeClient, path string) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fileModes[path]
}

// TestReconcileDriftedWorldReadableFileIsPreTightenedBeforeWrite covers the
// legacy-destination case: the file exists with content drift and a mode that
// exposes bits beyond the owner, so the pass must tighten it with an
// empty-body protected write before any secret-capable content is uploaded.
func TestReconcileDriftedWorldReadableFileIsPreTightenedBeforeWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.setFileMode(testPath, 0o644)

	res, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("file content was not restored")
	}
	if got := fileMode(f, testPath); got != 0o600 {
		t.Errorf("final mode = %o, want 0600", got)
	}
	setPermIdx := firstExactIndex(f, "SetPerm:"+testPath+":0600")
	writeIdx := firstExactIndex(f, "WriteFile:"+testPath)
	if setPermIdx < 0 {
		t.Fatal("no filesystem.setperm tightening was recorded")
	}
	if writeIdx < 0 {
		t.Fatal("WriteFile was not recorded")
	}
	if setPermIdx > writeIdx {
		t.Error("destination was not tightened before the content write")
	}
	if firstExactIndex(f, "ProtectFile:"+testPath) >= 0 {
		t.Error("existing destination must tighten via setperm, never an empty-body put")
	}
}

// TestReconcileAlreadyProtectedFileNeedsNoProtectCall covers the steady
// state: a destination already at a protected mode is written directly,
// without an extra empty-body put.
func TestReconcileAlreadyProtectedFileNeedsNoProtectCall(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)

	if _, err := rec.Reconcile(context.Background(), secretTarget(), testCompose); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if hasExactCall(f, "ProtectFile:"+testPath) {
		t.Error("protected destination needed no empty-body put")
	}
	if firstExactIndex(f, "WriteFile:"+testPath) < 0 {
		t.Error("WriteFile was not recorded")
	}
	if got := fileMode(f, testPath); got != 0o600 {
		t.Errorf("final mode = %o, want 0600", got)
	}
}

// TestReconcileMissingFilePreCreatesProtectedDestination covers the first
// deploy of a new destination: the parent directory and the file are
// pre-created protected (0700 dir, empty 0600 file) before content upload.
func TestReconcileMissingFilePreCreatesProtectedDestination(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.files, testPath)

	res, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("file content was not restored")
	}
	if got := fileMode(f, testPath); got != 0o600 {
		t.Errorf("final mode = %o, want 0600", got)
	}
	mkdirIdx := firstExactIndex(f, "MkdirProtected:/mnt/pool/apps/mytool")
	protectIdx := firstExactIndex(f, "ProtectFile:"+testPath)
	writeIdx := firstExactIndex(f, "WriteFile:"+testPath)
	if mkdirIdx < 0 {
		t.Fatal("parent directory was not pre-created")
	}
	if protectIdx < 0 {
		t.Fatal("destination was not pre-created with an empty protected file")
	}
	if writeIdx < 0 {
		t.Fatal("WriteFile was not recorded")
	}
	if !(mkdirIdx < protectIdx && protectIdx < writeIdx) {
		t.Errorf("order = mkdir %d, protect %d, write %d; want mkdir < protect < write", mkdirIdx, protectIdx, writeIdx)
	}
}

// TestReconcileProtectChmodFailureRefusesWrite reproduces a middleware chmod
// that did not land: the destination stays world-readable after the
// empty-body put, so the pass must abort before any content is uploaded and
// leave the drifted bytes untouched.
func TestReconcileProtectChmodFailureRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.setFileMode(testPath, 0o644)
	f.setPermNoStick[testPath] = true

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal when the protected mode did not land")
	}
	if !strings.Contains(err.Error(), "did not converge to a protected mode") {
		t.Errorf("error = %v, want a mode-convergence refusal before upload", err)
	}
	if hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("content was uploaded despite the failed protection")
	}
	if string(f.files[testPath]) != string(driftedCompose) {
		t.Error("destination content changed despite the refusal")
	}
}

// TestReconcileACLFileRefusesWrite covers the ACL caveat: filesystem.put
// never touches ACLs, so a destination whose stat carries an NFSv4 ACL is
// refused instead of relying on POSIX mode alone.
func TestReconcileACLFileRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.statACLs[testPath] = true

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for an ACL-bearing destination")
	}
	if !strings.Contains(err.Error(), "ACL") {
		t.Errorf("error = %v, want an ACL diagnostic", err)
	}
	if hasExactCall(f, "SetPerm:"+testPath+":0600") || hasExactCall(f, "ProtectFile:"+testPath) || hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("no mutation was allowed past the refusal")
	}
	if string(f.files[testPath]) != string(driftedCompose) {
		t.Error("destination content changed despite the refusal")
	}
}

// TestReconcileSymlinkDestinationRefusesWrite covers symlink indirection: a
// stat whose realpath differs from the requested path means the write would
// land somewhere else, so the pass refuses.
func TestReconcileSymlinkDestinationRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.statRealpaths[testPath] = "/mnt/pool/elsewhere/docker-compose.yml"

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for a symlinked destination")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Errorf("error = %v, want a symlink diagnostic", err)
	}
	if hasExactCall(f, "SetPerm:"+testPath+":0600") || hasExactCall(f, "ProtectFile:"+testPath) || hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("no mutation was allowed past the refusal")
	}
}

// TestReconcileNonFileDestinationRefusesWrite covers a destination that is
// not a regular file: the write is refused rather than followed.
func TestReconcileNonFileDestinationRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.statTypes[testPath] = "DIRECTORY"

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for a non-file destination")
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("error = %v, want a regular-file diagnostic", err)
	}
	if hasExactCall(f, "SetPerm:"+testPath+":0600") || hasExactCall(f, "ProtectFile:"+testPath) || hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("no mutation was allowed past the refusal")
	}
}

// TestReconcilePostWriteModeCheckFailsPass covers the final gate: the
// middleware applies the mode after the body lands, so a post-write stat that
// still shows exposed bits must fail the pass instead of reporting success.
func TestReconcilePostWriteModeCheckFailsPass(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.setFileMode(testPath, 0o644)
	f.writeMode[testPath] = 0o644

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a failure when the post-write mode stayed exposed")
	}
	if !strings.Contains(err.Error(), "not protected after write") {
		t.Errorf("error = %v, want a post-write protection diagnostic", err)
	}
}

// TestReconcileSetPermFailureRefusesWrite covers the tightening gate: when
// filesystem.setperm fails (for example a non-trivial ACL blocks it), the
// pass aborts before any content is uploaded and leaves the bytes untouched.
func TestReconcileSetPermFailureRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.setFileMode(testPath, 0o644)
	f.setPermErr = errors.New("non-trivial ACL present; option stripacl required")

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal when setperm failed")
	}
	if !strings.Contains(err.Error(), "protect destination") {
		t.Errorf("error = %v, want a protect-destination diagnostic", err)
	}
	if hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("content was uploaded despite the failed tightening")
	}
	if string(f.files[testPath]) != string(driftedCompose) {
		t.Error("destination content changed despite the refusal")
	}
}

// TestReconcileForeignOwnedFileRefusesWrite covers the ownership gate: a
// destination whose stat reports a non-root owner contradicts the expected
// middleware write path, so the pass refuses instead of claiming protection.
func TestReconcileForeignOwnedFileRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.statUIDs[testPath] = 1000

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for a foreign-owned destination")
	}
	if !strings.Contains(err.Error(), "not root-owned") {
		t.Errorf("error = %v, want an ownership diagnostic", err)
	}
	if hasExactCall(f, "SetPerm:"+testPath+":0600") || hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("no mutation was allowed past the ownership refusal")
	}
}

// TestReconcileMkdirFailureRefusesWrite covers the pre-creation gate: when
// the parent directory cannot be created protected, the pass aborts before
// any content is uploaded.
func TestReconcileMkdirFailureRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.files, testPath)
	f.mkdirErr = errors.New("mkdir denied")

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a failure when the directory pre-creation failed")
	}
	if !strings.Contains(err.Error(), "mkdir denied") {
		t.Errorf("error = %v, want the mkdir failure to propagate", err)
	}
	if hasExactCall(f, "ProtectFile:"+testPath) || hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("no mutation was allowed past the mkdir refusal")
	}
	if _, ok := f.files[testPath]; ok {
		t.Error("destination file appeared despite the refusal")
	}
}

// TestReconcileOrdinaryTargetSkipsProtection covers the scoping: an ordinary
// target (no render evidence of secret capability) writes through the
// ordinary path even when the destination is world-readable and foreign-
// owned, so neither the protection gates nor the mode enforcement apply.
func TestReconcileOrdinaryTargetSkipsProtection(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.setFileMode(testPath, 0o644)
	f.statUIDs[testPath] = 1000

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("file content was not restored")
	}
	if firstExactIndex(f, "WriteFileOrdinary:"+testPath) < 0 {
		t.Error("the ordinary write was not recorded")
	}
	for _, call := range []string{"SetPerm:" + testPath + ":0600", "ProtectFile:" + testPath, "WriteFile:" + testPath} {
		if hasExactCall(f, call) {
			t.Errorf("ordinary target must not take a protection call: %s", call)
		}
	}
	for _, a := range res.Actions {
		if a.Kind == ProtectAction {
			t.Error("ordinary target produced a protect action")
		}
	}
	if got := fileMode(f, testPath); got != 0o644 {
		t.Errorf("final mode = %o, want the preserved 0644; the ordinary path never changes a mode", got)
	}
}

// TestReconcileOrdinaryWriteNeverRelaxesProtectedFile covers the retry and
// rollback bound for the ordinary path: a rewrite of an already-protected
// file requests no mode, so the middleware keeps the existing 0600 and the
// rewrite never relaxes it.
func TestReconcileOrdinaryWriteNeverRelaxesProtectedFile(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.setFileMode(testPath, 0o600)

	if _, err := rec.Reconcile(context.Background(), testTarget(), testCompose); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := fileMode(f, testPath); got != 0o600 {
		t.Errorf("final mode = %o, want the preserved 0600", got)
	}
}

// TestReconcileEqualContentExposedDestinationIsTightened covers the
// content-equal bypass: drift detection is content-only, so a converged
// secret-capable destination that was exposed out-of-band is tightened by the
// converged-pass protection check, and the stable follow-up is a true
// zero-write no-op.
func TestReconcileEqualContentExposedDestinationIsTightened(t *testing.T) {
	f, rec := ownedFixture(t)
	seedAppliedMarker(t, f)
	f.setFileMode(testPath, 0o644)

	target := secretTarget()
	res, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	var protects int
	for _, a := range res.Actions {
		if a.Kind != ProtectAction {
			t.Errorf("action = %v, want only the protect action", a.Kind)
		}
		if a.Path == testPath {
			protects++
		}
	}
	if protects != 1 {
		t.Errorf("protect actions = %d, want 1", protects)
	}
	f.mu.Lock()
	calls := append([]string(nil), f.calls...)
	f.mu.Unlock()
	if countCalls(calls, "SetPerm:"+testPath+":0600") != 1 {
		t.Error("the exposed destination was not tightened exactly once")
	}
	for _, call := range []string{"WriteFile:" + testPath, "WriteFileOrdinary:" + testPath, "ProtectFile:" + testPath} {
		if hasExactCall(f, call) {
			t.Errorf("a protection pass must not write content: %s", call)
		}
	}
	if got := fileMode(f, testPath); got != 0o600 {
		t.Errorf("final mode = %o, want 0600", got)
	}

	// The stable follow-up: already protected, so the pass is a zero-write,
	// zero-action no-op.
	f.mu.Lock()
	f.calls = nil
	f.mu.Unlock()
	res2, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if len(res2.Actions) != 0 {
		t.Errorf("second pass actions = %v, want none", res2.Actions)
	}
	f.mu.Lock()
	calls = append([]string(nil), f.calls...)
	f.mu.Unlock()
	if countCalls(calls, "SetPerm:"+testPath+":0600") != 0 {
		t.Error("the stable follow-up re-tightened an already-protected destination")
	}
}

// TestReconcileEqualContentProtectFailureFailsClosed covers the fail-closed
// bound of the converged-pass check: when the tightening cannot be performed
// or verified, the pass fails before any other mutation, with no content
// write and no lifecycle action.
func TestReconcileEqualContentProtectFailureFailsClosed(t *testing.T) {
	f, rec := ownedFixture(t)
	seedAppliedMarker(t, f)
	f.setFileMode(testPath, 0o644)
	f.setPermErr = errors.New("perm_change lock busy")

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a failure when the converged destination could not be tightened")
	}
	if !strings.Contains(err.Error(), "protect converged destination") {
		t.Errorf("error = %v, want a protect-converged-destination diagnostic", err)
	}
	for _, call := range []string{"WriteFile:" + testPath, "WriteFileOrdinary:" + testPath, "ProtectFile:" + testPath, "RedeployApp:" + testApp} {
		if hasExactCall(f, call) {
			t.Errorf("no mutation was allowed past the failed tightening: %s", call)
		}
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("destination content changed despite the refusal")
	}
	if got := fileMode(f, testPath); got != 0o644 {
		t.Errorf("final mode = %o, want the untouched 0644", got)
	}
}

// TestReconcileEqualContentForeignOwnedRefuses covers the ownership gate on
// the converged path: a content-equal secret-capable destination that is not
// root-owned is refused instead of trusted.
func TestReconcileEqualContentForeignOwnedRefuses(t *testing.T) {
	f, rec := ownedFixture(t)
	seedAppliedMarker(t, f)
	f.statUIDs[testPath] = 1000

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for a foreign-owned converged destination")
	}
	if !strings.Contains(err.Error(), "not root-owned") {
		t.Errorf("error = %v, want an ownership diagnostic", err)
	}
	if hasExactCall(f, "SetPerm:"+testPath+":0600") {
		t.Error("no mutation was allowed past the ownership refusal")
	}
}

// TestReconcileEqualContentUnsafeParentRefusesTightening covers the
// trusted-parent gate on the converged pass: a content-equal secret-capable
// destination that was exposed out-of-band sits under an untrusted parent
// directory, so the pass refuses before the setperm tightening, with no
// content write, no lifecycle action, and the mode untouched.
func TestReconcileEqualContentUnsafeParentRefusesTightening(t *testing.T) {
	f, rec := ownedFixture(t)
	seedAppliedMarker(t, f)
	f.setFileMode(testPath, 0o644)
	f.dirModes[path.Dir(testPath)] = 0o775

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for an untrusted parent under a converged destination")
	}
	if !strings.Contains(err.Error(), "parent directory") || !strings.Contains(err.Error(), "group- or other-writable") {
		t.Errorf("error = %v, want a writable-parent diagnostic", err)
	}
	if hasExactCall(f, "SetPerm:"+testPath+":0600") {
		t.Error("no mutation was allowed past the parent refusal")
	}
	for _, call := range []string{"WriteFile:" + testPath, "WriteFileOrdinary:" + testPath, "ProtectFile:" + testPath, "RedeployApp:" + testApp} {
		if hasExactCall(f, call) {
			t.Errorf("no mutation was allowed past the parent refusal: %s", call)
		}
	}
	if got := fileMode(f, testPath); got != 0o644 {
		t.Errorf("final mode = %o, want the untouched 0644", got)
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("destination content changed despite the refusal")
	}
}

// TestReconcileForeignOwnedParentRefusesWrite covers the trusted-parent gate
// on the existing-destination branch: the file-level checks pass, but the
// parent directory is foreign-owned, so the pass refuses before any
// mutation.
func TestReconcileForeignOwnedParentRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.statUIDs[path.Dir(testPath)] = 1000

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for a foreign-owned parent directory")
	}
	if !strings.Contains(err.Error(), "parent directory") || !strings.Contains(err.Error(), "not root-owned") {
		t.Errorf("error = %v, want a parent-ownership diagnostic", err)
	}
	for _, call := range []string{"SetPerm:" + testPath + ":0600", "ProtectFile:" + testPath, "WriteFile:" + testPath} {
		if hasExactCall(f, call) {
			t.Errorf("no mutation was allowed past the parent refusal: %s", call)
		}
	}
	if string(f.files[testPath]) != string(driftedCompose) {
		t.Error("destination content changed despite the refusal")
	}
}

// TestReconcileGroupWritableParentRefusesWrite covers the writable-parent
// bound: a group- or other-writable parent directory lets a non-root process
// interpose during the put window, so the pass refuses even though the
// directory is root-owned.
func TestReconcileGroupWritableParentRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.dirModes[path.Dir(testPath)] = 0o775

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for a group-writable parent directory")
	}
	if !strings.Contains(err.Error(), "group- or other-writable") {
		t.Errorf("error = %v, want a writable-parent diagnostic", err)
	}
	if hasExactCall(f, "SetPerm:"+testPath+":0600") || hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("no mutation was allowed past the writable-parent refusal")
	}
}

// TestReconcileSymlinkedParentRefusesWrite covers the symlinked-parent bound:
// the file-level realpath check cannot see a symlinked parent directory
// (middleware stat reports the requested absolute path for regular files), so
// the parent gate rejects it.
func TestReconcileSymlinkedParentRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, driftedCompose)
	f.statRealpaths[path.Dir(testPath)] = "/mnt/pool/elsewhere/apps/mytool"

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for a symlinked parent directory")
	}
	if !strings.Contains(err.Error(), "symlinked parent") {
		t.Errorf("error = %v, want a symlinked-parent diagnostic", err)
	}
	if hasExactCall(f, "SetPerm:"+testPath+":0600") || hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("no mutation was allowed past the symlinked-parent refusal")
	}
}

// TestReconcileUntrustedParentMissingBranchRefusesWrite covers the
// missing-destination branch: the parent is pre-created or already exists,
// but it is not trusted, so the pass refuses before the empty-body pre-create
// and never creates the destination.
func TestReconcileUntrustedParentMissingBranchRefusesWrite(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.files, testPath)
	f.statUIDs[path.Dir(testPath)] = 1000

	_, err := rec.Reconcile(context.Background(), secretTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a refusal for an untrusted parent on the missing branch")
	}
	if !strings.Contains(err.Error(), "parent directory") {
		t.Errorf("error = %v, want a parent diagnostic", err)
	}
	if hasExactCall(f, "ProtectFile:"+testPath) || hasExactCall(f, "WriteFile:"+testPath) {
		t.Error("no mutation was allowed past the untrusted-parent refusal")
	}
	if _, ok := f.files[testPath]; ok {
		t.Error("destination file appeared despite the refusal")
	}
}
