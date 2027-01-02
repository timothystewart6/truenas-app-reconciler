package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	testApp     = "mytool"
	testDest    = "/mnt/pool/apps/mytool/docker-compose.yml"
	testEnvDest = "/mnt/pool/apps/mytool/.env"
	testCompose = "services:\n  web:\n    image: nginx:alpine\n"
	// secretCompose references a deployment-time variable, so the rendered
	// bytes may carry resolved secret inputs and the destination takes the
	// protection flow. With DEPLOY_TAG=alpine in the process environment it
	// renders byte-identical to testCompose.
	secretCompose = "services:\n  web:\n    image: nginx:${DEPLOY_TAG}\n"
)

// secretEnviron supplies DEPLOY_TAG=alpine to the interpolation boundary.
func secretEnviron() func() []string {
	return func() []string { return []string{"DEPLOY_TAG=alpine"} }
}

// testEnv builds the environment lookup for a run against the fake API with
// synthetic credentials only.
func testEnv(srv *fakeMiddleware, apiKey string) func(string) string {
	values := map[string]string{
		"TRUENAS_URL":      srv.URL,
		"TRUENAS_USERNAME": "reconciler",
		"TRUENAS_API_KEY":  apiKey,
	}
	return func(key string) string { return values[key] }
}

// writeCompose writes a file to a temp dir with the given content and returns
// its local path.
func writeCompose(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input.yml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write input file: %v", err)
	}
	return path
}

// convergedApp installs the app row and matching destination file for a
// converged target.
func convergedApp(t *testing.T, f *fakeMiddleware) {
	t.Helper()
	f.setApp(testApp, "RUNNING", map[string]any{
		"include":  []any{testDest},
		"services": map[string]any{},
	})
	f.setFile(testDest, []byte(testCompose))
}

func baseArgs(composePath string) []string {
	return []string{"-app", testApp, "-path", testDest, "-compose", composePath}
}

func TestRunConvergedNoOp(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "converged") || !strings.Contains(stdout.String(), "no changes") {
		t.Errorf("stdout = %q, want a converged no-change outcome", stdout.String())
	}
	if len(f.callsFor("app.redeploy")) != 0 || len(f.callsFor("app.create")) != 0 {
		t.Errorf("unexpected mutation calls for a converged no-op: %v", f.callLog())
	}
	if content, _ := f.getFile(testDest); string(content) != testCompose {
		t.Error("destination file was modified on a no-op run")
	}
}

func TestRunAppliedFileDrift(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testDest, []byte("services:\n  web:\n    image: nginx:OLD\n"))
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "write-file "+testDest) {
		t.Errorf("stdout = %q, want the write-file action", stdout.String())
	}
	if !strings.Contains(stdout.String(), "redeploy") {
		t.Errorf("stdout = %q, want the redeploy action", stdout.String())
	}
	if len(f.callsFor("app.redeploy")) != 1 {
		t.Errorf("redeploy calls = %d, want 1", len(f.callsFor("app.redeploy")))
	}
	if content, _ := f.getFile(testDest); string(content) != testCompose {
		t.Error("destination file was not restored to the desired bytes")
	}
}

func TestRunCreatesMissingApp(t *testing.T) {
	f := newFakeMiddleware(t)
	f.setFile(testDest, []byte(testCompose))
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "create-app "+testApp) {
		t.Errorf("stdout = %q, want the create-app action", stdout.String())
	}
	if len(f.callsFor("app.create")) != 1 {
		t.Errorf("create calls = %d, want 1", len(f.callsFor("app.create")))
	}
}

func TestRunManagedFileRestore(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testEnvDest, []byte("FOO=tampered\n"))
	composePath := writeCompose(t, testCompose)
	envSource := writeCompose(t, "FOO=bar\n")
	var stdout, stderr strings.Builder
	args := append(baseArgs(composePath), "-managed-file", testEnvDest+"="+envSource)

	code := run(context.Background(), &stdout, &stderr, args, testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "write-file "+testEnvDest) {
		t.Errorf("stdout = %q, want the managed file write", stdout.String())
	}
	if content, _ := f.getFile(testEnvDest); string(content) != "FOO=bar\n" {
		t.Errorf("managed file content = %q, want the declared content", content)
	}
}

func TestRunExternalRevisionMarkerLifecycle(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	markerPath := filepath.Join(t.TempDir(), "external-revision")
	env := testEnv(f, "test-api-key")

	// A published marker is a complete acknowledgment: the delivered revision
	// triggers exactly one redeploy and is recorded as applied.
	if err := os.WriteFile(markerPath, []byte(" rotation-2 \n"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	var stdout, stderr strings.Builder
	args := append(baseArgs(composePath), "-external-revision-marker", markerPath)
	code := run(context.Background(), &stdout, &stderr, args, env, nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if len(f.callsFor("app.redeploy")) != 1 {
		t.Errorf("redeploy calls = %d, want 1 for the delivered revision", len(f.callsFor("app.redeploy")))
	}
	stateContent, ok := f.getFile(testDest + ".reconciler-state")
	if !ok {
		t.Fatal("apply-state record was not written")
	}
	var state struct {
		Revision string `json:"revision"`
		External string `json:"external"`
		Pending  bool   `json:"pending"`
	}
	if err := json.Unmarshal(stateContent, &state); err != nil {
		t.Fatalf("decode state record: %v", err)
	}
	if state.External != "rotation-2" || state.Pending {
		t.Errorf("state = %+v, want the trimmed external revision applied", state)
	}

	// The unchanged repeat run is a no-op: the marker revision is already
	// recorded as applied.
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), &stdout, &stderr, args, env, nil)
	if code != exitOK || !strings.Contains(stdout.String(), "no changes") {
		t.Fatalf("repeat run: code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	if len(f.callsFor("app.redeploy")) != 1 {
		t.Errorf("redeploy calls = %d after the repeat run, want no second redeploy", len(f.callsFor("app.redeploy")))
	}

	// An empty marker is an incomplete signal and must not trigger an apply.
	if err := os.WriteFile(markerPath, []byte("  \n"), 0o600); err != nil {
		t.Fatalf("rewrite marker: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), &stdout, &stderr, args, env, nil)
	if code != exitOK || !strings.Contains(stdout.String(), "no changes") {
		t.Fatalf("empty marker run: code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}

	// An absent marker is no signal at all.
	if err := os.Remove(markerPath); err != nil {
		t.Fatalf("remove marker: %v", err)
	}
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), &stdout, &stderr, args, env, nil)
	if code != exitOK || !strings.Contains(stdout.String(), "no changes") {
		t.Fatalf("absent marker run: code = %d, stdout = %q, stderr = %q", code, stdout.String(), stderr.String())
	}
	if len(f.callsFor("app.redeploy")) != 1 {
		t.Errorf("redeploy calls = %d, want no redeploy without a signal", len(f.callsFor("app.redeploy")))
	}
}

func TestRunFailureExitsNonzeroWithSanitizedStderr(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	// An upstream error that echoes the credential must never reach the
	// operator output.
	f.setRPCErr("upstream failure leaked test-api-key-123 into the error")
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key-123"), nil)
	if code != exitFailed {
		t.Fatalf("exit code = %d, want 1; stdout: %s", code, stdout.String())
	}
	if stdout.String() != "" {
		t.Errorf("stdout = %q, want no outcome on failure", stdout.String())
	}
	out := stderr.String()
	if !strings.Contains(out, "reconcile: failed:") {
		t.Errorf("stderr = %q, want a failure report", out)
	}
	if strings.Contains(out, "test-api-key-123") {
		t.Errorf("stderr = %q, the API key was echoed", out)
	}
	if !strings.Contains(out, "[redacted]") {
		t.Errorf("stderr = %q, want the echoed credential redacted", out)
	}
}

func TestRunRedeployJobFailureExitsNonzero(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testDest, []byte("services:\n  web:\n    image: nginx:OLD\n"))
	f.setRedeployErr("container failed to start")
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Fatalf("exit code = %d, want 1; stdout: %s", code, stdout.String())
	}
	out := stderr.String()
	if !strings.Contains(out, "reconcile: failed:") || !strings.Contains(out, "container failed to start") {
		t.Errorf("stderr = %q, want an actionable failure report", out)
	}
}

func TestRunCancellationExitsNonzero(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var stdout, stderr strings.Builder

	code := run(ctx, &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Fatalf("exit code = %d, want 1; stdout: %s", code, stdout.String())
	}
	if stdout.String() != "" {
		t.Errorf("stdout = %q, want no outcome on cancellation", stdout.String())
	}
	if !strings.Contains(stderr.String(), "cancelled") {
		t.Errorf("stderr = %q, want a distinct cancellation report", stderr.String())
	}
}

func TestRunUsageErrors(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	env := testEnv(f, "test-api-key")
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	// Missing required flags.
	code := run(context.Background(), &stdout, &stderr, []string{"-app", testApp}, env, nil)
	if code != exitUsage {
		t.Errorf("missing required flags: exit code = %d, want 2", code)
	}

	// Missing connection environment.
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), &stdout, &stderr, baseArgs(composePath), func(string) string { return "" }, nil)
	if code != exitUsage {
		t.Errorf("missing env: exit code = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "TRUENAS_URL") {
		t.Errorf("stderr = %q, want the missing-environment report", stderr.String())
	}

	// Unreadable desired Compose file.
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), &stdout, &stderr, []string{"-app", testApp, "-path", testDest, "-compose", "/nonexistent/compose.yml"}, env, nil)
	if code != exitUsage {
		t.Errorf("unreadable compose: exit code = %d, want 2", code)
	}

	// Malformed managed-file declaration.
	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), &stdout, &stderr, append(baseArgs(composePath), "-managed-file", "no-equals-sign"), env, nil)
	if code != exitUsage {
		t.Errorf("malformed managed-file: exit code = %d, want 2", code)
	}
	if log := f.callLog(); len(log) != 0 {
		t.Errorf("usage errors must not contact the API, calls = %v", log)
	}
}

func TestBinaryEndToEndExitCodes(t *testing.T) {
	if testing.Short() {
		t.Skip("binary build skipped in short mode")
	}
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not on PATH")
	}
	bin := filepath.Join(t.TempDir(), "truenas-app-reconciler")
	build := exec.Command(goTool, "build", "-o", bin, ".")
	build.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v: %s", err, out)
	}

	f := newFakeMiddleware(t)
	convergedApp(t, f)
	// Seed drift so the first real process performs an apply.
	f.setFile(testDest, []byte("services:\n  web:\n    image: nginx:OLD\n"))
	composePath := writeCompose(t, testCompose)
	env := append(os.Environ(),
		"TRUENAS_URL="+f.URL,
		"TRUENAS_USERNAME=reconciler",
		"TRUENAS_API_KEY=test-api-key",
	)

	runBinary := func() (int, string, string) {
		t.Helper()
		cmd := exec.Command(bin, "-app", testApp, "-path", testDest, "-compose", composePath)
		cmd.Env = env
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		exitErr, ok := err.(*exec.ExitError)
		if err != nil && !ok {
			t.Fatalf("run binary: %v", err)
		}
		code := 0
		if ok {
			if runtime.GOOS != "windows" {
				code = exitErr.ExitCode()
			} else {
				code = 1
			}
		}
		return code, stdout.String(), stderr.String()
	}

	// Applied run: real process, drift restored, exit 0.
	code, out, errOut := runBinary()
	if code != 0 || !strings.Contains(out, "write-file "+testDest) || errOut != "" {
		t.Fatalf("applied run: code = %d, stdout = %q, stderr = %q", code, out, errOut)
	}

	// Failure run: real process, nonzero exit, sanitized stderr.
	f.setFile(testDest, []byte("services:\n  web:\n    image: nginx:OTHER\n"))
	f.setRedeployErr("container failed to start")
	code, out, errOut = runBinary()
	if code == 0 || out != "" || !strings.Contains(errOut, "reconcile: failed:") {
		t.Fatalf("failure run: code = %d, stdout = %q, stderr = %q", code, out, errOut)
	}

	// Recovery run: clear the injected failure, the pending apply completes.
	f.setRedeployErr("")
	f.setFile(testDest, []byte(testCompose))
	code, out, errOut = runBinary()
	if code != 0 || !strings.Contains(out, "converged") || errOut != "" {
		t.Fatalf("recovery run: code = %d, stdout = %q, stderr = %q", code, out, errOut)
	}

	// Unchanged repeat: real process, converged no-op, exit 0.
	code, out, errOut = runBinary()
	if code != 0 || !strings.Contains(out, "no changes") || errOut != "" {
		t.Fatalf("repeat run: code = %d, stdout = %q, stderr = %q", code, out, errOut)
	}
}

func TestRunInvalidTargetExitsUsageWithoutAPICall(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	env := testEnv(f, "test-api-key")
	var stdout, stderr strings.Builder

	cases := [][]string{
		// Invalid app name against the middleware rules.
		{"-app", "BAD_NAME", "-path", testDest, "-compose", composePath},
		// Non-canonical destination path.
		{"-app", testApp, "-path", "/mnt/pool/apps/mytool/../mytool/docker-compose.yml", "-compose", composePath},
		// Managed file duplicating the destination.
		{"-app", testApp, "-path", testDest, "-compose", composePath, "-managed-file", testDest + "=" + composePath},
	}
	for _, args := range cases {
		stdout.Reset()
		stderr.Reset()
		code := run(context.Background(), &stdout, &stderr, args, env, nil)
		if code != exitUsage {
			t.Errorf("args %v: exit code = %d, want 2; stderr: %s", args, code, stderr.String())
			continue
		}
		if !strings.Contains(stderr.String(), "invalid target") {
			t.Errorf("args %v: stderr = %q, want the invalid-target report", args, stderr.String())
		}
	}
	// Validation happens through the library before any client construction,
	// so no TrueNAS call may have been made.
	if log := f.callLog(); len(log) != 0 {
		t.Errorf("invalid target reached the API: %v", log)
	}
}

func TestRunDownloadTokenStaysOutOfStderr(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	// A malformed download URL carrying a synthetic single-use token must
	// never reach operator output, even on failure.
	jobID := f.addJob("SUCCESS", "")
	f.setDownloadResult(json.RawMessage(`[` +
		fmt.Sprintf(`%d`, jobID) +
		`, "http://[::1]:namedport/_download/abc?auth_token=SYNTHETIC-CLI-TOKEN"]`))
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Fatalf("exit code = %d, want 1; stdout: %s", code, stdout.String())
	}
	if stdout.String() != "" {
		t.Errorf("stdout = %q, want no outcome on failure", stdout.String())
	}
	out := stderr.String()
	if !strings.Contains(out, "unusable download URL") {
		t.Errorf("stderr = %q, want the unusable-URL report", out)
	}
	if strings.Contains(out, "SYNTHETIC-CLI-TOKEN") {
		t.Errorf("stderr = %q, the download token was echoed", out)
	}
}

const replicaCompose = "services:\n  web:\n    image: nginx:alpine\n    deploy:\n      replicas: 2\n"

func runningContainer(id string) map[string]any {
	return map[string]any{
		"id":           id,
		"service_name": "web",
		"image":        "nginx:alpine",
		"state":        "running",
	}
}

func TestRunRuntimeConvergedContainersNoOp(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testDest, []byte(replicaCompose))
	f.setContainers(testApp, []any{runningContainer("cid-0"), runningContainer("cid-1")})
	composePath := writeCompose(t, replicaCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "no changes") {
		t.Errorf("stdout = %q, want a converged no-change outcome", stdout.String())
	}
	if len(f.callsFor("app.redeploy")) != 0 {
		t.Errorf("unexpected redeploy for converged containers: %v", f.callLog())
	}
}

func TestRunRuntimeDriftRepair(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testDest, []byte(replicaCompose))
	// One of the two declared replicas is missing: partial multi-container
	// drift on an otherwise converged target.
	f.setContainers(testApp, []any{runningContainer("cid-0")})
	f.redeployContainers = []any{runningContainer("cid-0"), runningContainer("cid-1")}
	composePath := writeCompose(t, replicaCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "repair-runtime") {
		t.Errorf("stdout = %q, want the repair-runtime action", stdout.String())
	}
	if !strings.Contains(stdout.String(), "converged") {
		t.Errorf("stdout = %q, want a converged outcome", stdout.String())
	}
	if len(f.callsFor("app.redeploy")) != 1 {
		t.Errorf("redeploy calls = %d, want 1", len(f.callsFor("app.redeploy")))
	}
}

func TestRunNoOpShowsFinalState(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setContainers(testApp, []any{runningContainer("cid-0")})
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "state RUNNING") {
		t.Errorf("stdout = %q, want the observed final state on the no-op path", stdout.String())
	}
}

func TestRunNoOpDisclosesSkippedRuntimeCheck(t *testing.T) {
	// A healthy app whose detailed runtime coverage was skipped (the app
	// reports no containers, so the check refuses to judge) discloses the skip
	// instead of implying a detailed verification.
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "runtime container verification was skipped") {
		t.Errorf("stdout = %q, want the skip disclosed", stdout.String())
	}
	if !strings.Contains(stdout.String(), "converged") {
		t.Errorf("stdout = %q, want a converged outcome", stdout.String())
	}
}

func TestRunCrashedUnjudgedFailsClosed(t *testing.T) {
	// A CRASHED app the runtime comparison cannot judge fails the run with an
	// actionable diagnostic and no mutation, rather than reporting convergence.
	f := newFakeMiddleware(t)
	f.setApp(testApp, "CRASHED", map[string]any{
		"include":  []any{testDest},
		"services": map[string]any{},
	})
	f.setFile(testDest, []byte(testCompose))
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Fatalf("exit code = %d, want %d; stdout: %s", code, exitFailed, stdout.String())
	}
	if !strings.Contains(stderr.String(), "CRASHED") || !strings.Contains(stderr.String(), "refusing to claim convergence") {
		t.Errorf("stderr = %q, want the fail-closed diagnostic", stderr.String())
	}
	if len(f.callsFor("app.redeploy")) != 0 || len(f.callsFor("app.create")) != 0 {
		t.Errorf("unexpected mutation calls: %v", f.callLog())
	}
}

// TestRunWriteProtectionTightensWorldReadableDestination proves the
// protection flow end to end on a synthetic non-secret deploy: a drifted
// world-readable destination is tightened with the dedicated filesystem
// .setperm chmod (mode "0600", content untouched) before the content put,
// and the run finishes with the destination at 0600.
func TestRunWriteProtectionTightensWorldReadableDestination(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testDest, []byte("services:\n  web:\n    image: nginx:old\n"))
	f.setFileMode(testDest, 0o644)
	composePath := writeCompose(t, secretCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), secretEnviron())
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "converged") {
		t.Errorf("stdout = %q, want a converged outcome", stdout.String())
	}
	contentIdx := -1
	for i, p := range f.putRecords() {
		if p.path == testDest && !p.append && p.bodyLen > 0 {
			contentIdx = i
			break
		}
	}
	if contentIdx < 0 {
		t.Fatalf("no content put for the destination: %+v", f.putRecords())
	}
	// The dedicated pre-write chmod must run before the content put, and no
	// content-path put may carry the tightening (empty-body append stays out
	// of the content flow).
	var permIdx = -1
	for i, pc := range f.permChangesSeen() {
		if pc.path == testDest {
			if pc.mode != "0600" {
				t.Errorf("setperm mode = %q, want \"0600\"", pc.mode)
			}
			if permIdx < 0 {
				permIdx = i
			}
		}
	}
	if permIdx < 0 {
		t.Fatalf("no filesystem.setperm tightening recorded: %+v", f.permChangesSeen())
	}
	for _, p := range f.putRecords() {
		if p.path == testDest && p.append {
			t.Error("content flow must tighten via setperm, not an append put")
		}
	}
	if mode := f.putRecords()[contentIdx].mode; mode != 0o600 {
		t.Errorf("content put mode = %o, want 0600", mode)
	}
	if got := f.fileMode(testDest); got != 0o600 {
		t.Errorf("final destination mode = %o, want 0600", got)
	}
}

// TestRunWriteProtectionPreCreatesMissingDestination proves the
// missing-destination branch end to end: the parent directory is requested
// at mode 0700, an empty 0600 file is pre-created before the content put,
// and the run finishes with the destination at 0600 with the desired bytes.
func TestRunWriteProtectionPreCreatesMissingDestination(t *testing.T) {
	f := newFakeMiddleware(t)
	// A registered app whose destination file is absent: the drift pass must
	// restore it through the protected pre-creation flow.
	f.setApp(testApp, "RUNNING", map[string]any{
		"include":  []any{testDest},
		"services": map[string]any{},
	})
	composePath := writeCompose(t, secretCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), secretEnviron())
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "converged") {
		t.Errorf("stdout = %q, want a converged outcome", stdout.String())
	}
	dir := testDest[:strings.LastIndex(testDest, "/")]
	var mkdirIdx = -1
	for i, r := range f.mkdirRequestsSeen() {
		if r.path == dir {
			if r.mode != "0700" {
				t.Errorf("mkdir mode = %q, want \"0700\"", r.mode)
			}
			if mkdirIdx < 0 {
				mkdirIdx = i
			}
		}
	}
	if mkdirIdx < 0 {
		t.Fatalf("destination directory was not pre-created: %+v", f.mkdirRequestsSeen())
	}
	puts := f.putRecords()
	var protectIdx, contentIdx = -1, -1
	for i, p := range puts {
		if p.path != testDest {
			continue
		}
		if !p.append && p.bodyLen == 0 && protectIdx < 0 {
			protectIdx = i
		}
		if !p.append && p.bodyLen > 0 && contentIdx < 0 {
			contentIdx = i
		}
	}
	if protectIdx < 0 {
		t.Fatalf("destination was not pre-created with an empty protected file: %+v", puts)
	}
	if contentIdx < 0 {
		t.Fatalf("no content put for the destination: %+v", puts)
	}
	if got := f.fileMode(testDest); got != 0o600 {
		t.Errorf("final destination mode = %o, want 0600", got)
	}
	content, ok := f.getFile(testDest)
	if !ok {
		t.Fatal("destination file is missing after the run")
	}
	if string(content) != testCompose {
		t.Errorf("destination content = %q, want the desired bytes", content)
	}
}

// TestRunOrdinaryTargetSkipsProtection proves the scoping end to end: a
// desired Compose document with no variable references renders to its
// authored bytes, so the destination takes the ordinary write (no mode
// requested, no protection calls) even though the seeded file is
// world-readable.
func TestRunOrdinaryTargetSkipsProtection(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	f.setFile(testDest, []byte("services:\n  web:\n    image: nginx:old\n"))
	f.setFileMode(testDest, 0o644)
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "converged") {
		t.Errorf("stdout = %q, want a converged outcome", stdout.String())
	}
	contentIdx := -1
	for i, p := range f.putRecords() {
		if p.path == testDest && p.bodyLen > 0 {
			contentIdx = i
			break
		}
	}
	if contentIdx < 0 {
		t.Fatalf("no content put for the destination: %+v", f.putRecords())
	}
	if mode := f.putRecords()[contentIdx].mode; mode != 0 {
		t.Errorf("ordinary content put mode = %o, want 0 (no mode requested)", mode)
	}
	if len(f.permChangesSeen()) != 0 {
		t.Errorf("unexpected setperm calls: %+v", f.permChangesSeen())
	}
	if len(f.mkdirRequestsSeen()) != 0 {
		t.Errorf("unexpected mkdir calls: %+v", f.mkdirRequestsSeen())
	}
	if got := f.fileMode(testDest); got != 0o644 {
		t.Errorf("final destination mode = %o, want the preserved 0644", got)
	}
}

// TestRunConvergedExposedDestinationIsTightened proves the content-equal
// protection pass end to end: a converged secret-capable destination that
// was exposed out-of-band is tightened on the next run with the dedicated
// setperm chmod (no content put, no redeploy), and the follow-up run is a
// true no-op.
func TestRunConvergedExposedDestinationIsTightened(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, secretCompose)
	var stdout, stderr strings.Builder

	// First run: adopt the converged target and record the applied revision.
	code := run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), secretEnviron())
	if code != exitOK {
		t.Fatalf("first run exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if got := f.fileMode(testDest); got != 0o600 {
		t.Fatalf("first run final mode = %o, want 0600", got)
	}

	// Out-of-band exposure on a converged destination.
	f.setFileMode(testDest, 0o644)
	putsBefore := len(f.putRecords())
	redelloysBefore := len(f.callsFor("app.redeploy"))

	stdout.Reset()
	stderr.Reset()
	code = run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), secretEnviron())
	if code != exitOK {
		t.Fatalf("second run exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "applied: protect") {
		t.Errorf("stdout = %q, want the protect action disclosed", stdout.String())
	}
	perms := f.permChangesSeen()
	if len(perms) != 1 || perms[0].path != testDest || perms[0].mode != "0600" {
		t.Errorf("setperm calls = %+v, want exactly one 0600 tightening of the destination", perms)
	}
	for _, p := range f.putRecords()[putsBefore:] {
		if p.path == testDest {
			t.Errorf("the protection pass wrote content: %+v", p)
		}
	}
	if len(f.callsFor("app.redeploy")) != redelloysBefore {
		t.Error("the protection pass triggered a redeploy")
	}
	if got := f.fileMode(testDest); got != 0o600 {
		t.Errorf("final destination mode = %o, want 0600", got)
	}

	// The stable follow-up is a true zero-write no-op.
	stdout.Reset()
	stderr.Reset()
	permsBefore := len(f.permChangesSeen())
	code = run(context.Background(), &stdout, &stderr, baseArgs(composePath), testEnv(f, "test-api-key"), secretEnviron())
	if code != exitOK {
		t.Fatalf("third run exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if len(f.permChangesSeen()) != permsBefore {
		t.Error("the stable follow-up re-tightened an already-protected destination")
	}
	if strings.Contains(stdout.String(), "applied:") {
		t.Errorf("stdout = %q, want a no-change outcome", stdout.String())
	}
}
