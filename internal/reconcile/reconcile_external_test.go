package reconcile

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

// The tests below cover the managed-file and external-revision reconciliation
// added for issue #11: explicit non-secret managed files (including env files)
// reconciled for missing and modified drift, and the non-secret external
// revision signal with its delivery acknowledgment.

const (
	testEnvPath    = "/mnt/pool/apps/mytool/.env"
	testExtraPath  = "/mnt/pool/apps/mytool/extra.env"
	testEnvContent = "FOO=bar\n"
)

// externalTarget returns the fixture target with one managed env file and the
// given external signal.
func externalTarget(external ExternalSignal) Target {
	return Target{
		AppName:  testApp,
		Path:     testPath,
		Files:    []ManagedFile{{Path: testEnvPath, Content: []byte(testEnvContent)}},
		External: external,
	}
}

func TestReconcileManagedFileMissingRestoresAndRedeploys(t *testing.T) {
	f, rec := ownedFixture(t)
	target := externalTarget(ExternalSignal{})
	seedAppliedMarker(t, f)
	// The managed env file is absent while the Compose file is converged.

	res, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testEnvPath},
		{Kind: RedeployAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	if got := string(f.files[testEnvPath]); got != testEnvContent {
		t.Errorf("env file content = %q, want %q", got, testEnvContent)
	}
	if !orderWriteBeforeRedeploy(f.callList()) {
		t.Error("RedeployApp was not called after the managed file write")
	}
}

func TestReconcileManagedFileModifiedRestoresAndRedeploys(t *testing.T) {
	f, rec := ownedFixture(t)
	// An environment-only change: the Compose file stays converged while the
	// managed env file is modified behind the reconciler's back.
	f.setFile(testEnvPath, []byte("FOO=tampered\n"))
	target := externalTarget(ExternalSignal{})
	seedAppliedMarker(t, f)

	res, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testEnvPath},
		{Kind: RedeployAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	if got := string(f.files[testEnvPath]); got != testEnvContent {
		t.Errorf("env file content = %q, want %q", got, testEnvContent)
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("converged Compose file was modified")
	}
}

func TestReconcileMultipleManagedFilesPartialDrift(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testEnvPath, []byte(testEnvContent))  // converged
	f.setFile(testExtraPath, []byte("EXTRA=old\n")) // drifted
	target := Target{
		AppName: testApp,
		Path:    testPath,
		Files: []ManagedFile{
			{Path: testEnvPath, Content: []byte(testEnvContent)},
			{Path: testExtraPath, Content: []byte("EXTRA=new\n")},
		},
	}
	seedAppliedMarker(t, f)

	res, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// Only the drifted managed file is written; the converged one is untouched.
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testExtraPath},
		{Kind: RedeployAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	if f.hasCall("WriteFile:"+testEnvPath) || f.hasCall("WriteFileOrdinary:"+testEnvPath) {
		t.Error("converged managed file was rewritten")
	}
	if got := string(f.files[testExtraPath]); got != "EXTRA=new\n" {
		t.Errorf("extra env content = %q, want %q", got, "EXTRA=new\n")
	}
}

func TestReconcileComposeAndManagedFileDriftBothRestored(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testPath, []byte("stale"))
	f.setFile(testEnvPath, []byte("FOO=old\n"))
	target := externalTarget(ExternalSignal{})

	res, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	// The Compose file is restored first (declaration order), then managed
	// files, then one redeploy.
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testPath},
		{Kind: WriteFileAction, App: testApp, Path: testEnvPath},
		{Kind: RedeployAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("Compose file was not restored")
	}
	if got := string(f.files[testEnvPath]); got != testEnvContent {
		t.Errorf("env file content = %q, want %q", got, testEnvContent)
	}
}

func TestReconcileManagedFilesWithMissingAppWrittenBeforeCreate(t *testing.T) {
	f, rec := ownedFixture(t)
	delete(f.apps, testApp)
	delete(f.files, testPath)
	target := externalTarget(ExternalSignal{})

	res, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	want := []Action{
		{Kind: WriteFileAction, App: testApp, Path: testPath},
		{Kind: WriteFileAction, App: testApp, Path: testEnvPath},
		{Kind: CreateAppAction, App: testApp, Path: testPath},
	}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want %v", res.Actions, want)
	}
	calls := f.callList()
	envWriteIdx, createIdx := -1, -1
	for i, c := range calls {
		if envWriteIdx < 0 && c == "WriteFileOrdinary:"+testEnvPath {
			envWriteIdx = i
		}
		if createIdx < 0 && strings.HasPrefix(c, "CreateApp:") {
			createIdx = i
		}
	}
	if envWriteIdx < 0 || createIdx <= envWriteIdx {
		t.Error("managed file was not written before the app create")
	}
	// The create include stays bounded to the Compose destination; managed env
	// files are referenced from the Compose document, not the include list.
	if f.lastCreate == nil {
		t.Fatal("CreateApp was not called")
	}
	if len(f.lastCreate.Include) != 1 || f.lastCreate.Include[0] != testPath {
		t.Errorf("create include = %v, want only [%s]", f.lastCreate.Include, testPath)
	}
}

func TestReconcileSecretOnlyRotationRedeployWithoutGitChange(t *testing.T) {
	f, rec := ownedFixture(t)
	// A secret-only rotation: the Compose bytes (Git revision) are unchanged
	// and every managed file is converged, but the delivery mechanism published
	// a new acknowledged external revision.
	f.setFile(testEnvPath, []byte(testEnvContent))
	setStateRecord(t, f, testTarget(), applyState{
		Revision: revisionOf(testCompose),
		External: "rotation-1",
	})
	target := externalTarget(ExternalSignal{Revision: "rotation-2", Delivered: true})

	res, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	// No file write: the redeploy alone lets the app re-read its configuration.
	want := []Action{{Kind: RedeployAction, App: testApp, Path: testPath}}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want redeploy only", res.Actions)
	}
	st, ok := readStateRecord(t, f, target)
	if !ok || st.Pending || st.External != "rotation-2" || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want applied record for the new external revision", st, ok)
	}
}

func TestReconcileUnacknowledgedExternalRevisionStaysNoOp(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testEnvPath, []byte(testEnvContent))
	setStateRecord(t, f, testTarget(), applyState{
		Revision: revisionOf(testCompose),
		External: "rotation-1",
	})
	// The delivery mechanism has published a revision but not acknowledged
	// delivery: a periodic run must stay a no-op until it confirms delivery.
	target := externalTarget(ExternalSignal{Revision: "rotation-2", Delivered: false})

	res, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	if len(res.Actions) != 0 {
		t.Errorf("Actions = %v, want no-op for an unacknowledged revision", res.Actions)
	}
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("unexpected mutation call %q for an unacknowledged revision", c)
		}
	}
	st, ok := readStateRecord(t, f, target)
	if !ok || st.External != "rotation-1" {
		t.Errorf("state = %+v (exists=%v), want the recorded external revision unchanged", st, ok)
	}
}

func TestReconcileExternalRevisionConvergedRepeatIsNoOp(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testEnvPath, []byte(testEnvContent))
	target := externalTarget(ExternalSignal{Revision: "rotation-1", Delivered: true})

	first, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	if !first.Converged {
		t.Error("first Converged = false, want true")
	}
	wantFirst := []Action{{Kind: RedeployAction, App: testApp, Path: testPath}}
	if !equalActions(first.Actions, wantFirst) {
		t.Errorf("first Actions = %v, want redeploy to apply the delivered revision", first.Actions)
	}

	second, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("second Reconcile: %v", err)
	}
	if !second.Converged {
		t.Error("second Converged = false, want true")
	}
	if len(second.Actions) != 0 {
		t.Errorf("second Actions = %v, want no-op on the unchanged repeat run", second.Actions)
	}
	st, ok := readStateRecord(t, f, target)
	if !ok || st.Pending || st.External != "rotation-1" {
		t.Errorf("state = %+v (exists=%v), want the applied external revision retained", st, ok)
	}
}

func TestReconcileExternalRedeployFailureLeavesRetryableClaim(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testEnvPath, []byte(testEnvContent))
	setStateRecord(t, f, testTarget(), applyState{
		Revision: revisionOf(testCompose),
		External: "rotation-1",
	})
	f.failRedeploy = true
	target := externalTarget(ExternalSignal{Revision: "rotation-2", Delivered: true})

	first, err := rec.Reconcile(context.Background(), target, testCompose)
	if err == nil {
		t.Fatal("expected error on failed redeploy")
	}
	if first.Converged {
		t.Error("Converged = true despite failed redeploy")
	}
	// The interrupted apply must leave a pending claim carrying the new
	// external revision so a later pass retries it.
	st, ok := readStateRecord(t, f, target)
	if !ok || !st.Pending || st.External != "rotation-2" || st.Revision != revisionOf(testCompose) {
		t.Errorf("state = %+v (exists=%v), want pending claim for the new external revision", st, ok)
	}

	// A fresh reconciler (a new process) retries the redeploy even though the
	// files already converged.
	f.failRedeploy = false
	rec2 := newTestReconciler(f)
	second, err := rec2.Reconcile(context.Background(), target, testCompose)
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
	st, ok = readStateRecord(t, f, target)
	if !ok || st.Pending || st.External != "rotation-2" {
		t.Errorf("state = %+v (exists=%v), want applied record for the external revision", st, ok)
	}
}

func TestReconcileStoppedAppExternalRevisionDeferred(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testEnvPath, []byte(testEnvContent))
	setStateRecord(t, f, testTarget(), applyState{
		Revision: revisionOf(testCompose),
		External: "rotation-1",
	})
	f.mu.Lock()
	f.apps[testApp].state = truenas.AppStateStopped
	f.mu.Unlock()
	target := externalTarget(ExternalSignal{Revision: "rotation-2", Delivered: true})

	// An acknowledged external revision that needs recreation while the app
	// is operator-stopped is deferred, not applied: the stopped app is never
	// redeployed and the revision is never recorded as applied, because that
	// would claim running containers carry a state they never received.
	first, err := rec.Reconcile(context.Background(), target, testCompose)
	if err == nil {
		t.Fatal("expected a deferral error for an operator-stopped app")
	}
	if !strings.Contains(err.Error(), "operator-stopped") {
		t.Errorf("error = %v, want operator-stopped deferral", err)
	}
	if first.Converged {
		t.Error("Converged = true for a deferred stopped apply")
	}
	if f.hasCall("RedeployApp:") {
		t.Error("stopped app was redeployed")
	}
	st, ok := readStateRecord(t, f, target)
	if !ok || !st.Pending || st.External != "rotation-2" {
		t.Errorf("state = %+v (exists=%v), want a staged pending claim carrying the new external revision", st, ok)
	}

	// The operator starts the app. The next pass completes the deferred apply
	// with a single redeploy and records it as applied.
	f.mu.Lock()
	f.apps[testApp].state = truenas.AppStateRunning
	f.mu.Unlock()
	second, err := rec.Reconcile(context.Background(), target, testCompose)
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
	st, ok = readStateRecord(t, f, target)
	if !ok || st.Pending || st.External != "rotation-2" {
		t.Errorf("state = %+v (exists=%v), want applied record for the external revision", st, ok)
	}
}

func TestReconcileIncompleteExternalSignalIsNoOp(t *testing.T) {
	f, rec := ownedFixture(t)
	f.setFile(testEnvPath, []byte(testEnvContent))
	setStateRecord(t, f, testTarget(), applyState{
		Revision: revisionOf(testCompose),
		External: "rotation-1",
	})
	// An acknowledgment without a revision is an incomplete signal: the
	// reconciler cannot act on a delivery it cannot identify, so the run stays
	// a converged no-op instead of applying an unnamed revision.
	target := externalTarget(ExternalSignal{Revision: "", Delivered: true})

	res, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if !res.Converged {
		t.Error("Converged = false, want true")
	}
	if len(res.Actions) != 0 {
		t.Errorf("Actions = %v, want no-op for an incomplete signal", res.Actions)
	}
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "WriteFile") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("unexpected mutation call %q for an incomplete signal", c)
		}
	}
	st, ok := readStateRecord(t, f, target)
	if !ok || st.External != "rotation-1" {
		t.Errorf("state = %+v (exists=%v), want the recorded external revision unchanged", st, ok)
	}
}

func TestReconcileNeverTouchesUndeclaredFiles(t *testing.T) {
	f, rec := ownedFixture(t)
	// An externally managed secret file exists next to the managed files. The
	// reconciler must never write, delete, or record it.
	secretPath := "/mnt/pool/apps/mytool/.secrets.env"
	f.setFile(secretPath, []byte("TOKEN=externally-managed\n"))
	target := externalTarget(ExternalSignal{})
	f.setFile(testEnvPath, []byte("FOO=old\n"))

	_, err := rec.Reconcile(context.Background(), target, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if got := string(f.files[secretPath]); got != "TOKEN=externally-managed\n" {
		t.Errorf("undeclared file content = %q, want it untouched", got)
	}
	if f.hasCall("WriteFile:"+secretPath) || f.hasCall("WriteFileOrdinary:"+secretPath) {
		t.Error("undeclared file was written")
	}
	stateContent := string(f.files[statePathOf(target)])
	if strings.Contains(stateContent, "externally-managed") || strings.Contains(stateContent, "TOKEN") {
		t.Error("apply-state record references the undeclared file's content")
	}
}

func TestValidateTargetRejectsDuplicateManagedFiles(t *testing.T) {
	f := newFakeClient()
	rec := New(f, Options{AllowedRoot: "/mnt/pool/apps"})
	target := Target{
		AppName: testApp,
		Path:    testPath,
		Files: []ManagedFile{
			{Path: testEnvPath, Content: []byte("A=1\n")},
			{Path: testEnvPath, Content: []byte("B=2\n")},
		},
	}
	_, err := rec.Reconcile(context.Background(), target, testCompose)
	if err == nil {
		t.Fatal("expected rejection for duplicate managed file paths")
	}
	if !strings.Contains(err.Error(), "duplicates") {
		t.Errorf("error = %v, want duplicate-path rejection", err)
	}
	if len(f.callList()) != 0 {
		t.Errorf("invalid target reached the API: %v", f.callList())
	}
}

func TestValidateTargetRejectsManagedFileDuplicateOfDestination(t *testing.T) {
	f := newFakeClient()
	rec := New(f, Options{AllowedRoot: "/mnt/pool/apps"})
	target := Target{
		AppName: testApp,
		Path:    testPath,
		Files:   []ManagedFile{{Path: testPath, Content: []byte("services: {}\n")}},
	}
	_, err := rec.Reconcile(context.Background(), target, testCompose)
	if err == nil {
		t.Fatal("expected rejection for a managed file duplicating the destination")
	}
	if !strings.Contains(err.Error(), "duplicates") {
		t.Errorf("error = %v, want duplicate-path rejection", err)
	}
	if len(f.callList()) != 0 {
		t.Errorf("invalid target reached the API: %v", f.callList())
	}
}

func TestValidateTargetRejectsInvalidManagedFilePath(t *testing.T) {
	f := newFakeClient()
	rec := New(f, Options{AllowedRoot: "/mnt/pool/apps"})
	cases := []struct {
		name string
		path string
	}{
		{"outside root", "/mnt/other/.env"},
		{"relative path", "apps/mytool/.env"},
		{"dot dot", "/mnt/pool/apps/mytool/../mytool/.env"},
		{"reserved state suffix", "/mnt/pool/apps/mytool/.env.reconciler-state"},
		{"filesystem root", "/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := Target{
				AppName: testApp,
				Path:    testPath,
				Files:   []ManagedFile{{Path: tc.path, Content: []byte("A=1\n")}},
			}
			_, err := rec.Reconcile(context.Background(), target, testCompose)
			if err == nil {
				t.Fatalf("expected validation error for managed file %q", tc.path)
			}
			if len(f.callList()) != 0 {
				t.Errorf("invalid target reached the API: %v", f.callList())
			}
		})
	}
}

func TestValidateTargetAcceptsManagedFiles(t *testing.T) {
	target := Target{
		AppName: testApp,
		Path:    testPath,
		Files: []ManagedFile{
			{Path: testEnvPath, Content: []byte("A=1\n")},
			{Path: testExtraPath, Content: []byte("B=2\n")},
		},
	}
	if err := target.validate(Options{AllowedRoot: "/mnt/pool/apps"}); err != nil {
		t.Errorf("validate = %v, want nil", err)
	}
}

func TestReconcileSharedManagedFileSerialized(t *testing.T) {
	// Two apps share one managed env file. Their writes must not interleave:
	// the second reconciler waits on the shared path lock even though the apps
	// differ, and both converge.
	f := newFakeClient()
	pathA := "/mnt/pool/apps/alpha/docker-compose.yml"
	pathB := "/mnt/pool/apps/beta/docker-compose.yml"
	shared := "/mnt/pool/apps/shared/common.env"
	f.addApp("alpha", truenas.AppStateRunning, ownedConfig(pathA))
	f.addApp("beta", truenas.AppStateRunning, ownedConfig(pathB))
	f.setFile(pathA, []byte("stale"))
	f.setFile(pathB, []byte("stale"))
	f.setFile(shared, []byte("stale"))
	f.gate = make(chan struct{})
	f.gateArrived = make(chan struct{}, 1)
	rec := newTestReconciler(f)

	sharedFile := ManagedFile{Path: shared, Content: []byte("SHARED=ok\n")}
	targetA := Target{AppName: "alpha", Path: pathA, Files: []ManagedFile{sharedFile}}
	targetB := Target{AppName: "beta", Path: pathB, Files: []ManagedFile{sharedFile}}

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
		t.Errorf("second reconcile made %d calls while the shared managed file was locked", got-callsBefore)
	}
	close(f.gate)
	wg.Wait()
	if errA != nil {
		t.Fatalf("reconcile A: %v", errA)
	}
	if errB != nil {
		t.Fatalf("reconcile B: %v", errB)
	}
	if got := string(f.files[shared]); got != "SHARED=ok\n" {
		t.Errorf("shared file content = %q, want %q", got, "SHARED=ok\n")
	}
}
