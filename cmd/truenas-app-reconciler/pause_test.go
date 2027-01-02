package main

import (
	"context"
	"strings"
	"testing"
)

func TestRunMaintenancePauseMakesNoChanges(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	// Drift the destination so a paused pass could plausibly repair it.
	f.setFile(testDest, []byte("services:\n  web:\n    image: nginx:OLD\n"))
	composePath := writeCompose(t, testCompose)
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr,
		append(baseArgs(composePath), "-maintenance-pause"), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "paused") {
		t.Errorf("stdout = %q, want a pause report", stdout.String())
	}
	if strings.Contains(stdout.String(), "converged") {
		t.Errorf("stdout = %q, want the pause line distinct from a convergence report", stdout.String())
	}
	if len(f.callLog()) != 0 {
		t.Errorf("paused run made API calls, including reads: %v", f.callLog())
	}
	if content, _ := f.getFile(testDest); string(content) == testCompose {
		t.Error("paused run wrote the destination file")
	}
}

func TestRunMaintenancePauseInvalidInvocationStillExitsUsage(t *testing.T) {
	f := newFakeMiddleware(t)
	var stdout, stderr strings.Builder
	// -app is missing, so invocation validation must fail before the pause
	// short-circuit or any TrueNAS call.
	code := run(context.Background(), &stdout, &stderr,
		[]string{"-path", testDest, "-compose", "/dev/null", "-maintenance-pause"}, testEnv(f, "test-api-key"), nil)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitUsage, stderr.String())
	}
	if len(f.callLog()) != 0 {
		t.Errorf("API calls happened before the usage error: %v", f.callLog())
	}
}

func TestRunMaintenancePauseWithoutEnvExitsUsage(t *testing.T) {
	var stdout, stderr strings.Builder
	code := run(context.Background(), &stdout, &stderr,
		[]string{"-app", testApp, "-path", testDest, "-compose", "/dev/null", "-maintenance-pause"},
		func(string) string { return "" }, nil)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitUsage, stderr.String())
	}
}
