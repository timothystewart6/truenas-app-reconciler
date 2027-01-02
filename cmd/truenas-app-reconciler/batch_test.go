package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const batchDestRoot = "/mnt/pool/apps"

// batchAppsDir creates the desired directory with one <name>/compose.yaml
// per app and returns its path.
func batchAppsDir(t *testing.T, apps map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range apps {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "compose.yaml"), []byte(content), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	return dir
}

func batchArgs(appsDir string) []string {
	return []string{"-apps-dir", appsDir, "-destination-root", batchDestRoot}
}

func batchDest(name string) string {
	return batchDestRoot + "/" + name + "/compose.yaml"
}

func TestRunBatchCreatesMissingAppsThenConverges(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := batchAppsDir(t, map[string]string{
		"peanut": "services:\n  peanut:\n    image: brandawg93/peanut:6.0.0\n",
		"plex":   "services:\n  plex:\n    image: plexinc/pms-docker:1.43.6.11212-fa660d0cd\n",
	})
	var stdout, stderr strings.Builder
	code := run(context.Background(), &stdout, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if len(f.callsFor("app.create")) != 2 {
		t.Errorf("app.create calls = %d, want 2; log: %v", len(f.callsFor("app.create")), f.callLog())
	}
	if content, _ := f.getFile(batchDest("plex")); !strings.Contains(string(content), "pms-docker") {
		t.Error("plex compose file was not written to the destination")
	}
	if !strings.Contains(stdout.String(), "batch:") {
		t.Errorf("stdout = %q, want a batch summary line", stdout.String())
	}

	// A second unchanged run converges with zero writes and zero redeploys.
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), &stdout, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("second run exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if len(f.callsFor("app.create")) != 2 {
		t.Errorf("second run created apps again: %v", f.callLog())
	}
	if len(f.callsFor("app.redeploy")) != 0 {
		t.Errorf("second run redeployed: %v", f.callLog())
	}
}

func TestRunBatchSecondRunMakesNoUploads(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := batchAppsDir(t, map[string]string{
		"plex": "services:\n  plex:\n    image: plexinc/pms-docker:1.43.6.11212-fa660d0cd\n",
	})
	if code := run(context.Background(), &strings.Builder{}, &strings.Builder{}, batchArgs(appsDir), testEnv(f, "test-api-key"), nil); code != exitOK {
		t.Fatalf("first run exit code = %d", code)
	}
	uploadsBefore := 0
	for _, c := range f.callLog() {
		if c == "filesystem.put" {
			uploadsBefore++
		}
	}
	run(context.Background(), &strings.Builder{}, &strings.Builder{}, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	uploadsAfter := 0
	for _, c := range f.callLog() {
		if c == "filesystem.put" {
			uploadsAfter++
		}
	}
	if uploadsAfter != uploadsBefore {
		t.Errorf("second run uploaded %d more files, want 0; log: %v", uploadsAfter-uploadsBefore, f.callLog())
	}
}

func TestRunBatchRendersVariablesAndPreservesLineEndings(t *testing.T) {
	f := newFakeMiddleware(t)
	// Comments and CRLF line endings survive the render, and the variable
	// reference resolves from the supplied process environment.
	authored := "services:\r\n  web:\r\n    # a comment\r\n    image: nginx:${TAG}\r\n"
	want := "services:\r\n  web:\r\n    # a comment\r\n    image: nginx:3.19\r\n"
	appsDir := batchAppsDir(t, map[string]string{"web": authored})
	environ := func() []string { return []string{"TAG=3.19"} }
	if code := run(context.Background(), &strings.Builder{}, &strings.Builder{}, batchArgs(appsDir), testEnv(f, "test-api-key"), environ); code != exitOK {
		t.Fatalf("exit code = %d", code)
	}
	got, ok := f.getFile(batchDest("web"))
	if !ok {
		t.Fatal("destination file missing")
	}
	if string(got) != want {
		t.Errorf("destination bytes = %q, want rendered %q", string(got), want)
	}
}

func TestRunBatchMalformedAppRejectedOthersSucceed(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := batchAppsDir(t, map[string]string{
		"plex":   "services:\n  plex:\n    image: plexinc/pms-docker:1.43.6.11212-fa660d0cd\n",
		"broken": "services:\n  web:\n    image: \"unterminated\n",
	})
	var stdout, stderr strings.Builder
	code := run(context.Background(), &stdout, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Errorf("exit code = %d, want 1 for a rejected app; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "broken") {
		t.Errorf("stderr = %q, want the rejected app reported", stderr.String())
	}
	rejectionLines := 0
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.Contains(line, "broken") {
			rejectionLines++
		}
	}
	if rejectionLines != 1 {
		t.Errorf("rejected app reported on %d lines, want exactly 1; stderr: %q", rejectionLines, stderr.String())
	}
	if len(f.callsFor("app.create")) != 1 {
		t.Errorf("app.create calls = %d, want 1 (only plex); log: %v", len(f.callsFor("app.create")), f.callLog())
	}
	if _, ok := f.getFile(batchDest("plex")); !ok {
		t.Error("the valid app was not reconciled")
	}
	if _, ok := f.getFile(batchDest("broken")); ok {
		t.Error("the malformed app's file was uploaded despite the rejection")
	}
}

func TestRunBatchMixedModesExitUsage(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := batchAppsDir(t, map[string]string{"plex": "services:\n  plex:\n    image: plex:1.0.0\n"})
	args := append(batchArgs(appsDir), "-app", "plex")
	code := run(context.Background(), &strings.Builder{}, &strings.Builder{}, args, testEnv(f, "test-api-key"), nil)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want 2 for a mixed invocation", code)
	}
	if len(f.callLog()) != 0 {
		t.Errorf("mixed invocation issued API calls: %v", f.callLog())
	}
}

func TestRunBatchIncompleteFlagsExitUsage(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := batchAppsDir(t, map[string]string{"plex": "services:\n  plex:\n    image: plex:1.0.0\n"})
	for _, args := range [][]string{
		{"-apps-dir", appsDir},
		{"-destination-root", batchDestRoot},
	} {
		code := run(context.Background(), &strings.Builder{}, &strings.Builder{}, args, testEnv(f, "test-api-key"), nil)
		if code != exitUsage {
			t.Fatalf("args %v exit code = %d, want 2", args, code)
		}
	}
	if len(f.callLog()) != 0 {
		t.Errorf("incomplete invocation issued API calls: %v", f.callLog())
	}
}

func TestRunBatchAllowedRootInBatchModeExitUsage(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := batchAppsDir(t, map[string]string{"plex": "services:\n  plex:\n    image: plex:1.0.0\n"})
	args := append(batchArgs(appsDir), "-allowed-root", batchDestRoot)
	code := run(context.Background(), &strings.Builder{}, &strings.Builder{}, args, testEnv(f, "test-api-key"), nil)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

func TestRunBatchEmptyDiscoveryExitUsage(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := t.TempDir()
	var stderr strings.Builder
	code := run(context.Background(), &strings.Builder{}, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want 2 for an empty discovery", code)
	}
	if !strings.Contains(stderr.String(), "no apps discovered") {
		t.Errorf("stderr = %q", stderr.String())
	}
	if len(f.callLog()) != 0 {
		t.Errorf("empty discovery issued API calls: %v", f.callLog())
	}
}

func TestRunBatchSymlinkExitUsage(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := t.TempDir()
	target := t.TempDir()
	if err := os.WriteFile(filepath.Join(target, "compose.yaml"), []byte("services:\n  plex:\n    image: plex:1.0.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(target, "compose.yaml"), filepath.Join(appsDir, "plex", "compose.yaml")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(appsDir, "plex"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stderr strings.Builder
	code := run(context.Background(), &strings.Builder{}, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want 2 for a symlinked Compose file", code)
	}
	if len(f.callLog()) != 0 {
		t.Errorf("symlinked input issued API calls: %v", f.callLog())
	}
}

func TestRunBatchPauseMakesNoAPICalls(t *testing.T) {
	f := newFakeMiddleware(t)
	appsDir := batchAppsDir(t, map[string]string{"plex": "services:\n  plex:\n    image: plex:1.0.0\n"})
	args := append(batchArgs(appsDir), "-maintenance-pause")
	var stdout strings.Builder
	code := run(context.Background(), &stdout, &strings.Builder{}, args, testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0 for a pause", code)
	}
	if !strings.Contains(stdout.String(), "paused") {
		t.Errorf("stdout = %q, want a paused line", stdout.String())
	}
	if len(f.callLog()) != 0 {
		t.Errorf("pause issued API calls: %v", f.callLog())
	}
}

func TestRunBatchDockerNotRunningExitFailed(t *testing.T) {
	f := newFakeMiddleware(t)
	f.setDockerStatus("FAILED")
	appsDir := batchAppsDir(t, map[string]string{"plex": "services:\n  plex:\n    image: plex:1.0.0\n"})
	var stderr strings.Builder
	code := run(context.Background(), &strings.Builder{}, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Fatalf("exit code = %d, want 1 for an unreliable inventory", code)
	}
	if !strings.Contains(stderr.String(), "not RUNNING") {
		t.Errorf("stderr = %q", stderr.String())
	}
	if len(f.callsFor("app.create")) != 0 {
		t.Errorf("apps created despite an unreliable inventory: %v", f.callLog())
	}
}

// TestRunBatchPreflightAbortCountsEveryDiscoveredApp covers the QA finding
// that a preflight guard abort undercounted the summary: valid apps whose
// work never started received no outcome, so only the rejected apps appeared
// in the totals. The summary must account for every discovered app exactly
// once, the rejection stays reported once, and nothing is mutated.
func TestRunBatchPreflightAbortCountsEveryDiscoveredApp(t *testing.T) {
	f := newFakeMiddleware(t)
	f.setDockerStatus("FAILED")
	appsDir := batchAppsDir(t, map[string]string{
		"plex":   "services:\n  plex:\n    image: plexinc/pms-docker:1.43.6.11212-fa660d0cd\n",
		"broken": "services:\n  web:\n    image: \"unterminated\n",
	})
	var stdout, stderr strings.Builder
	code := run(context.Background(), &stdout, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Fatalf("exit code = %d, want 1 for an unreliable inventory; stderr: %s", code, stderr.String())
	}
	summary := ""
	for _, line := range strings.Split(stdout.String(), "\n") {
		if strings.HasPrefix(line, "batch: ") {
			summary = line
		}
	}
	if !strings.Contains(summary, "batch: 2 apps") || !strings.Contains(summary, "1 rejected") || !strings.Contains(summary, "1 not attempted") {
		t.Errorf("summary = %q, want every discovered app counted: 1 rejected, 1 not attempted", summary)
	}
	notAttemptedLines := 0
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.Contains(line, "not attempted: app \"plex\"") {
			notAttemptedLines++
		}
	}
	if notAttemptedLines != 1 {
		t.Errorf("plex reported as not attempted on %d lines, want exactly 1; stderr: %q", notAttemptedLines, stderr.String())
	}
	if len(f.callsFor("app.create")) != 0 || len(f.callsFor("filesystem.put")) != 0 {
		t.Errorf("mutations despite the abort: %v", f.callLog())
	}
}

func TestRunBatchCatalogAppRejected(t *testing.T) {
	f := newFakeMiddleware(t)
	f.setCatalogApp("plex", "RUNNING", map[string]any{"services": map[string]any{}})
	appsDir := batchAppsDir(t, map[string]string{"plex": "services:\n  plex:\n    image: plex:1.0.0\n"})
	var stderr strings.Builder
	code := run(context.Background(), &strings.Builder{}, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Fatalf("exit code = %d, want 1 for a catalog app refusal", code)
	}
	if !strings.Contains(stderr.String(), "catalog") {
		t.Errorf("stderr = %q", stderr.String())
	}
	if len(f.callsFor("app.create")) != 0 || len(f.callsFor("app.redeploy")) != 0 {
		t.Errorf("catalog app mutated: %v", f.callLog())
	}
}

func TestRunBatchSingleModeStillRequiresItsFlags(t *testing.T) {
	f := newFakeMiddleware(t)
	code := run(context.Background(), &strings.Builder{}, &strings.Builder{}, []string{"-app", "plex"}, testEnv(f, "test-api-key"), nil)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want 2", code)
	}
}

func TestRunBatchSixtyAppsPagedInventorySharedClient(t *testing.T) {
	f := newFakeMiddleware(t)
	apps := map[string]string{}
	var names []string
	for i := 0; i < 60; i++ {
		name := fmt.Sprintf("app%02d", i)
		names = append(names, name)
		apps[name] = fmt.Sprintf("services:\n  %s:\n    image: example/%s:1.0.0\n", name, name)
	}
	appsDir := batchAppsDir(t, apps)
	var stdout strings.Builder
	code := run(context.Background(), &stdout, &strings.Builder{}, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stdout: %s", code, stdout.String())
	}
	// One shared client: one app session plus one lazily created transfer
	// session, each with a single handshake despite concurrent workers.
	if n := len(f.callsFor("auth.login_ex")); n != 2 {
		t.Errorf("auth.login_ex calls = %d, want 2 (app + transfer session, no duplicate handshakes); log: %v", n, f.callLog())
	}
	// The paged inventory scans the 60 apps in bounded pages (page size 20),
	// on top of the per-app lookups the reconcile core issues.
	if n := len(f.callsFor("app.query")); n < 4 {
		t.Errorf("app.query calls = %d, want at least 4 (paged inventory)", n)
	}
	if n := len(f.callsFor("app.create")); n != 60 {
		t.Errorf("app.create calls = %d, want 60", n)
	}
	for _, name := range names {
		if _, ok := f.getFile(batchDest(name)); !ok {
			t.Errorf("app %q destination missing", name)
		}
	}
	if !strings.Contains(stdout.String(), "batch: 60 apps") {
		t.Errorf("stdout = %q, want a 60-app summary", stdout.String())
	}
	// A second unchanged run creates nothing and uploads nothing.
	putsAfterFirstRun := len(f.callsFor("filesystem.put"))
	stdout.Reset()
	code = run(context.Background(), &stdout, &strings.Builder{}, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("second run exit code = %d, want 0", code)
	}
	if n := len(f.callsFor("app.create")); n != 60 {
		t.Errorf("second run created apps again: %d total", n)
	}
	if n := len(f.callsFor("filesystem.put")); n != putsAfterFirstRun {
		t.Errorf("second run wrote %d new files (total %d, want %d)", n-putsAfterFirstRun, n, putsAfterFirstRun)
	}
}

func TestRunBatchConvergedAppDisclosesSkippedRuntimeCheck(t *testing.T) {
	f := newFakeMiddleware(t)
	// A healthy app whose detailed runtime coverage was skipped (it reports
	// no containers, so the check refuses to judge) converges with the skip
	// disclosed, exactly as in single-app mode, so a converged batch can
	// never imply a detailed runtime verification that did not happen.
	compose := "services:\n  plex:\n    image: plex:1.0.0\n"
	f.setApp("plex", "RUNNING", map[string]any{
		"include":  []any{batchDest("plex")},
		"services": map[string]any{},
	})
	f.setFile(batchDest("plex"), []byte(compose))
	appsDir := batchAppsDir(t, map[string]string{"plex": compose})
	var stdout, stderr strings.Builder
	code := run(context.Background(), &stdout, &stderr, batchArgs(appsDir), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "runtime container verification was skipped") {
		t.Errorf("stdout = %q, want the skip disclosed on a converged batch run", stdout.String())
	}
	if !strings.Contains(stdout.String(), "1 converged") {
		t.Errorf("stdout = %q, want a converged count", stdout.String())
	}
}
