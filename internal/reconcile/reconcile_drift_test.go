package reconcile

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

// Compose fixtures for the runtime drift tests. Each is also installed as the
// converged destination file, so the only difference a pass can observe is the
// live container state.
var (
	replicaCompose = []byte("services:\n  web:\n    image: nginx:alpine\n    deploy:\n      replicas: 2\n")
	multiCompose   = []byte("services:\n  web:\n    image: nginx:alpine\n  db:\n    image: postgres:17\n")
	oneShotCompose = []byte("services:\n  web:\n    image: nginx:alpine\n  jobs:\n    image: alpine:latest\n    command: sh -c 'exit 0'\n")
	profileCompose = []byte("services:\n  web:\n    image: nginx:alpine\n  debug:\n    image: alpine:latest\n    profiles: [tools]\n")
	anchorCompose  = []byte("x-base: &base\n  image: nginx:alpine\nservices:\n  web:\n    <<: *base\n")
)

func container(service, id, state string) truenas.ContainerInfo {
	return truenas.ContainerInfo{ID: id, ServiceName: service, Image: "nginx:alpine", State: state}
}

func runningReplicas(service string, n int) []truenas.ContainerInfo {
	out := make([]truenas.ContainerInfo, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, container(service, fmt.Sprintf("cid-%s-%d", service, i), truenas.ContainerStateRunning))
	}
	return out
}

// driftedFixture returns a converged, applied target whose app is RUNNING with
// the given live containers, ready for a drift pass.
func driftedFixture(t *testing.T, compose []byte, state truenas.AppEntryState, containers []truenas.ContainerInfo) (*fakeClient, *Reconciler) {
	t.Helper()
	f, rec := ownedFixture(t)
	f.setFile(testPath, compose)
	f.apps[testApp].state = state
	f.setContainers(testApp, containers)
	// Seed the applied record for the exact desired bytes, so the pass is
	// otherwise a true no-op and the only possible trigger is runtime drift.
	setStateRecord(t, f, testTarget(), applyState{Revision: revisionOf(compose)})
	return f, rec
}

func TestReconcileRuntimeConvergedIsNoOp(t *testing.T) {
	f, rec := driftedFixture(t, testCompose, truenas.AppStateRunning, runningReplicas("web", 1))

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	if len(res.Actions) != 0 {
		t.Errorf("Actions = %v, want none", res.Actions)
	}
	if f.hasCall("RedeployApp") || f.hasCall("CreateApp") {
		t.Errorf("calls = %v, want no mutation for a converged app", f.callList())
	}
}

func TestReconcileRuntimeMissingReplicaRepairs(t *testing.T) {
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	f.redeployContainers = runningReplicas("web", 2)

	res, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	want := []Action{{Kind: RepairRuntimeAction, App: testApp, Path: testPath}}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	if !f.hasCall("RedeployApp") {
		t.Error("no redeploy was performed")
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(replicaCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record", st, ok)
	}
	// A repeat pass is now a true no-op: the repair must not churn.
	second, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if len(second.Actions) != 0 {
		t.Errorf("second Actions = %v, want none after repair", second.Actions)
	}
}

func TestReconcileRuntimePartialMultiContainerDriftRepairs(t *testing.T) {
	f, rec := driftedFixture(t, multiCompose, truenas.AppStateRunning,
		[]truenas.ContainerInfo{container("db", "cid-db", truenas.ContainerStateRunning)})
	f.redeployContainers = append(
		runningReplicas("web", 1),
		container("db", "cid-db", truenas.ContainerStateRunning),
	)

	res, err := rec.Reconcile(context.Background(), testTarget(), multiCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged || len(res.Actions) != 1 || res.Actions[0].Kind != RepairRuntimeAction {
		t.Fatalf("res = %+v, err = %v, want one repair action", res, err)
	}
}

func TestReconcileRuntimeCrashedAppRepairs(t *testing.T) {
	f, rec := driftedFixture(t, testCompose, truenas.AppStateCrashed,
		[]truenas.ContainerInfo{container("web", "cid-web", truenas.ContainerStateCrashed)})
	f.redeployContainers = runningReplicas("web", 1)

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged || len(res.Actions) != 1 || res.Actions[0].Kind != RepairRuntimeAction {
		t.Fatalf("res = %+v, want one repair action for a crashed app", res)
	}
	if res.FinalState != truenas.AppStateRunning {
		t.Errorf("FinalState = %q, want RUNNING", res.FinalState)
	}
}

func TestReconcileRuntimeRepairFailureKeepsPendingClaim(t *testing.T) {
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	// The redeploy job succeeds but the container is still missing: the
	// recovery failed and must be reported, not claimed.
	f.redeployContainers = runningReplicas("web", 1)

	res, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err == nil {
		t.Fatal("expected an error when the drift persists after redeploy")
	}
	if !strings.Contains(err.Error(), "still shows runtime drift") || !strings.Contains(err.Error(), `service "web"`) {
		t.Errorf("error = %v, want the drift findings reported", err)
	}
	if res.Converged {
		t.Error("Converged = true despite a failed repair")
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || !st.Pending {
		t.Errorf("state = %+v (exists=%v), want the pending claim kept for retry", st, ok)
	}
}

func TestReconcileRuntimeRedeployFailureKeepsPendingClaim(t *testing.T) {
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	f.failRedeploy = true

	_, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err == nil {
		t.Fatal("expected an error when the repair redeploy fails")
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || !st.Pending {
		t.Errorf("state = %+v (exists=%v), want the pending claim kept", st, ok)
	}
}

func TestReconcileRuntimeOneShotExitedIsNoOp(t *testing.T) {
	f, rec := driftedFixture(t, oneShotCompose, truenas.AppStateRunning, []truenas.ContainerInfo{
		container("web", "cid-web", truenas.ContainerStateRunning),
		{ID: "cid-jobs", ServiceName: "jobs", Image: "alpine:latest", State: truenas.ContainerStateExited},
	})

	res, err := rec.Reconcile(context.Background(), testTarget(), oneShotCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(res.Actions) != 0 {
		t.Errorf("Actions = %v, want none: an exited one-shot is a normal state", res.Actions)
	}
	if f.hasCall("RedeployApp") {
		t.Error("a one-shot exit must not trigger a redeploy")
	}
}

func TestReconcileRuntimeStoppedAppIsUntouched(t *testing.T) {
	// Removing every container of an app is indistinguishable from an operator
	// stop at the API level (the middleware reports STOPPED with empty
	// workloads), so a stopped app is never judged or started.
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateStopped, nil)

	res, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged || len(res.Actions) != 0 {
		t.Errorf("res = %+v, err = %v, want a no-op for a stopped app", res, err)
	}
	if f.hasCall("RedeployApp") || f.hasCall("CreateApp") {
		t.Errorf("calls = %v, want no mutation for a stopped app", f.callList())
	}
}

func TestReconcileRuntimeProfilesDocumentSkipsDriftCheck(t *testing.T) {
	// Which profiles are enabled on the target is not exposed through the
	// API, so a profiled document is indeterminate and never triggers repair.
	f, rec := driftedFixture(t, profileCompose, truenas.AppStateRunning, runningReplicas("web", 1))

	res, err := rec.Reconcile(context.Background(), testTarget(), profileCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(res.Actions) != 0 {
		t.Errorf("Actions = %v, want none for an indeterminate profiled document", res.Actions)
	}
	if res.RuntimeCheckSkipped == "" {
		t.Error("RuntimeCheckSkipped is empty, want the skip disclosed")
	}
	if f.hasCall("RedeployApp") {
		t.Error("a profiled document must not trigger a redeploy")
	}
}

func TestReconcileRuntimeIndeterminateDocumentSkipsDriftCheck(t *testing.T) {
	f, rec := driftedFixture(t, anchorCompose, truenas.AppStateRunning, runningReplicas("web", 1))

	res, err := rec.Reconcile(context.Background(), testTarget(), anchorCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(res.Actions) != 0 {
		t.Errorf("Actions = %v, want none for an indeterminate document", res.Actions)
	}
	if res.RuntimeCheckSkipped == "" {
		t.Error("RuntimeCheckSkipped is empty, want the skip disclosed")
	}
	if f.hasCall("RedeployApp") {
		t.Error("an indeterminate document must not trigger a redeploy")
	}
}

func TestReconcileRuntimeUnknownContainersAreIgnored(t *testing.T) {
	f, rec := driftedFixture(t, testCompose, truenas.AppStateRunning, []truenas.ContainerInfo{
		container("web", "cid-web", truenas.ContainerStateRunning),
		container("ghost", "cid-ghost", truenas.ContainerStateRunning),
	})

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(res.Actions) != 0 {
		t.Errorf("Actions = %v, want none: undeclared containers are not drift", res.Actions)
	}
	if f.hasCall("RedeployApp") {
		t.Error("undeclared containers must not trigger a redeploy")
	}
}

func TestReconcileRuntimeAdoptedAppWithDriftRepairs(t *testing.T) {
	// A converged target with no apply record is adopted; if the live
	// containers are drifted, the adoption pass repairs instead of blessing
	// the drift as converged.
	f, rec := ownedFixture(t)
	f.setFile(testPath, replicaCompose)
	f.setContainers(testApp, runningReplicas("web", 1))
	f.redeployContainers = runningReplicas("web", 2)

	res, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged || len(res.Actions) != 1 || res.Actions[0].Kind != RepairRuntimeAction {
		t.Fatalf("res = %+v, want one repair action on adoption", res)
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending || st.Revision != revisionOf(replicaCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record", st, ok)
	}
}

func TestReconcileRuntimeRepairTouchesOnlyDeclaredPaths(t *testing.T) {
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	f.redeployContainers = runningReplicas("web", 2)
	f.setFile("/mnt/pool/apps/mytool/unmanaged.env", []byte("SECRET=keep\n"))

	if _, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	for _, call := range f.callList() {
		var writePath string
		switch {
		case strings.HasPrefix(call, "WriteFileOrdinary:"):
			writePath = strings.TrimPrefix(call, "WriteFileOrdinary:")
		case strings.HasPrefix(call, "WriteFile:"):
			writePath = strings.TrimPrefix(call, "WriteFile:")
		default:
			continue
		}
		if writePath != testPath && writePath != statePathOf(testTarget()) {
			t.Errorf("wrote undeclared path %q", writePath)
		}
	}
	content, ok := f.files["/mnt/pool/apps/mytool/unmanaged.env"]
	if !ok || string(content) != "SECRET=keep\n" {
		t.Errorf("unmanaged file = %q (exists=%v), want untouched", content, ok)
	}
}

func TestReconcileRuntimeMissingRegistrationRecreatesWithoutTouchingData(t *testing.T) {
	// Removing the registration entirely makes the app disappear from
	// app.query; the create path recreates it and never deletes or rewrites
	// data the reconciler does not own.
	f, rec := ownedFixture(t)
	f.setFile(testPath, testCompose)
	f.setFile("/mnt/pool/apps/mytool/data/keep.txt", []byte("user data\n"))
	f.setContainers(testApp, runningReplicas("web", 1))
	delete(f.apps, testApp)

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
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
	content, ok := f.files["/mnt/pool/apps/mytool/data/keep.txt"]
	if !ok || string(content) != "user data\n" {
		t.Errorf("data file = %q (exists=%v), want preserved", content, ok)
	}
	for _, call := range f.callList() {
		var writePath string
		switch {
		case strings.HasPrefix(call, "WriteFileOrdinary:"):
			writePath = strings.TrimPrefix(call, "WriteFileOrdinary:")
		case strings.HasPrefix(call, "WriteFile:"):
			writePath = strings.TrimPrefix(call, "WriteFile:")
		default:
			continue
		}
		if writePath != testPath && writePath != statePathOf(testTarget()) {
			t.Errorf("wrote undeclared path %q", writePath)
		}
	}
}

func TestReconcileRuntimeFileDriftTakesPrecedenceAndRepairs(t *testing.T) {
	// When the file itself drifted, the ordinary apply path already redeploys;
	// the runtime check does not add a second mutation or a separate action.
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	f.setFile(testPath, []byte("stale"))
	f.redeployContainers = runningReplicas("web", 2)

	res, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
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
}
