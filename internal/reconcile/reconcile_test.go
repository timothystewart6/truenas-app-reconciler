package reconcile

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

const (
	testApp  = "mytool"
	testPath = "/mnt/pool/apps/mytool/docker-compose.yml"
)

var testCompose = []byte("services:\n  web:\n    image: nginx:alpine\n")

// ownedConfig builds the app config a reconciler-created app carries: the
// stored compose document with a top-level include. The app.create request
// wraps the document in custom_compose_config, but the middleware unwraps it
// at create time and app.config returns the stored document verbatim
// (source-verified against TS-25.10.10; see docs/contract.md).
func ownedConfig(path string) map[string]any {
	return map[string]any{
		"include":  []any{path},
		"services": map[string]any{},
	}
}

func newTestReconciler(f *fakeClient) *Reconciler {
	return New(f, Options{
		SettleTimeout: 200 * time.Millisecond,
		PollInterval:  2 * time.Millisecond,
	})
}

// ownedFixture returns a fake with a converged app and file.
func ownedFixture(t *testing.T) (*fakeClient, *Reconciler) {
	t.Helper()
	f := newFakeClient()
	f.setFile(testPath, testCompose)
	f.addApp(testApp, truenas.AppStateRunning, ownedConfig(testPath))
	return f, newTestReconciler(f)
}

// testTarget is the fixture target. It is ordinary: the fixture Compose
// document references no deployment-time variable, so its rendered bytes are
// its authored bytes and the destination takes the ordinary write path.
func testTarget() Target {
	return Target{AppName: testApp, Path: testPath}
}

// secretTarget is the fixture target marked secret-capable, as a desired
// Compose document that references a deployment-time variable would be: the
// destination is protected from the first byte and converged passes verify
// the protection.
func secretTarget() Target {
	t := testTarget()
	t.SecretCapable = true
	return t
}

// seedAppliedMarker installs an applied apply-state record for the target,
// matching the bytes the fixture already converged on.
func seedAppliedMarker(t *testing.T, f *fakeClient) {
	t.Helper()
	setStateRecord(t, f, testTarget(), applyState{Revision: revisionOf(testCompose)})
}

// seedPendingMarker installs a pending apply-state record for the target,
// reproducing the durable residue of an interrupted or failed apply.
func seedPendingMarker(t *testing.T, f *fakeClient) {
	t.Helper()
	setStateRecord(t, f, testTarget(), applyState{Revision: revisionOf(testCompose), Pending: true})
}

// setStateRecord installs an apply-state record for a target.
func setStateRecord(t *testing.T, f *fakeClient, target Target, st applyState) {
	t.Helper()
	data, err := encodeApplyState(st)
	if err != nil {
		t.Fatalf("encode state record: %v", err)
	}
	f.setFile(statePathOf(target), data)
}

// readStateRecord returns the durable apply-state record for a target.
func readStateRecord(t *testing.T, f *fakeClient, target Target) (applyState, bool) {
	t.Helper()
	content, ok := f.files[statePathOf(target)]
	if !ok {
		return applyState{}, false
	}
	var st applyState
	if err := json.Unmarshal(content, &st); err != nil {
		t.Fatalf("state record %q is not valid JSON: %v", content, err)
	}
	return st, true
}

// assertNoAppMutation fails the test if any app or destination-file mutation
// call was recorded. Apply-state writes are bookkeeping, not mutations.
func assertNoAppMutation(t *testing.T, f *fakeClient) {
	t.Helper()
	statePath := statePathOf(Target{AppName: testApp, Path: testPath})
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("unexpected app mutation call %q", c)
		}
		if strings.HasPrefix(c, "WriteFile") && c != "WriteFileOrdinary:"+statePath {
			t.Errorf("unexpected write call %q", c)
		}
	}
}

func TestReconcileNoOpWhenConverged(t *testing.T) {
	f, rec := ownedFixture(t)
	seedAppliedMarker(t, f)
	desired := append([]byte(nil), testCompose...)

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, desired)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	if len(res.Actions) != 0 {
		t.Errorf("Actions = %v, want none", res.Actions)
	}
	// A true no-op writes nothing at all, apply state included.
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("unexpected mutation call %q on converged target", c)
		}
	}
	if res.FinalState != truenas.AppStateRunning {
		t.Errorf("FinalState = %q, want RUNNING", res.FinalState)
	}
}

func TestReconcileFileDriftWritesAndRedeploys(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("services:\n  web:\n    image: nginx:old\n"))
	desired := append([]byte(nil), testCompose...)

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, desired)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testPath},
		{Kind: RedeployAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	if got := string(f.files[testPath]); got != string(testCompose) {
		t.Errorf("file content = %q, want %q", got, testCompose)
	}
	// Redeploy must come after the write so the include resolves to new bytes.
	if !orderWriteBeforeRedeploy(f.callList()) {
		t.Error("RedeployApp was not called after WriteFile")
	}
	if !f.hasCall("WaitJob") {
		t.Error("no job was waited on")
	}
}

func TestReconcileFileMissingRestoresAndRedeploys(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.files, testPath)

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testPath},
		{Kind: RedeployAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("file was not restored")
	}
}

func TestReconcileMissingAppCreatesWithInclude(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.apps, testApp)
	desired := append([]byte(nil), testCompose...)

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, desired)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	want := []Action{{Kind: CreateAppAction, App: testApp, Path: testPath}}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	if f.lastCreate == nil {
		t.Fatal("CreateApp was not called")
	}
	if f.lastCreate.Name != testApp {
		t.Errorf("create name = %q, want %q", f.lastCreate.Name, testApp)
	}
	if len(f.lastCreate.Include) != 1 || f.lastCreate.Include[0] != testPath {
		t.Errorf("create include = %v, want [%s]", f.lastCreate.Include, testPath)
	}
	if f.lastCreate.ComposeConfig == nil {
		t.Error("create config is nil")
	}
	if f.lastCreate.Train != "stable" || f.lastCreate.Version != "latest" {
		t.Errorf("create train/version = %q/%q, want stable/latest", f.lastCreate.Train, f.lastCreate.Version)
	}
	app, err := f.FindAppByName(context.Background(), testApp)
	if err != nil {
		t.Fatalf("app not created: %v", err)
	}
	if app.State != truenas.AppStateRunning {
		t.Errorf("created app state = %q, want RUNNING", app.State)
	}
}

func TestReconcileMissingAppAndFileWritesBeforeCreate(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.apps, testApp)
	delete(f.files, testPath)

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testPath},
		{Kind: CreateAppAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	calls := f.callList()
	if !orderWriteBeforeCreate(calls) {
		t.Error("WriteFile was not called before CreateApp")
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("file was not written before create")
	}
}

func TestReconcileRetryIsIdempotent(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))
	desired := append([]byte(nil), testCompose...)

	first, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, desired)
	if err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if len(first.Actions) != 2 {
		t.Errorf("first Actions = %v, want 2 mutations", first.Actions)
	}

	second, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, desired)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if !second.Converged {
		t.Error("second Converged = false, want true")
	}
	if len(second.Actions) != 0 {
		t.Errorf("second Actions = %v, want no-op on retry", second.Actions)
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("retry changed the converged file")
	}
}

func TestReconcileFailedRedeployRetriedAcrossInvocations(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("services:\n  web:\n    image: nginx:old\n"))
	f.failRedeploy = true

	first, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil {
		t.Fatal("expected error on failed redeploy")
	}
	if first.Converged {
		t.Error("Converged = true despite failed redeploy")
	}
	// The file write landed but the apply was never recorded: the durable state
	// must hold a pending claim for the current revision.
	if string(f.files[testPath]) != string(testCompose) {
		t.Fatal("file write was not applied before the failed redeploy")
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok {
		t.Fatal("no apply-state record after failed redeploy")
	}
	if !st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v, want pending claim for the current revision", st)
	}

	// A fresh reconciler (a new process) must retry the redeploy on the next
	// invocation even though the file bytes already converged.
	f.failRedeploy = false
	rec2 := newTestReconciler(f)
	second, err := rec2.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if !second.Converged {
		t.Error("second Converged = false, want true")
	}
	want := []Action{{Kind: RedeployAction, App: testApp, Path: testPath}}
	if !equalActions(second.Actions, want) {
		t.Errorf("second Actions = %v, want redeploy only", second.Actions)
	}
	st, ok = readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record for the current revision", st, ok)
	}
}

func TestReconcileInterruptionAfterFileWriteRecovers(t *testing.T) {
	f, _ := ownedFixture(t)
	// Durable residue of a pass interrupted after the file write but before the
	// redeploy: converged bytes and a pending claim, and nothing else.
	f.setFile(testPath, testCompose)
	seedPendingMarker(t, f)

	rec := newTestReconciler(f)
	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	// The interrupted redeploy is completed; the converged file is not rewritten.
	want := []Action{{Kind: RedeployAction, App: testApp, Path: testPath}}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want redeploy only", res.Actions)
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record", st, ok)
	}
}

func TestReconcileFirstRunAdoptsConvergedTarget(t *testing.T) {
	f, rec := ownedFixture(t)
	// No apply-state record: the first pass over an already-converged, owned
	// target adopts it by recording the revision without mutating the app.

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	if len(res.Actions) != 0 {
		t.Errorf("Actions = %v, want no mutations on adoption", res.Actions)
	}
	assertNoAppMutation(t, f)
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record", st, ok)
	}

	// The second invocation is a true no-op: no calls of any kind beyond reads.
	before := len(f.callList())
	res2, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if len(res2.Actions) != 0 {
		t.Errorf("second Actions = %v, want no-op after adoption", res2.Actions)
	}
	for _, c := range f.callList()[before:] {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("unexpected call %q on no-op after adoption", c)
		}
	}
}

func TestReconcileCorruptStateReapplies(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, testCompose)
	// A truncated or corrupt record cannot prove convergence.
	f.setFile(statePathOf(testTarget()), []byte(`{"revision":"abc`))

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	// Uncertain state forces a redeploy even with converged bytes, and the
	// record is rewritten as applied.
	want := []Action{{Kind: RedeployAction, App: testApp, Path: testPath}}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want redeploy only", res.Actions)
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record", st, ok)
	}
}

func TestReconcilePendingClaimWrittenBeforeMutation(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))

	_, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// The first write of the pass must be the pending claim on the state
	// sidecar, before any destination-file write or app mutation, so an
	// interruption after any mutation leaves a durable record.
	statePath := statePathOf(testTarget())
	claimIdx, fileWriteIdx, redeployIdx := -1, -1, -1
	for i, c := range f.callList() {
		if claimIdx < 0 && c == "WriteFileOrdinary:"+statePath {
			claimIdx = i
		}
		if fileWriteIdx < 0 && c == "WriteFileOrdinary:"+testPath {
			fileWriteIdx = i
		}
		if redeployIdx < 0 && strings.HasPrefix(c, "RedeployApp:") {
			redeployIdx = i
		}
	}
	if claimIdx < 0 {
		t.Fatal("no pending state claim was written")
	}
	if fileWriteIdx <= claimIdx {
		t.Errorf("destination write at %d does not follow the claim at %d", fileWriteIdx, claimIdx)
	}
	if redeployIdx <= claimIdx {
		t.Errorf("redeploy at %d does not follow the claim at %d", redeployIdx, claimIdx)
	}
}

func TestReconcileCreateDeployFailureIsRetried(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.apps, testApp)
	f.failCreateAfterWrite = true

	first, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil {
		t.Fatal("expected error on failed create deploy")
	}
	if first.Converged {
		t.Error("Converged = true despite failed create")
	}
	// The registration exists but the deploy failed: the durable state must be
	// a pending claim so the next pass retries instead of adopting.
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || !st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want pending claim for the current revision", st, ok)
	}

	// The failed deploy leaves the app in a settled-but-broken state; a fresh
	// reconciler must redeploy the owned app rather than create a duplicate.
	f.mu.Lock()
	f.apps[testApp].state = truenas.AppStateCrashed
	f.mu.Unlock()
	f.failCreateAfterWrite = false

	rec2 := newTestReconciler(f)
	second, err := rec2.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if !second.Converged {
		t.Error("second Converged = false, want true")
	}
	want := []Action{{Kind: RedeployAction, App: testApp, Path: testPath}}
	if !equalActions(second.Actions, want) {
		t.Errorf("second Actions = %v, want redeploy only", second.Actions)
	}
	st, ok = readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record", st, ok)
	}
}

func TestReconcileCreateCrashedFailsNotConverged(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.apps, testApp)
	f.createState = truenas.AppStateCrashed

	// A fresh app whose create job succeeds but settles CRASHED is a failed
	// apply, not a convergence: the revision must not be recorded as applied.
	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil {
		t.Fatal("expected an error when the created app settles CRASHED")
	}
	if !strings.Contains(err.Error(), "CRASHED") {
		t.Errorf("error = %v, want a CRASHED create failure", err)
	}
	if res.Converged {
		t.Error("Converged = true despite a CRASHED create")
	}
	// The app was created and the claim was staged before the mutation, so the
	// durable state holds a pending claim for the current revision.
	if _, err := f.FindAppByName(context.Background(), testApp); err != nil {
		t.Fatalf("app was not created: %v", err)
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || !st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want a pending claim for the current revision", st, ok)
	}
}

func TestReconcileCrashedCreateRetriedAcrossInvocations(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.apps, testApp)
	f.createState = truenas.AppStateCrashed

	first, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil || first.Converged {
		t.Fatal("expected a non-converged error on a CRASHED create")
	}
	st, _ := readStateRecord(t, f, testTarget())
	if !st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v, want a pending claim for the current revision", st)
	}

	// A fresh process retries the pending apply. The app exists and crashes on
	// a second failed attempt would fail again, so this models the recovery:
	// the redeploy now succeeds and the apply is recorded.
	f.mu.Lock()
	f.apps[testApp].state = truenas.AppStateCrashed
	f.mu.Unlock()
	rec2 := newTestReconciler(f)
	second, err := rec2.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !second.Converged {
		t.Error("Converged = false on retry")
	}
	want := []Action{{Kind: RedeployAction, App: testApp, Path: testPath}}
	if !equalActions(second.Actions, want) {
		t.Errorf("retry Actions = %v, want redeploy only", second.Actions)
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record", st, ok)
	}
}

func TestReconcileStoppedAppDefersApplyWithoutRedeploy(t *testing.T) {
	f, rec := ownedFixture(t)
	f.mu.Lock()
	f.apps[testApp].state = truenas.AppStateStopped
	f.mu.Unlock()
	f.setFile(testPath, []byte("stale"))

	// An operator-stopped app with drift restores the file but defers the
	// apply: it is never redeployed, the revision is not recorded as applied,
	// and the pass reports the deferral instead of claiming convergence.
	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err == nil {
		t.Fatal("expected a deferral error for an operator-stopped app with drift")
	}
	if !strings.Contains(err.Error(), "operator-stopped") {
		t.Errorf("error = %v, want operator-stopped deferral", err)
	}
	if res.Converged {
		t.Error("Converged = true for a deferred stopped apply")
	}
	if res.FinalState != truenas.AppStateStopped {
		t.Errorf("FinalState = %q, want STOPPED", res.FinalState)
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("file was not restored")
	}
	if f.hasCall("RedeployApp:") {
		t.Error("stopped app was redeployed")
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || !st.Pending {
		t.Errorf("state = %+v (exists=%v), want a staged pending claim, not an applied record", st, ok)
	}
}

func TestReconcileStoppedAppDefersUntilRunning(t *testing.T) {
	f, rec := ownedFixture(t)
	f.mu.Lock()
	f.apps[testApp].state = truenas.AppStateStopped
	f.mu.Unlock()
	f.setFile(testPath, []byte("stale"))

	// While stopped, the apply is deferred and staged as pending.
	first, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a deferral error while the app is stopped")
	}
	if first.Converged {
		t.Error("Converged = true for a deferred stopped apply")
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Fatal("file was not restored while stopped")
	}
	st, _ := readStateRecord(t, f, testTarget())
	if !st.Pending {
		t.Errorf("state = %+v, want a staged pending claim", st)
	}

	// The operator starts the app. The next pass completes the deferred apply
	// with a single redeploy and records it as applied.
	f.mu.Lock()
	f.apps[testApp].state = truenas.AppStateRunning
	f.mu.Unlock()
	second, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile after start: %v", err)
	}
	if !second.Converged {
		t.Error("Converged = false after the app was started")
	}
	want := []Action{{Kind: RedeployAction, App: testApp, Path: testPath}}
	if !equalActions(second.Actions, want) {
		t.Errorf("Actions = %v, want redeploy only after start", second.Actions)
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record", st, ok)
	}
}

func TestReconcileAmbiguousAppRefused(t *testing.T) {
	f, rec := ownedFixture(t)
	f.mu.Lock()
	f.apps[testApp].config = ownedConfig("/mnt/pool/apps/other/docker-compose.yml")
	f.mu.Unlock()
	f.setFile(testPath, []byte("stale"))

	_, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err == nil {
		t.Fatal("expected refusal for an app that does not reference the destination")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("error = %v, want ambiguous-app refusal", err)
	}
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("ambiguous app was mutated: %q", c)
		}
	}
	if string(f.files[testPath]) == string(testCompose) {
		t.Error("file was overwritten despite refusal")
	}
}

func TestReconcileDestinationInReservedStateNamespaceRejected(t *testing.T) {
	f, rec := ownedFixture(t)
	// A destination that carries the reserved apply-state suffix can never be
	// valid: another target's sidecar is derived from that exact path. The
	// rejection must happen during validation, before any API call or mutation.
	sidecar := testPath + stateFileSuffix
	if sidecar == testPath {
		t.Fatal("test setup error: sidecar equals destination")
	}
	_, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: sidecar}, testCompose)
	if err == nil {
		t.Fatal("expected rejection for a destination in the reserved apply-state namespace")
	}
	if !strings.Contains(err.Error(), "reserved") {
		t.Errorf("error = %v, want reserved-suffix rejection", err)
	}
	if len(f.callList()) != 0 {
		t.Errorf("reserved destination reached the API: %v", f.callList())
	}
}

func TestConfigReferencesPath(t *testing.T) {
	cases := []struct {
		name string
		cfg  map[string]any
		want bool
	}{
		{"include as decoded any list", map[string]any{"include": []any{testPath}}, true},
		{"include as native string list", map[string]any{"include": []string{testPath}}, true},
		{"include list with multiple paths", map[string]any{"include": []any{"/mnt/pool/apps/other/compose.yml", testPath}}, true},
		{"include canonicalizes to destination", map[string]any{"include": []any{"/mnt/pool/apps/mytool/../mytool/docker-compose.yml"}}, true},
		{"include references a different path", map[string]any{"include": []any{"/mnt/pool/apps/other/compose.yml"}}, false},
		{"include is a substring not equal to destination", map[string]any{"include": []any{testPath + ".bak"}}, false},
		{"include differs only by case", map[string]any{"include": []any{"/mnt/pool/apps/MyTool/docker-compose.yml"}}, false},
		{"document has no include", map[string]any{"services": map[string]any{}}, false},
		{"include is a scalar", map[string]any{"include": testPath}, false},
		{"destination appears only as a volume", map[string]any{"services": map[string]any{"web": map[string]any{"volumes": []any{testPath + ":/x:ro"}}}}, false},
		{"destination appears only as an env value", map[string]any{"services": map[string]any{"web": map[string]any{"environment": map[string]any{"P": testPath}}}}, false},
		{"destination appears only in a label", map[string]any{"services": map[string]any{}, "labels": map[string]any{"com.example.path": testPath}}, false},
		{"destination appears only as a top-level string", map[string]any{"description": testPath}, false},
		{"create-request envelope wrapper is not the stored shape", map[string]any{"custom_compose_config": map[string]any{"include": []any{testPath}, "services": map[string]any{}}}, false},
		{"string-form compose config", map[string]any{"custom_compose_config_string": "services: {}"}, false},
		{"include under a different key", map[string]any{"compose_config": map[string]any{"include": []any{testPath}}}, false},
		{"empty config", map[string]any{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := configReferencesPath(tc.cfg, testPath); got != tc.want {
				t.Errorf("configReferencesPath = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestReconcileCreateVerifyAdoptNoOpWithStoredEnvelope is the end-to-end
// envelope fixture over the version-matched TS-25.10.10 middleware behavior:
// the create request carries the config wrapped in custom_compose_config, the
// middleware unwraps it and stores the raw compose document, and app.config
// replies with that document verbatim (top-level include). A fresh target
// must converge through create plus verification, a fresh invocation must
// then adopt the converged target with zero mutations, and the following pass
// must be a true no-op.
func TestReconcileCreateVerifyAdoptNoOpWithStoredEnvelope(t *testing.T) {
	f := newFakeClient()
	rec := newTestReconciler(f)

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("first pass: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testPath},
		{Kind: CreateAppAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	// The create REQUEST keeps the wrapped envelope: the services document
	// plus the include list as separate request fields.
	if f.lastCreate == nil {
		t.Fatal("CreateApp was not called")
	}
	if len(f.lastCreate.Include) != 1 || f.lastCreate.Include[0] != testPath {
		t.Errorf("create include = %v, want [%s]", f.lastCreate.Include, testPath)
	}
	if f.lastCreate.ComposeConfig == nil || f.lastCreate.ComposeConfig["services"] == nil {
		t.Errorf("create config = %v, want the services document", f.lastCreate.ComposeConfig)
	}
	// The STORED config is the unwrapped compose document that app.config
	// replies with, and it verifies ownership through the top-level include.
	f.mu.Lock()
	stored := f.apps[testApp].config
	f.mu.Unlock()
	if _, wrapped := stored["custom_compose_config"]; wrapped {
		t.Errorf("stored config carries the request envelope: %v", stored)
	}
	if !configReferencesPath(stored, testPath) {
		t.Errorf("stored config %v does not verify ownership after create", stored)
	}

	// A fresh invocation adopts the converged target with zero mutations.
	rec2 := newTestReconciler(f)
	before := len(f.callList())
	res2, err := rec2.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("adoption pass: %v", err)
	}
	if !res2.Converged || len(res2.Actions) != 0 {
		t.Errorf("adoption pass: converged=%v actions=%v, want converged with no actions", res2.Converged, res2.Actions)
	}
	for _, c := range f.callList()[before:] {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("adoption pass mutated the target: %q", c)
		}
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record after adoption", st, ok)
	}

	// The next pass is a true no-op.
	before = len(f.callList())
	res3, err := rec2.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("no-op pass: %v", err)
	}
	if !res3.Converged || len(res3.Actions) != 0 {
		t.Errorf("no-op pass: converged=%v actions=%v, want converged with no actions", res3.Converged, res3.Actions)
	}
	for _, c := range f.callList()[before:] {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("no-op pass wrote or mutated: %q", c)
		}
	}
}

// TestReconcileWrappedEnvelopeConfigRefused keeps the fail-safe boundary: the
// custom_compose_config wrapper is the app.create REQUEST envelope, not the
// stored app.config shape the supported contract proves. A config carrying
// only the wrapped form is unproven and must be refused as ambiguous with
// zero mutations, never taken over.
func TestReconcileWrappedEnvelopeConfigRefused(t *testing.T) {
	f := newFakeClient()
	f.setFile(testPath, testCompose)
	f.addApp(testApp, truenas.AppStateRunning, map[string]any{
		"custom_compose_config": map[string]any{
			"include":  []any{testPath},
			"services": map[string]any{},
		},
	})
	rec := newTestReconciler(f)

	_, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("flow = (%v), want ambiguous-app refusal for the wrapped envelope", err)
	}
	assertNoAppMutation(t, f)
}

func TestReconcileFalsePositiveConfigRefused(t *testing.T) {
	f, rec := ownedFixture(t)
	// The destination path appears in the config only as a label value, while
	// the actual include points at a different file. A recursive string match
	// would treat this app as owned; the bounded include check must not.
	f.mu.Lock()
	f.apps[testApp].config = map[string]any{
		"include":  []any{"/mnt/pool/apps/other/docker-compose.yml"},
		"services": map[string]any{},
		"labels":   map[string]any{"com.example.destination": testPath},
	}
	f.mu.Unlock()
	f.setFile(testPath, []byte("stale"))

	_, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil {
		t.Fatal("expected refusal: the destination is not in the app's include field")
	}
	if !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("error = %v, want ambiguous-app refusal", err)
	}
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("false-positive config was mutated: %q", c)
		}
	}
	if string(f.files[testPath]) == string(testCompose) {
		t.Error("file was overwritten despite refusal")
	}
}

func TestReconcileSameAppAliasSerialized(t *testing.T) {
	// Two targets that share an app name but use different destinations both
	// act on the same app, so their mutations must not interleave.
	f := newFakeClient()
	pathA := "/mnt/pool/apps/mytool/a.yml"
	pathB := "/mnt/pool/apps/mytool/b.yml"
	f.addApp(testApp, truenas.AppStateRunning, map[string]any{
		"include":  []any{pathA, pathB},
		"services": map[string]any{},
	})
	f.setFile(pathA, []byte("stale-a"))
	f.setFile(pathB, []byte("stale-b"))
	f.gate = make(chan struct{})
	f.gateArrived = make(chan struct{}, 1)
	rec := newTestReconciler(f)

	targetA := Target{AppName: testApp, Path: pathA}
	targetB := Target{AppName: testApp, Path: pathB}
	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errA = rec.Reconcile(context.Background(), targetA, testCompose)
	}()
	select {
	case <-f.gateArrived:
	case <-time.After(2 * time.Second):
		t.Fatal("first reconcile never reached a gated mutation")
	}
	callsBefore := len(f.callList())

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errB = rec.Reconcile(context.Background(), targetB, testCompose)
	}()
	time.Sleep(30 * time.Millisecond)
	if got := len(f.callList()); got != callsBefore {
		t.Errorf("same-app alias made %d calls while the app lock was held", got-callsBefore)
	}
	close(f.gate)
	wg.Wait()
	if errA != nil {
		t.Fatalf("reconcile A: %v", errA)
	}
	if errB != nil {
		t.Fatalf("reconcile B: %v", errB)
	}
}

func TestReconcileSameDestinationAliasSerialized(t *testing.T) {
	// Two different apps that include the same destination file both act on
	// that file, so their mutations must not interleave.
	f := newFakeClient()
	shared := "/mnt/pool/apps/shared/compose.yml"
	f.addApp("app-one", truenas.AppStateRunning, map[string]any{
		"include": []any{shared}, "services": map[string]any{},
	})
	f.addApp("app-two", truenas.AppStateRunning, map[string]any{
		"include": []any{shared}, "services": map[string]any{},
	})
	f.setFile(shared, []byte("stale"))
	f.gate = make(chan struct{})
	f.gateArrived = make(chan struct{}, 1)
	rec := newTestReconciler(f)

	targetOne := Target{AppName: "app-one", Path: shared}
	targetTwo := Target{AppName: "app-two", Path: shared}
	var wg sync.WaitGroup
	var errOne, errTwo error
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errOne = rec.Reconcile(context.Background(), targetOne, testCompose)
	}()
	select {
	case <-f.gateArrived:
	case <-time.After(2 * time.Second):
		t.Fatal("first reconcile never reached a gated mutation")
	}
	callsBefore := len(f.callList())

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errTwo = rec.Reconcile(context.Background(), targetTwo, testCompose)
	}()
	time.Sleep(30 * time.Millisecond)
	if got := len(f.callList()); got != callsBefore {
		t.Errorf("same-destination alias made %d calls while the destination lock was held", got-callsBefore)
	}
	close(f.gate)
	wg.Wait()
	if errOne != nil {
		t.Fatalf("reconcile one: %v", errOne)
	}
	if errTwo != nil {
		t.Fatalf("reconcile two: %v", errTwo)
	}
}

func TestReconcileReadErrorAborts(t *testing.T) {
	f, rec := ownedFixture(t)
	permErr := errors.New("permission denied")
	f.readErrs[testPath] = permErr

	_, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err == nil {
		t.Fatal("expected error on failed read")
	}
	if !errors.Is(err, permErr) {
		t.Errorf("error = %v, want wrapped permission error", err)
	}
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("mutation happened despite read failure: %q", c)
		}
	}
}

func TestReconcileCreateJobFailure(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.apps, testApp)
	f.failCreate = true

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err == nil {
		t.Fatal("expected error on failed create job")
	}
	if res.Converged {
		t.Error("Converged = true despite failed create")
	}
	if !strings.Contains(err.Error(), "create") {
		t.Errorf("error = %v, want create failure", err)
	}
}

func TestReconcileRedeployJobFailureNotConverged(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))
	f.failRedeploy = true

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err == nil {
		t.Fatal("expected error on failed redeploy job")
	}
	if res.Converged {
		t.Error("Converged = true despite failed redeploy")
	}
	// The file write happened before the redeploy and must remain applied.
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("file write was rolled back or never applied")
	}
}

func TestReconcileRedeployCrashedFailsNotConverged(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))
	f.redeployState = truenas.AppStateCrashed

	// A change-triggered redeploy that settles CRASHED is a failed apply. The
	// reconciler must not claim convergence for it.
	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil {
		t.Fatal("expected an error when the redeploy settles CRASHED")
	}
	if !strings.Contains(err.Error(), "CRASHED") {
		t.Errorf("error = %v, want a CRASHED redeploy failure", err)
	}
	if res.Converged {
		t.Error("Converged = true despite a CRASHED redeploy")
	}
	// The file write landed but the apply was not recorded, so the durable
	// state holds a pending claim for the current revision.
	if string(f.files[testPath]) != string(testCompose) {
		t.Fatal("file write was not applied before the failed redeploy")
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || !st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want a pending claim for the current revision", st, ok)
	}
}

func TestReconcileCrashedRedeployRetriedAcrossInvocations(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))
	f.redeployState = truenas.AppStateCrashed

	first, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil || first.Converged {
		t.Fatal("expected a non-converged error on a CRASHED redeploy")
	}
	st, _ := readStateRecord(t, f, testTarget())
	if !st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v, want a pending claim for the current revision", st)
	}

	// A fresh process (a new reconciler) retries the redeploy, which now
	// succeeds, and records the apply.
	f.redeployState = truenas.AppStateRunning
	rec2 := newTestReconciler(f)
	second, err := rec2.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !second.Converged {
		t.Error("Converged = false on retry")
	}
	want := []Action{{Kind: RedeployAction, App: testApp, Path: testPath}}
	if !equalActions(second.Actions, want) {
		t.Errorf("retry Actions = %v, want redeploy only", second.Actions)
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record", st, ok)
	}
}

func TestReconcileRedeployTransitionalTimeoutKeepsPending(t *testing.T) {
	f := newFakeClient()
	f.setFile(testPath, testCompose)
	f.addApp(testApp, truenas.AppStateRunning, ownedConfig(testPath))
	f.setFile(testPath, []byte("stale"))
	// The redeploy leaves the app in a transitional state that never resolves,
	// so the post-redeploy settle times out. The apply stays pending for a
	// later retry rather than being recorded as applied.
	f.redeployState = truenas.AppStateDeploying
	rec := New(f, Options{SettleTimeout: 30 * time.Millisecond, PollInterval: 2 * time.Millisecond})

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil {
		t.Fatal("expected a settle timeout error")
	}
	if res.Converged {
		t.Error("Converged = true despite a transitional settle timeout")
	}
	if !strings.Contains(err.Error(), "settle") {
		t.Errorf("error = %v, want a settle timeout", err)
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || !st.Pending || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want a pending claim", st, ok)
	}
}

func TestReconcileWriteVerificationMismatch(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))
	f.readBackDiffers = true

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err == nil {
		t.Fatal("expected verification error on diverging read-back")
	}
	if res.Converged {
		t.Error("Converged = true despite verification mismatch")
	}
	if !strings.Contains(err.Error(), "converge") {
		t.Errorf("error = %v, want converge verification failure", err)
	}
}

func TestReconcileSettlesTransitionalApp(t *testing.T) {
	f, rec := ownedFixture(t)
	f.mu.Lock()
	f.apps[testApp].state = truenas.AppStateDeploying
	f.apps[testApp].config = ownedConfig(testPath)
	f.mu.Unlock()
	f.flipAfter = 2 // 3rd FindAppByName flips DEPLOYING to RUNNING
	f.setFile(testPath, []byte("stale"))

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	if res.FinalState != truenas.AppStateRunning {
		t.Errorf("FinalState = %q, want RUNNING after settle", res.FinalState)
	}
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testPath},
		{Kind: RedeployAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
}

func TestReconcileSettleTimeoutRefuses(t *testing.T) {
	f := newFakeClient()
	f.setFile(testPath, testCompose)
	f.addApp(testApp, truenas.AppStateDeploying, ownedConfig(testPath))
	f.setFile(testPath, []byte("stale"))
	rec := New(f, Options{SettleTimeout: 30 * time.Millisecond, PollInterval: 2 * time.Millisecond})

	_, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err == nil {
		t.Fatal("expected settle timeout error")
	}
	if !strings.Contains(err.Error(), "settle") {
		t.Errorf("error = %v, want settle timeout", err)
	}
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("mutation happened while app was unsettled: %q", c)
		}
	}
}

func TestReconcileOverlappingMutationsExcluded(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))
	f.gate = make(chan struct{})
	f.gateArrived = make(chan struct{}, 1)

	var wg sync.WaitGroup
	var errA, errB error
	var resA, resB Result
	target := Target{AppName: testApp, Path: testPath}

	wg.Add(1)
	go func() {
		defer wg.Done()
		resA, errA = rec.Reconcile(context.Background(), target, testCompose)
	}()

	// Wait for the first reconcile to reach a gated mutation.
	select {
	case <-f.gateArrived:
	case <-time.After(2 * time.Second):
		t.Fatal("first reconcile never reached a gated mutation")
	}
	callsBefore := len(f.callList())

	wg.Add(1)
	go func() {
		defer wg.Done()
		resB, errB = rec.Reconcile(context.Background(), target, testCompose)
	}()

	// The second reconcile must be blocked on the target lock and make no calls.
	time.Sleep(30 * time.Millisecond)
	if got := len(f.callList()); got != callsBefore {
		t.Errorf("second reconcile made %d calls while the first held the target lock", got-callsBefore)
	}

	close(f.gate)
	wg.Wait()

	if errA != nil {
		t.Fatalf("reconcile A: %v", errA)
	}
	if errB != nil {
		t.Fatalf("reconcile B: %v", errB)
	}
	if !resA.Converged {
		t.Error("reconcile A not converged")
	}
	wantA := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testPath},
		{Kind: RedeployAction, App: testApp, Path: testPath},
	}
	if !equalActions(resA.Actions, wantA) {
		t.Errorf("reconcile A actions = %v, want %v", resA.Actions, wantA)
	}
	if len(resB.Actions) != 0 {
		t.Errorf("reconcile B actions = %v, want no-op (first reconcile already converged)", resB.Actions)
	}
}

func TestReconcileDifferentTargetsRunInParallel(t *testing.T) {
	f, rec := ownedFixture(t)
	f.addApp("other", truenas.AppStateRunning, ownedConfig("/mnt/pool/apps/other/compose.yml"))
	f.setFile("/mnt/pool/apps/other/compose.yml", []byte("stale"))
	f.setFile(testPath, []byte("stale"))
	f.gate = make(chan struct{})

	var wg sync.WaitGroup
	targets := []Target{
		{AppName: testApp, Path: testPath},
		{AppName: "other", Path: "/mnt/pool/apps/other/compose.yml"},
	}
	var results = make([]Result, len(targets))
	var errs = make([]error, len(targets))
	for i, tgt := range targets {
		wg.Add(1)
		go func(i int, tgt Target) {
			defer wg.Done()
			results[i], errs[i] = rec.Reconcile(context.Background(), tgt, testCompose)
		}(i, tgt)
	}

	// Both targets must reach their gated mutations independently.
	deadline := time.After(2 * time.Second)
	for f.blockedMutations() < 2 {
		select {
		case <-deadline:
			t.Fatalf("only %d of 2 targets reached their mutation; targets are not independent", f.blockedMutations())
		case <-time.After(2 * time.Millisecond):
		}
	}
	close(f.gate)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("parallel reconcile deadlocked")
	}
	for i := range results {
		if errs[i] != nil {
			t.Errorf("reconcile %d: %v", i, errs[i])
		}
		if !results[i].Converged {
			t.Errorf("reconcile %d not converged", i)
		}
	}
}

func TestReconcileDoesNotModifyDesired(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))
	desired := append([]byte(nil), testCompose...)

	_, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, desired)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if string(desired) != string(testCompose) {
		t.Error("desired Compose bytes were modified")
	}
}

func TestReconcileNeverDeletesAppsOrData(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))

	_, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// The app and every file that existed before the run must still exist.
	if _, ok := f.apps[testApp]; !ok {
		t.Error("app was deleted")
	}
	for _, c := range f.callList() {
		lower := strings.ToLower(c)
		if strings.Contains(lower, "delete") || strings.Contains(lower, "remove") || strings.Contains(lower, "prune") {
			t.Errorf("forbidden operation issued: %q", c)
		}
	}
}

func TestValidateTargetRejectsInvalid(t *testing.T) {
	f := newFakeClient()
	rec := New(f, Options{AllowedRoot: "/mnt/pool/apps"})

	cases := []struct {
		name   string
		target Target
	}{
		{"empty name", Target{AppName: "", Path: testPath}},
		{"uppercase name", Target{AppName: "MyTool", Path: testPath}},
		{"leading digit", Target{AppName: "1tool", Path: testPath}},
		{"trailing hyphen", Target{AppName: "my-tool-", Path: testPath}},
		{"too long", Target{AppName: strings.Repeat("a", 41), Path: testPath}},
		{"empty path", Target{AppName: testApp, Path: ""}},
		{"relative path", Target{AppName: testApp, Path: "apps/mytool/compose.yml"}},
		{"dot dot", Target{AppName: testApp, Path: "/mnt/pool/../apps/mytool/compose.yml"}},
		{"non canonical", Target{AppName: testApp, Path: "/mnt/pool/apps/mytool/../mytool/compose.yml"}},
		{"filesystem root", Target{AppName: testApp, Path: "/"}},
		{"reserved state suffix", Target{AppName: testApp, Path: "/mnt/pool/apps/mytool/docker-compose.yml.reconciler-state"}},
		{"reserved state suffix only", Target{AppName: testApp, Path: "/mnt/pool/apps/mytool/.reconciler-state"}},
		{"outside root", Target{AppName: testApp, Path: "/mnt/other/compose.yml"}},
		{"root itself", Target{AppName: testApp, Path: "/mnt/pool/apps"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := rec.Reconcile(context.Background(), tc.target, testCompose)
			if err == nil {
				t.Fatalf("expected validation error for %+v", tc.target)
			}
			if len(f.callList()) != 0 {
				t.Errorf("invalid target reached the API: %v", f.callList())
			}
		})
	}
}

func TestValidateTargetAcceptsValid(t *testing.T) {
	tests := []string{
		testPath,
		"/mnt/pool/apps/mytool/compose.yaml",
		"/mnt/pool/apps/sub-dir_1/compose.yml",
	}
	for _, p := range tests {
		if err := (Target{AppName: testApp, Path: p}).validate(Options{AllowedRoot: "/mnt/pool/apps"}); err != nil {
			t.Errorf("validate(%q) = %v, want nil", p, err)
		}
	}
}

func TestTargetValidateWrapsInvalidTargetSentinel(t *testing.T) {
	// A caller can validate before constructing a client and report the
	// failure as a usage error via the sentinel, without parsing messages.
	err := (Target{AppName: "MyTool", Path: testPath}).Validate(Options{})
	if err == nil {
		t.Fatal("Validate() = nil, want an invalid-target error")
	}
	if !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("Validate() error %v does not wrap ErrInvalidTarget", err)
	}
	if !strings.Contains(err.Error(), "invalid target") {
		t.Errorf("Validate() error = %q, want the invalid-target report", err.Error())
	}
	// A valid target validates cleanly through the same entry point.
	if err := (Target{AppName: testApp, Path: testPath}).Validate(Options{}); err != nil {
		t.Errorf("Validate() on a valid target = %v, want nil", err)
	}
	// Reconcile reports the same sentinel for an invalid target.
	f := newFakeClient()
	rec := New(f, Options{})
	_, err = rec.Reconcile(context.Background(), Target{AppName: "1tool", Path: testPath}, testCompose)
	if !errors.Is(err, ErrInvalidTarget) {
		t.Errorf("Reconcile() error %v does not wrap ErrInvalidTarget", err)
	}
}

func equalActions(got, want []Action) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func orderWriteBeforeRedeploy(calls []string) bool {
	writeIdx, redeployIdx := -1, -1
	for i, c := range calls {
		if strings.HasPrefix(c, "WriteFile") && writeIdx < 0 {
			writeIdx = i
		}
		if strings.HasPrefix(c, "RedeployApp:") && redeployIdx < 0 {
			redeployIdx = i
		}
	}
	return writeIdx >= 0 && redeployIdx > writeIdx
}

func orderWriteBeforeCreate(calls []string) bool {
	writeIdx, createIdx := -1, -1
	for i, c := range calls {
		if strings.HasPrefix(c, "WriteFile") && writeIdx < 0 {
			writeIdx = i
		}
		if strings.HasPrefix(c, "CreateApp:") && createIdx < 0 {
			createIdx = i
		}
	}
	return writeIdx >= 0 && createIdx > writeIdx
}
