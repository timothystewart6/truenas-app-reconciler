package reconcile

import (
	"context"
	"strings"
	"testing"

	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

// runtimeClaim builds the durable record of a runtime-origin pending claim
// with the given spent attempts, as a failed or interrupted dispatch leaves it.
func runtimeClaim(compose []byte, attempts int) applyState {
	return applyState{
		Revision:       revisionOf(compose),
		Pending:        true,
		RuntimePending: true,
		RuntimeRepairs: runtimeRepairs{Revision: revisionOf(compose), Attempts: attempts},
	}
}

// noMutationCalls fails the test if any app mutation or file write was recorded.
func noMutationCalls(t *testing.T, f *fakeClient) {
	t.Helper()
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") || strings.HasPrefix(c, "WriteFile:") {
			t.Errorf("unexpected mutation call %q", c)
		}
	}
}

// F1: an explicitly unhealthy app the runtime comparison could not judge is
// reported as a failure with an actionable diagnostic, with no writes or
// redeploy and no convergence claim.

func TestReconcileCrashedUnjudgedFailsClosed(t *testing.T) {
	f, rec := driftedFixture(t, anchorCompose, truenas.AppStateCrashed,
		[]truenas.ContainerInfo{container("web", "cid-web", truenas.ContainerStateCrashed)})

	res, err := rec.Reconcile(context.Background(), testTarget(), anchorCompose)
	if err == nil {
		t.Fatal("expected a fail-closed error for a CRASHED app with indeterminate coverage")
	}
	if !strings.Contains(err.Error(), "CRASHED") || !strings.Contains(err.Error(), "refusing to claim convergence") {
		t.Errorf("error = %v, want the fail-closed diagnostic", err)
	}
	if res.Converged {
		t.Error("Converged = true despite an unjudged CRASHED app")
	}
	noMutationCalls(t, f)
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || st.Pending {
		t.Errorf("state = %+v (exists=%v), want the applied record untouched", st, ok)
	}
}

func TestReconcileCrashedAdoptionFailsClosed(t *testing.T) {
	// The same fail-closed rule covers a converged target with no apply record:
	// adoption must not bless a CRASHED app whose coverage was skipped.
	f, rec := ownedFixture(t)
	f.setFile(testPath, anchorCompose)
	f.apps[testApp].state = truenas.AppStateCrashed
	f.setContainers(testApp, []truenas.ContainerInfo{container("web", "cid-web", truenas.ContainerStateCrashed)})

	_, err := rec.Reconcile(context.Background(), testTarget(), anchorCompose)
	if err == nil || !strings.Contains(err.Error(), "CRASHED") {
		t.Fatalf("err = %v, want the fail-closed diagnostic on adoption", err)
	}
	noMutationCalls(t, f)
	if _, ok := readStateRecord(t, f, testTarget()); ok {
		t.Error("an apply record was written for a fail-closed adoption")
	}
}

func TestReconcileCrashedAnomalousNoFindingsFailsClosed(t *testing.T) {
	// A CRASHED app whose containers show no drift is contradictory under the
	// verified middleware semantics. The pass refuses to claim convergence
	// instead of trusting the anomaly.
	f, rec := driftedFixture(t, testCompose, truenas.AppStateCrashed, runningReplicas("web", 1))

	res, err := rec.Reconcile(context.Background(), testTarget(), testCompose)
	if err == nil || !strings.Contains(err.Error(), "CRASHED") {
		t.Fatalf("err = %v, want the fail-closed diagnostic", err)
	}
	if res.Converged {
		t.Error("Converged = true for an anomalous CRASHED app")
	}
	noMutationCalls(t, f)
}

func TestReconcileRuntimeSkipDisclosedOnRunningApp(t *testing.T) {
	// A healthy app whose detailed coverage was skipped discloses the skip on
	// the converged result instead of implying detailed verification.
	f, rec := driftedFixture(t, anchorCompose, truenas.AppStateRunning, runningReplicas("web", 1))

	res, err := rec.Reconcile(context.Background(), testTarget(), anchorCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged || len(res.Actions) != 0 {
		t.Errorf("res = %+v, want a converged no-op", res)
	}
	if res.RuntimeCheckSkipped == "" {
		t.Error("RuntimeCheckSkipped is empty, want the skip disclosed")
	}
	if res.FinalState != truenas.AppStateRunning {
		t.Errorf("FinalState = %q, want RUNNING", res.FinalState)
	}
	noMutationCalls(t, f)
}

// F2: the bounded runtime-repair ledger.

func TestReconcileRuntimeRepairFailureSpendsOneAttempt(t *testing.T) {
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	f.redeployContainers = runningReplicas("web", 1)

	_, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err == nil {
		t.Fatal("expected an error when the drift persists after redeploy")
	}
	st, ok := readStateRecord(t, f, testTarget())
	if !ok || !st.Pending || !st.RuntimePending {
		t.Fatalf("state = %+v (exists=%v), want a runtime-origin pending claim", st, ok)
	}
	if st.RuntimeRepairs.Revision != revisionOf(replicaCompose) || st.RuntimeRepairs.Attempts != 1 {
		t.Errorf("ledger = %+v, want one attempt keyed to the claimed revision", st.RuntimeRepairs)
	}
}

func TestReconcileRuntimeDispatchPersistedBeforeDispatch(t *testing.T) {
	// If the claim write fails, nothing dispatches: the budget is persisted
	// before the redeploy, so a failed persistence never reaches the app.
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	f.failWrite = true

	_, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err == nil {
		t.Fatal("expected an error when the claim cannot be persisted")
	}
	if f.hasCall("RedeployApp:") {
		t.Errorf("calls = %v, want no redeploy after a failed claim write", f.callList())
	}
}

func TestReconcileRuntimeInterruptedClaimResumesUnderCap(t *testing.T) {
	// A runtime-origin pending claim left by an interrupted dispatch is
	// recognized before generic pending handling: it resumes under the cap
	// instead of retrying without bound through the normal path.
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	setStateRecord(t, f, testTarget(), runtimeClaim(replicaCompose, 1))
	f.redeployContainers = runningReplicas("web", 2)

	res, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged || len(res.Actions) != 1 || res.Actions[0].Kind != RepairRuntimeAction {
		t.Fatalf("res = %+v, err = %v, want one repair action", res, err)
	}
	st, _ := readStateRecord(t, f, testTarget())
	if st.Pending || st.RuntimePending || st.RuntimeRepairs.Attempts != 0 {
		t.Errorf("state = %+v, want a cleared applied record", st)
	}
}

func TestReconcileRuntimeProofOfHealthClearsLedger(t *testing.T) {
	// A later conclusive observation of a healthy runtime clears the claim and
	// the ledger without another redeploy.
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 2))
	setStateRecord(t, f, testTarget(), runtimeClaim(replicaCompose, 2))

	res, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged || len(res.Actions) != 0 {
		t.Errorf("res = %+v, want a converged no-action outcome", res)
	}
	if f.hasCall("RedeployApp:") {
		t.Errorf("calls = %v, want no redeploy for proven health", f.callList())
	}
	st, _ := readStateRecord(t, f, testTarget())
	if st.Pending || st.RuntimePending || st.RuntimeRepairs.Attempts != 0 {
		t.Errorf("state = %+v, want a cleared applied record", st)
	}
}

func TestReconcileRuntimeExhaustedMakesNoMutations(t *testing.T) {
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	setStateRecord(t, f, testTarget(), runtimeClaim(replicaCompose, runtimeRepairAttemptLimit))

	_, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err == nil {
		t.Fatal("expected an exhaustion error at the cap")
	}
	if !strings.Contains(err.Error(), "further automatic redeploys are stopped") ||
		!strings.Contains(err.Error(), `service "web"`) {
		t.Errorf("error = %v, want the exhaustion diagnostic with findings", err)
	}
	noMutationCalls(t, f)
	st, _ := readStateRecord(t, f, testTarget())
	if st.RuntimeRepairs.Attempts != runtimeRepairAttemptLimit {
		t.Errorf("ledger = %+v, want the exhausted record untouched", st.RuntimeRepairs)
	}
}

func TestReconcileRuntimeExhaustedNonPendingRecordAlsoStops(t *testing.T) {
	// An exhausted ledger on an otherwise applied record stops runtime-only
	// dispatches through the fresh-detection path too, not only through claim
	// recognition.
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	setStateRecord(t, f, testTarget(), applyState{
		Revision:       revisionOf(replicaCompose),
		RuntimeRepairs: runtimeRepairs{Revision: revisionOf(replicaCompose), Attempts: runtimeRepairAttemptLimit},
	})

	_, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("err = %v, want the exhaustion error", err)
	}
	noMutationCalls(t, f)
}

func TestReconcileRuntimeExhaustedChangedInputStillApplies(t *testing.T) {
	// A material new desired state is not bound by the exhausted runtime
	// budget: the ordinary apply path proceeds and clears the ledger.
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	newCompose := []byte("services:\n  web:\n    image: nginx:alpine\n    deploy:\n      replicas: 2\n  cache:\n    image: redis:7\n")
	f.setFile(testPath, []byte("stale")) // installed differs from desired: needWrite
	f.redeployContainers = append(runningReplicas("web", 2), container("cache", "cid-cache", truenas.ContainerStateRunning))

	// Install the exhausted ledger for the OLD revision, then reconcile the new
	// desired bytes: the ledger is keyed to the old revision and the pass is a
	// normal apply.
	setStateRecord(t, f, testTarget(), applyState{
		Revision:       revisionOf(replicaCompose),
		RuntimeRepairs: runtimeRepairs{Revision: revisionOf(replicaCompose), Attempts: runtimeRepairAttemptLimit},
		Pending:        false,
	})

	res, err := rec.Reconcile(context.Background(), testTarget(), newCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want the changed-input apply to converge")
	}
	if !f.hasCall("RedeployApp:") {
		t.Error("no redeploy for the changed input")
	}
	st, _ := readStateRecord(t, f, testTarget())
	if st.Pending || st.Revision != revisionOf(newCompose) || st.RuntimeRepairs.Attempts != 0 {
		t.Errorf("state = %+v, want a fresh applied record for the new revision", st)
	}
}

func TestReconcileRuntimeMalformedLedgerFailsClosed(t *testing.T) {
	cases := []struct {
		name string
		st   applyState
	}{
		{"negative attempts", applyState{Revision: revisionOf(replicaCompose), RuntimeRepairs: runtimeRepairs{Revision: revisionOf(replicaCompose), Attempts: -1}}},
		{"over limit", applyState{Revision: revisionOf(replicaCompose), RuntimeRepairs: runtimeRepairs{Revision: revisionOf(replicaCompose), Attempts: runtimeRepairAttemptLimit + 1}}},
		{"attempts without revision", applyState{Revision: revisionOf(replicaCompose), RuntimeRepairs: runtimeRepairs{Attempts: 2}}},
		{"claim without attempts", applyState{Revision: revisionOf(replicaCompose), Pending: true, RuntimePending: true}},
		{"claim keyed elsewhere", applyState{Revision: revisionOf(replicaCompose), Pending: true, RuntimePending: true, RuntimeRepairs: runtimeRepairs{Revision: "other", Attempts: 1}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
			setStateRecord(t, f, testTarget(), tc.st)

			_, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
			if err == nil || !strings.Contains(err.Error(), "malformed") {
				t.Fatalf("err = %v, want the malformed-ledger stop", err)
			}
			noMutationCalls(t, f)
		})
	}
}

func TestReconcileRuntimeInterruptedClaimUnjudgableKeepsRecord(t *testing.T) {
	// A pass that cannot judge the runtime neither clears the ledger nor spends
	// another attempt; it reports the claim could not be verified.
	f, rec := driftedFixture(t, anchorCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	setStateRecord(t, f, testTarget(), runtimeClaim(anchorCompose, 1))

	_, err := rec.Reconcile(context.Background(), testTarget(), anchorCompose)
	if err == nil || !strings.Contains(err.Error(), "cannot judge") {
		t.Fatalf("err = %v, want the unjudgable-claim error", err)
	}
	noMutationCalls(t, f)
	st, _ := readStateRecord(t, f, testTarget())
	if st.RuntimeRepairs.Attempts != 1 {
		t.Errorf("ledger = %+v, want the attempt count untouched", st.RuntimeRepairs)
	}
}

func TestReconcileRuntimeLegacyPendingRecordRetriesNormally(t *testing.T) {
	// A legacy pending record without the runtime fields recovers through the
	// unchanged generic retry path.
	f, rec := driftedFixture(t, replicaCompose, truenas.AppStateRunning, runningReplicas("web", 1))
	setStateRecord(t, f, testTarget(), applyState{Revision: revisionOf(replicaCompose), Pending: true})
	f.redeployContainers = runningReplicas("web", 2)

	res, err := rec.Reconcile(context.Background(), testTarget(), replicaCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want the legacy pending retry to converge")
	}
	if !f.hasCall("RedeployApp:") {
		t.Error("no redeploy for the legacy pending retry")
	}
	st, _ := readStateRecord(t, f, testTarget())
	if st.Pending || st.RuntimePending {
		t.Errorf("state = %+v, want the claim cleared", st)
	}
}
