package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/timothystewart6/truenas-app-reconciler/internal/reconcile"
	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

func targetFor(name string) reconcile.Target {
	return reconcile.Target{AppName: name, Path: "/mnt/pool/apps/" + name + "/compose.yaml"}
}

func discoveryFor(names ...string) Discovery {
	disc := Discovery{}
	for _, name := range names {
		disc.Targets = append(disc.Targets, DiscoveredTarget{
			Target:  targetFor(name),
			Desired: []byte("services:\n  " + name + ":\n    image: example/" + name + ":1.0.0\n"),
		})
	}
	return disc
}

func ownedConfig(dest string) map[string]any {
	return map[string]any{"include": []any{dest}, "services": map[string]any{}}
}

func TestRunTwoMissingAppsCreateIndependentRegistrations(t *testing.T) {
	f := newFakeBatchClient()
	disc := discoveryFor("peanut", "plex")
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Outstanding() {
		t.Errorf("outstanding = %+v, want a clean batch", res.Outcomes)
	}
	counts := res.Counts()
	if counts[StatusApplied] != 2 {
		t.Errorf("applied = %d, want 2; outcomes %+v", counts[StatusApplied], res.Outcomes)
	}
	log := f.callLog()
	if countWith(log, "app.create peanut") != 1 || countWith(log, "app.create plex") != 1 {
		t.Errorf("expected one create per app, log: %v", log)
	}
	for _, name := range []string{"peanut", "plex"} {
		dest := targetFor(name).Path
		if _, ok := f.getFile(dest); !ok {
			t.Errorf("app %q compose file was not written", name)
		}
		if _, ok := f.getFile(dest + ".reconciler-state"); !ok {
			t.Errorf("app %q apply state was not recorded", name)
		}
	}
}

func TestRunSecondRunMakesZeroWrites(t *testing.T) {
	f := newFakeBatchClient()
	disc := discoveryFor("peanut", "plex")
	if _, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{}); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	before := f.callLog()
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if counts := res.Counts(); counts[StatusConverged] != 2 || counts[StatusApplied] != 0 {
		t.Errorf("second run counts = %+v, want 2 converged", counts)
	}
	log := f.callLog()[len(before):]
	for _, c := range log {
		if strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.create ") || strings.HasPrefix(c, "app.redeploy ") {
			t.Errorf("second run mutated: %s (log %v)", c, log)
		}
	}
}

func TestRunChangedAppOnlyChangesThatApp(t *testing.T) {
	f := newFakeBatchClient()
	disc := discoveryFor("peanut", "plex")
	if _, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{}); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	// A Plex-only edit: the new desired bytes differ, Peanut's do not.
	disc.Targets[1].Desired = []byte("services:\n  plex:\n    image: plexinc/pms-docker:1.43.7.0\n")
	before := f.callLog()
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	counts := res.Counts()
	if counts[StatusApplied] != 1 || counts[StatusConverged] != 1 {
		t.Errorf("counts = %+v, want 1 applied 1 converged", counts)
	}
	log := f.callLog()[len(before):]
	if countWith(log, "app.redeploy plex") != 1 {
		t.Errorf("expected one plex redeploy, log: %v", log)
	}
	for _, c := range log {
		if strings.Contains(c, "peanut") && (strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.redeploy ") || strings.HasPrefix(c, "app.create ")) {
			t.Errorf("peanut was mutated: %s", c)
		}
	}
}

// TestRunEachChangePathTouchesOnlyOwningApp walks the material change types one
// at a time across two apps: an image, a non-secret environment value, a volume
// declaration, and a resolved secret value arriving as rendered desired bytes,
// since discovery renders before this boundary. Each follows the ordinary
// per-app change pathway, re-writing and redeploying only the affected app
// while the sibling stays a converged no-op.
func TestRunEachChangePathTouchesOnlyOwningApp(t *testing.T) {
	f := newFakeBatchClient()
	disc := discoveryFor("peanut", "plex")
	if _, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{}); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	names := [2]string{"peanut", "plex"}
	changes := []struct {
		name    string
		app     int
		desired []byte
	}{
		{"image only", 1, []byte("services:\n  plex:\n    image: plexinc/pms-docker:1.43.7.0\n")},
		{"non-secret env only", 0, []byte("services:\n  peanut:\n    image: example/peanut:1.0.0\n    environment:\n      TZ: America/Chicago\n")},
		{"volume only", 1, []byte("services:\n  plex:\n    image: example/plex:1.0.0\n    volumes:\n      - /mnt/pool/plex:/config\n")},
		{"resolved secret only", 0, []byte("services:\n  peanut:\n    image: example/peanut:1.0.0\n    environment:\n      TOKEN: rotated-synthetic-value\n")},
	}
	for _, ch := range changes {
		other := 1 - ch.app
		disc.Targets[ch.app].Desired = ch.desired
		before := f.callLog()
		res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
		if err != nil {
			t.Fatalf("%s Run: %v", ch.name, err)
		}
		counts := res.Counts()
		if counts[StatusApplied] != 1 || counts[StatusConverged] != 1 {
			t.Errorf("%s: counts = %+v, want 1 applied 1 converged", ch.name, counts)
		}
		log := f.callLog()[len(before):]
		if countWith(log, "app.redeploy "+names[ch.app]) != 1 {
			t.Errorf("%s: want one redeploy of %s, log: %v", ch.name, names[ch.app], log)
		}
		for _, c := range log {
			if strings.Contains(c, names[other]) && (strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.redeploy ") || strings.HasPrefix(c, "app.create ")) {
				t.Errorf("%s: sibling %s was mutated: %s", ch.name, names[other], c)
			}
		}
	}
}

func TestRunSixtyAppsFailureIsolationAndRetry(t *testing.T) {
	f := newFakeBatchClient()
	var names []string
	for i := 0; i < 60; i++ {
		names = append(names, fmt.Sprintf("app%02d", i))
	}
	disc := discoveryFor(names...)
	// One app fails on its create dispatch; the other 59 complete.
	failedDest := targetFor("app42").Path
	f.dispatchErrs[failedDest] = errors.New("injected write failure")
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	counts := res.Counts()
	if counts[StatusApplied] != 59 || counts[StatusFailed] != 1 {
		t.Errorf("counts = %+v, want 59 applied 1 failed", counts)
	}
	var failedApp string
	for _, o := range res.Outcomes {
		if o.Status == StatusFailed {
			failedApp = o.App
		}
	}
	if failedApp != "app42" {
		t.Errorf("failed app = %q, want app42", failedApp)
	}
	// The failed app's compose file was never uploaded: its last good state
	// (here, nothing) is kept, and no create happened for it.
	if _, ok := f.getFile(failedDest); ok {
		t.Error("failed app compose file was uploaded despite the dispatch failure")
	}
	if countWith(f.callLog(), "app.create app42") != 0 {
		t.Error("failed app was created despite the write failure")
	}
	// Retry with the failure cleared: only the outstanding app mutates while
	// every app is checked.
	delete(f.dispatchErrs, failedDest)
	before := f.callLog()
	res, err = Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("retry Run: %v", err)
	}
	if res.Outstanding() {
		t.Errorf("retry outstanding: %+v", res.Outcomes)
	}
	log := f.callLog()[len(before):]
	if countWith(log, "app.create app42") != 1 {
		t.Errorf("retry did not create the outstanding app, log: %v", log)
	}
	for i, name := range names {
		if name == "app42" {
			continue
		}
		if countWith(log, "app.create "+name) != 0 || countWith(log, "app.redeploy "+name) != 0 {
			t.Errorf("retry mutated converged app %q (index %d)", name, i)
		}
	}
	// The retry checked every app: each one was looked up and its managed
	// files and apply state were read.
	reads := 0
	for _, c := range log {
		if strings.HasPrefix(c, "filesystem.get ") {
			reads++
		}
	}
	if reads < 120 {
		t.Errorf("retry reads = %d, want at least 120 (compose + apply state per app)", reads)
	}
}

func TestRunUnmanagedAppsAndDataUntouched(t *testing.T) {
	f := newFakeBatchClient()
	// An unmanaged app on the NAS and unrelated data must stay untouched.
	f.addApp("unmanaged", truenas.AppStateRunning, true, ownedConfig("/mnt/pool/apps/unmanaged/compose.yaml"))
	f.setFile("/mnt/pool/apps/unmanaged/compose.yaml", []byte("services:\n  unmanaged:\n    image: keep:me\n"))
	f.setFile("/mnt/pool/apps/unmanaged/secret.env", []byte("SECRET=do-not-touch"))
	disc := discoveryFor("plex")
	if _, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	log := f.callLog()
	for _, c := range log {
		if strings.Contains(c, "unmanaged") && !strings.HasPrefix(c, "app.query ") {
			t.Errorf("unmanaged app touched: %s", c)
		}
	}
	if content, _ := f.getFile("/mnt/pool/apps/unmanaged/secret.env"); string(content) != "SECRET=do-not-touch" {
		t.Error("unmanaged data was modified")
	}
}

func TestRunStoppedAppDefers(t *testing.T) {
	f := newFakeBatchClient()
	dest := targetFor("peanut").Path
	f.addApp("peanut", truenas.AppStateStopped, true, ownedConfig(dest))
	disc := discoveryFor("peanut")
	// The desired bytes differ, so a redeploy is required, but the app is
	// intentionally stopped: the pass defers and never starts it.
	disc.Targets[0].Desired = []byte("services:\n  peanut:\n    image: brandawg93/peanut:7.0.0\n")
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Outstanding() {
		t.Error("a deferral must keep the batch outstanding")
	}
	var deferred bool
	for _, o := range res.Outcomes {
		if o.Status == StatusDeferred && errors.Is(o.Err, reconcile.ErrDeferred) {
			deferred = true
		}
	}
	if !deferred {
		t.Errorf("outcomes = %+v, want a deferred outcome wrapping ErrDeferred", res.Outcomes)
	}
	if countWith(f.callLog(), "app.redeploy peanut") != 0 {
		t.Error("a stopped app was redeployed")
	}
	if countWith(f.callLog(), "app.start") != 0 {
		t.Error("a stopped app was started")
	}
}

func TestRunDockerNotRunningAbortsBeforeAnyMutation(t *testing.T) {
	f := newFakeBatchClient()
	f.dockerStatus = "FAILED"
	disc := discoveryFor("plex")
	_, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err == nil || !strings.Contains(err.Error(), "not RUNNING") {
		t.Fatalf("Run error = %v, want an unreliable-inventory abort", err)
	}
	for _, c := range f.callLog() {
		if strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.create ") || strings.HasPrefix(c, "app.redeploy ") || c == "app.query" {
			t.Errorf("mutation or inventory issued despite an unreliable docker state: %s", c)
		}
	}
}

func TestRunDockerStatusErrorAborts(t *testing.T) {
	f := newFakeBatchClient()
	f.dockerErr = errors.New("auth rejected")
	_, err := Run(context.Background(), f, discoveryFor("plex"), reconcile.Options{}, Options{})
	if err == nil || !strings.Contains(err.Error(), "docker service status") {
		t.Fatalf("Run error = %v, want a docker status failure", err)
	}
}

func TestRunInventoryErrorAborts(t *testing.T) {
	f := newFakeBatchClient()
	f.inventoryErr = fmt.Errorf("inventory: %w", truenas.ErrUnauthorized)
	_, err := Run(context.Background(), f, discoveryFor("plex"), reconcile.Options{}, Options{})
	if err == nil || !strings.Contains(err.Error(), "app inventory") {
		t.Fatalf("Run error = %v, want an inventory failure", err)
	}
}

// TestRunPreflightAbortCountsEveryDiscoveredApp covers the QA finding that a
// preflight guard abort undercounted the discovered set: valid apps whose
// work never started received no outcome, so the aggregate counts and the
// summary excluded them. Every discovered app must be recorded exactly once
// as unattempted, with the abort reason, alongside the recorded rejections,
// and no mutation may issue.
func TestRunPreflightAbortCountsEveryDiscoveredApp(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*fakeBatchClient)
		errWant string
	}{
		{"docker status error", func(f *fakeBatchClient) { f.dockerErr = errors.New("auth rejected") }, "docker service status"},
		{"docker not running", func(f *fakeBatchClient) { f.dockerStatus = "FAILED" }, "not RUNNING"},
		{"inventory failure", func(f *fakeBatchClient) { f.inventoryErr = truenas.ErrUnauthorized }, "app inventory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeBatchClient()
			tc.prepare(f)
			disc := Discovery{
				Targets:  discoveryFor("peanut", "plex").Targets,
				Rejected: []RejectedApp{{Name: "broken", Err: errors.New("malformed")}},
			}
			res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
			if err == nil || !strings.Contains(err.Error(), tc.errWant) {
				t.Fatalf("Run error = %v, want %q", err, tc.errWant)
			}
			counts := res.Counts()
			if counts[StatusRejected] != 1 {
				t.Errorf("counts = %+v, want the 1 rejection preserved", counts)
			}
			if counts[StatusUnattempted] != 2 {
				t.Errorf("counts = %+v, want both valid apps counted unattempted", counts)
			}
			if len(res.Outcomes) != 3 {
				t.Errorf("outcomes = %+v, want every discovered app counted exactly once", res.Outcomes)
			}
			if !res.Outstanding() {
				t.Error("an aborted batch must stay outstanding")
			}
			for _, o := range res.Outcomes {
				if o.Status == StatusUnattempted && (o.Err == nil || !strings.Contains(o.Err.Error(), "aborted before any work")) {
					t.Errorf("unattempted outcome for %q missing the abort reason", o.App)
				}
			}
			for _, c := range f.callLog() {
				if strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.create ") || strings.HasPrefix(c, "app.redeploy ") {
					t.Errorf("mutation issued despite the abort: %s", c)
				}
			}
		})
	}
}

func TestRunCatalogAppRefused(t *testing.T) {
	f := newFakeBatchClient()
	f.addApp("plex", truenas.AppStateRunning, false, map[string]any{"services": map[string]any{}})
	disc := discoveryFor("plex")
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Outstanding() {
		t.Error("a catalog app refusal must keep the batch outstanding")
	}
	for _, o := range res.Outcomes {
		if o.Status != StatusRejected || !strings.Contains(o.Err.Error(), "catalog") {
			t.Errorf("outcomes = %+v, want a catalog rejection", res.Outcomes)
		}
	}
	for _, c := range f.callLog() {
		if strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.create ") || strings.HasPrefix(c, "app.redeploy ") {
			t.Errorf("catalog app mutated: %s", c)
		}
	}
}

func TestRunAmbiguousOwnershipRefused(t *testing.T) {
	f := newFakeBatchClient()
	// The app exists but its registration points at a different destination.
	f.addApp("plex", truenas.AppStateRunning, true, ownedConfig("/mnt/pool/other/plex/compose.yaml"))
	disc := discoveryFor("plex")
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, o := range res.Outcomes {
		if o.Status != StatusRejected || !strings.Contains(o.Err.Error(), "ambiguous") {
			t.Errorf("outcomes = %+v, want an ambiguous-ownership rejection", res.Outcomes)
		}
	}
	for _, c := range f.callLog() {
		if strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.create ") || strings.HasPrefix(c, "app.redeploy ") {
			t.Errorf("ambiguous app mutated: %s", c)
		}
	}
}

func TestRunMachineWideAuthFailureStopsIssuingWork(t *testing.T) {
	f := newFakeBatchClient()
	f.unauthorized = true
	disc := discoveryFor("app1", "app2", "app3")
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err == nil || !errors.Is(err, truenas.ErrUnauthorized) {
		t.Fatalf("Run error = %v, want the machine-wide auth failure", err)
	}
	counts := res.Counts()
	if counts[StatusFailed] < 1 || counts[StatusFailed]+counts[StatusUnattempted] != 3 {
		t.Errorf("counts = %+v, want every app failed or unattempted", counts)
	}
	for _, o := range res.Outcomes {
		if o.Status == StatusUnattempted && o.Err == nil {
			t.Error("unattempted outcome without a reason")
		}
	}
}

func TestRunCancellationStopsIssuingWork(t *testing.T) {
	f := newFakeBatchClient()
	f.dispatchArrived = make(chan struct{}, 1)
	var names []string
	for i := 0; i < 8; i++ {
		names = append(names, fmt.Sprintf("app%02d", i))
	}
	disc := discoveryFor(names...)
	// A single reader processes apps one at a time, so only the first app's
	// write dispatch is in flight when cancellation lands. Its write blocks
	// until the context is cancelled, which is what makes the interruption
	// deterministic: with the default four readers the other in-flight apps
	// would race their own unblocked writes to completion, and the fake only
	// honours the context for the blocked path. The bounded reader matches
	// the interruption test and keeps the run stopped at exactly this app.
	blocked := make(chan struct{})
	f.blockWrites[targetFor(names[0]).Path] = blocked
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	var res Result
	go func() {
		r, err := Run(ctx, f, disc, reconcile.Options{}, Options{Readers: 1})
		res = r
		done <- err
	}()
	// Wait for the first mutation, then cancel: the run must stop issuing
	// new work and mark the rest unattempted.
	select {
	case <-f.dispatchArrived:
	case <-time.After(5 * time.Second):
		t.Fatal("no mutation dispatch arrived")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	counts := res.Counts()
	if counts[StatusUnattempted] == 0 {
		t.Errorf("counts = %+v, want the cancelled remainder unattempted", counts)
	}
	if counts[StatusFailed] == 0 {
		t.Errorf("counts = %+v, want the interrupted app failed", counts)
	}
	total := counts[StatusApplied] + counts[StatusConverged] + counts[StatusDeferred] + counts[StatusFailed] + counts[StatusUnattempted] + counts[StatusRejected]
	if total != 8 {
		t.Errorf("outcomes = %d, want every app accounted for", total)
	}
}

func TestRunMutationsAreSerialized(t *testing.T) {
	f := newFakeBatchClient()
	f.mutationDelay = 20 * time.Millisecond
	var names []string
	for i := 0; i < 12; i++ {
		names = append(names, fmt.Sprintf("app%02d", i))
	}
	disc := discoveryFor(names...)
	if _, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{Readers: 4}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	maxDispatch, maxAll := f.concurrency()
	if maxDispatch > 1 {
		t.Errorf("mutation dispatch concurrency = %d, want 1 (serialized mutations)", maxDispatch)
	}
	if maxAll > 4 {
		t.Errorf("total client call concurrency = %d, want at most 4 readers", maxAll)
	}
}

func TestRunRejectedDiscoveryAppsReported(t *testing.T) {
	f := newFakeBatchClient()
	disc := Discovery{
		Targets:  []DiscoveredTarget{{Target: targetFor("plex"), Desired: []byte("services:\n  plex:\n    image: plex:1.0.0\n")}},
		Rejected: []RejectedApp{{Name: "broken", Err: errors.New("malformed")}},
	}
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !res.Outstanding() {
		t.Error("a rejected app must keep the batch outstanding")
	}
	if res.Outcomes[0].App != "broken" || res.Outcomes[0].Status != StatusRejected {
		t.Errorf("outcomes = %+v, want the rejected app reported", res.Outcomes)
	}
}

// statePending reports the pending flag of a destination's durable apply-state
// record, if any.
func statePending(t *testing.T, f *fakeBatchClient, dest string) (pending, exists bool) {
	t.Helper()
	content, ok := f.getFile(dest + ".reconciler-state")
	if !ok {
		return false, false
	}
	var st map[string]any
	if err := json.Unmarshal(content, &st); err != nil {
		return false, false
	}
	p, _ := st["pending"].(bool)
	return p, true
}

// waitFor polls cond until it holds or the five-second budget expires.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 5s")
}

// TestRunInterruptedAfterComposeUploadRecoversWithoutDuplicateDeploy covers
// the acceptance scenario that crosses the orchestration and retained-state
// boundaries: a run interrupted after one app's compose file is uploaded but
// before its registration completes must leave the exact desired bytes and a
// staged pending claim behind, report that app as failed while the other
// converges, and the next run must finish the interrupted app exactly once
// through the durable claim without touching the converged app.
func TestRunInterruptedAfterComposeUploadRecoversWithoutDuplicateDeploy(t *testing.T) {
	f := newFakeBatchClient()
	// A single reader processes apps in sorted order, so the sibling alpha
	// fully applies before the last app (zebra) reaches its blocked create
	// dispatch. Blocking a create holds the batch mutation gate, so a
	// concurrent sibling would starve; the bounded reader makes the
	// interruption deterministic.
	f.blockCreates["zebra"] = make(chan struct{})
	f.createArrived = make(chan struct{}, 1)
	disc := discoveryFor("alpha", "zebra")
	zebraDest := targetFor("zebra").Path
	alphaDest := targetFor("alpha").Path

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Result, 1)
	go func() {
		res, err := Run(ctx, f, disc, reconcile.Options{}, Options{Readers: 1})
		if err != nil {
			t.Errorf("Run: %v", err)
		}
		done <- res
	}()
	// Wait until alpha has fully applied and zebra's create dispatch is
	// blocked, so cancellation lands with exactly one app outstanding and
	// zebra's compose upload already retained.
	waitFor(t, func() bool {
		if pending, exists := statePending(t, f, alphaDest); !exists || pending {
			return false
		}
		select {
		case <-f.createArrived:
			return true
		default:
			return false
		}
	})
	cancel()
	res := <-done

	// The interrupted app failed and stays outstanding; the converged app is
	// applied; the interrupted app was never created.
	counts := res.Counts()
	if counts[StatusFailed] != 1 || counts[StatusApplied] != 1 {
		t.Fatalf("counts = %+v, want 1 failed 1 applied", counts)
	}
	if f.hasApp("zebra") {
		t.Error("zebra was registered despite the interrupted run")
	}
	// The retained residue is the exact desired bytes plus a pending claim.
	want := []byte("services:\n  zebra:\n    image: example/zebra:1.0.0\n")
	if content, ok := f.getFile(zebraDest); !ok || !bytes.Equal(content, want) {
		t.Errorf("zebra compose = %q (exists=%v), want the exact desired bytes", content, ok)
	}
	if pending, exists := statePending(t, f, zebraDest); !exists || !pending {
		t.Errorf("zebra state pending = %v (exists=%v), want a staged pending claim", pending, exists)
	}

	// Release the block and retry: the pending claim drives recovery, the
	// interrupted app is created exactly once, and the converged app is not
	// mutated.
	close(f.blockCreates["zebra"])
	logBefore := f.callLog()
	res2, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{Readers: 1})
	if err != nil {
		t.Fatalf("retry Run: %v", err)
	}
	if res2.Outstanding() {
		t.Errorf("retry outstanding: %+v", res2.Outcomes)
	}
	delta := f.callLog()[len(logBefore):]
	if n := countWith(delta, "app.create zebra"); n != 1 {
		t.Errorf("retry created zebra %d times, want exactly 1 (no duplicate deployment)", n)
	}
	if n := countWith(delta, "app.redeploy zebra"); n != 0 {
		t.Errorf("retry redeployed zebra %d times, want 0", n)
	}
	if pending, exists := statePending(t, f, zebraDest); !exists || pending {
		t.Errorf("zebra state pending = %v (exists=%v), want an applied record", pending, exists)
	}
	for _, c := range delta {
		if strings.Contains(c, "alpha") &&
			(strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.create") || strings.HasPrefix(c, "app.redeploy")) {
			t.Errorf("retry mutated converged app alpha: %s", c)
		}
	}

	// A third run after recovery is a verified no-op: nothing is created,
	// redeployed, or written again, so the interrupted apply cannot be
	// duplicated by a later invocation.
	logBefore3 := f.callLog()
	res3, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{Readers: 1})
	if err != nil {
		t.Fatalf("third Run: %v", err)
	}
	if res3.Outstanding() {
		t.Errorf("third run outstanding: %+v", res3.Outcomes)
	}
	delta3 := f.callLog()[len(logBefore3):]
	for _, c := range delta3 {
		if strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.create") || strings.HasPrefix(c, "app.redeploy") {
			t.Errorf("third run mutated state: %s", c)
		}
	}
}

// TestRunRepairsRuntimeDriftThroughBatch forces a runtime-only repair through
// the batch orchestration: after both apps are converged, one app's live
// containers fall behind the desired replica count. The next run must repair
// that app through the serialized mutation gate with a RepairRuntimeAction
// and no file rewrite, leave the converged app untouched, and converge
// cleanly on the next run without churning the repair.
func TestRunRepairsRuntimeDriftThroughBatch(t *testing.T) {
	f := newFakeBatchClient()
	replicaDesired := []byte("services:\n  web:\n    image: nginx:alpine\n    deploy:\n      replicas: 2\n")
	disc := Discovery{Targets: []DiscoveredTarget{
		{Target: targetFor("plex"), Desired: replicaDesired},
		{Target: targetFor("peanut"), Desired: []byte("services:\n  peanut:\n    image: brandawg93/peanut:6.0.0\n")},
	}}
	// First run: both apps are created and converged.
	if _, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// plex falls behind: one running replica against a desired two.
	f.setContainers("plex", []truenas.ContainerInfo{
		{ID: "cid-web-0", ServiceName: "web", Image: "nginx:alpine", State: truenas.ContainerStateRunning},
	})
	f.redeployContainers = []truenas.ContainerInfo{
		{ID: "cid-web-0", ServiceName: "web", Image: "nginx:alpine", State: truenas.ContainerStateRunning},
		{ID: "cid-web-1", ServiceName: "web", Image: "nginx:alpine", State: truenas.ContainerStateRunning},
	}
	plexDest := targetFor("plex").Path
	logBefore := f.callLog()
	res, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("repair Run: %v", err)
	}
	counts := res.Counts()
	if counts[StatusApplied] != 1 || counts[StatusConverged] != 1 {
		t.Fatalf("counts = %+v, want 1 applied 1 converged", counts)
	}
	for _, o := range res.Outcomes {
		if o.App != "plex" {
			continue
		}
		if len(o.Actions) != 1 || o.Actions[0].Kind != reconcile.RepairRuntimeAction {
			t.Errorf("plex actions = %+v, want exactly one repair-runtime action", o.Actions)
		}
	}
	delta := f.callLog()[len(logBefore):]
	if n := countWith(delta, "app.redeploy plex"); n != 1 {
		t.Errorf("plex redeploy calls = %d, want 1", n)
	}
	composeWrites := 0
	for _, c := range delta {
		if c == "filesystem.put "+plexDest || c == "filesystem.put-ordinary "+plexDest {
			composeWrites++
		}
	}
	if composeWrites != 0 {
		t.Errorf("repair rewrote plex's compose file: %d writes", composeWrites)
	}
	if maxDispatch, _ := f.concurrency(); maxDispatch > 1 {
		t.Errorf("mutation dispatch concurrency = %d, want 1 (serialized redeploy)", maxDispatch)
	}
	for _, c := range delta {
		if strings.Contains(c, "peanut") &&
			(strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.create") || strings.HasPrefix(c, "app.redeploy")) {
			t.Errorf("repair mutated converged app peanut: %s", c)
		}
	}
	// The repaired app converges cleanly: a repeat run must not churn.
	logBefore = f.callLog()
	res2, err := Run(context.Background(), f, disc, reconcile.Options{}, Options{})
	if err != nil {
		t.Fatalf("repeat Run: %v", err)
	}
	if res2.Outstanding() {
		t.Errorf("repeat run outstanding: %+v", res2.Outcomes)
	}
	if counts2 := res2.Counts(); counts2[StatusConverged] != 2 {
		t.Errorf("repeat counts = %+v, want both apps converged", counts2)
	}
	for _, c := range f.callLog()[len(logBefore):] {
		if strings.HasPrefix(c, "filesystem.put") || strings.HasPrefix(c, "app.create") || strings.HasPrefix(c, "app.redeploy") {
			t.Errorf("repeat run churned: %s", c)
		}
	}
}
