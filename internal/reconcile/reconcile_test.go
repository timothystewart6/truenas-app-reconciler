package reconcile

import (
	"context"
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

// ownedConfig builds the app config a reconciler-created app carries.
func ownedConfig(path string) map[string]any {
	return map[string]any{
		"custom_compose_config": map[string]any{
			"include":  []any{path},
			"services": map[string]any{},
		},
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

func TestReconcileNoOpWhenConverged(t *testing.T) {
	f, rec := ownedFixture(t)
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
	for _, c := range f.callList() {
		if strings.HasPrefix(c, "WriteFile:") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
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

func TestReconcileStoppedAppWritesWithoutRedeploy(t *testing.T) {
	f, rec := ownedFixture(t)
	f.mu.Lock()
	f.apps[testApp].state = truenas.AppStateStopped
	f.mu.Unlock()
	f.setFile(testPath, []byte("stale"))

	res, err := rec.Reconcile(context.Background(), Target{AppName: testApp, Path: testPath}, testCompose)
	if err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	want := []Action{{Kind: WriteFileAction, App: testApp, Path: testPath}}
	if !equalActions(res.Actions, want) {
		t.Errorf("Actions = %v, want write only for a stopped app", res.Actions)
	}
	if f.hasCall("RedeployApp:") {
		t.Error("stopped app was redeployed")
	}
	if string(f.files[testPath]) != string(testCompose) {
		t.Error("file was not restored")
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
		if strings.HasPrefix(c, "WriteFile:") || strings.HasPrefix(c, "CreateApp:") || strings.HasPrefix(c, "RedeployApp:") {
			t.Errorf("ambiguous app was mutated: %q", c)
		}
	}
	if string(f.files[testPath]) == string(testCompose) {
		t.Error("file was overwritten despite refusal")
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
		if strings.HasPrefix(c, "WriteFile:") || strings.HasPrefix(c, "RedeployApp:") {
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
		if strings.HasPrefix(c, "WriteFile:") || strings.HasPrefix(c, "RedeployApp:") {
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
		if strings.HasPrefix(c, "WriteFile:") && writeIdx < 0 {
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
		if strings.HasPrefix(c, "WriteFile:") && writeIdx < 0 {
			writeIdx = i
		}
		if strings.HasPrefix(c, "CreateApp:") && createIdx < 0 {
			createIdx = i
		}
	}
	return writeIdx >= 0 && createIdx > writeIdx
}
