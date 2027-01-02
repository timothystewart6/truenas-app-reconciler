package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// holdLock takes an advisory LOCK_EX on the named file in dir from this test
// process and returns the release function, simulating another invocation
// already holding the lock on the same runner.
func holdLock(t *testing.T, dir, name string) func() {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open lock file: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("flock %q: %v", name, err)
	}
	return func() {
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatalf("unlock %q: %v", name, err)
		}
	}
}

func pathLockName(t *testing.T, p string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(p))
	return "path-" + hex.EncodeToString(sum[:]) + ".lock"
}

func TestRunLockDirNamesLockFiles(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	lockDir := t.TempDir()
	var stdout, stderr strings.Builder

	code := run(context.Background(), &stdout, &stderr,
		append(baseArgs(composePath), "-lock-dir", lockDir), testEnv(f, "test-api-key"), nil)
	if code != exitOK {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	for _, name := range []string{"app-" + testApp + ".lock", pathLockName(t, testDest)} {
		if _, err := os.Stat(filepath.Join(lockDir, name)); err != nil {
			t.Errorf("lock file %s missing: %v", name, err)
		}
	}
	if len(f.callsFor("app.redeploy")) != 0 || len(f.callsFor("app.create")) != 0 {
		t.Errorf("unexpected mutation calls: %v", f.callLog())
	}
}

func TestRunLockDirBlocksWhileAnotherInvocationHoldsAppLock(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	lockDir := t.TempDir()
	release := holdLock(t, lockDir, "app-"+testApp+".lock")

	done := make(chan int, 1)
	var stdout, stderr strings.Builder
	go func() {
		done <- run(context.Background(), &stdout, &stderr,
			append(baseArgs(composePath), "-lock-dir", lockDir), testEnv(f, "test-api-key"), nil)
	}()

	select {
	case code := <-done:
		t.Fatalf("run finished with code %d while the app lock was held; stderr: %s", code, stderr.String())
	case <-time.After(500 * time.Millisecond):
	}
	if len(f.callLog()) != 0 {
		t.Errorf("API calls happened while the lock was held: %v", f.callLog())
	}

	release()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit code = %d after release, want 0; stderr: %s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish after the lock was released")
	}
}

func TestRunLockDirBlocksWhileAnotherInvocationHoldsSharedPathLock(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	lockDir := t.TempDir()
	// A different app that manages the same destination path must still wait
	// on the shared path lock.
	release := holdLock(t, lockDir, pathLockName(t, testDest))

	done := make(chan int, 1)
	var stdout, stderr strings.Builder
	go func() {
		done <- run(context.Background(), &stdout, &stderr,
			[]string{"-app", "otherapp", "-path", testDest, "-compose", composePath, "-lock-dir", lockDir},
			testEnv(f, "test-api-key"), nil)
	}()

	select {
	case code := <-done:
		t.Fatalf("run finished with code %d while the shared path lock was held; stderr: %s", code, stderr.String())
	case <-time.After(500 * time.Millisecond):
	}
	release()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("exit code = %d after release, want 0; stderr: %s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not finish after the lock was released")
	}
}

func TestRunLockDirCancellationWhileBlocked(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	lockDir := t.TempDir()
	release := holdLock(t, lockDir, "app-"+testApp+".lock")
	defer release()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()
	var stdout, stderr strings.Builder
	code := run(ctx, &stdout, &stderr,
		append(baseArgs(composePath), "-lock-dir", lockDir), testEnv(f, "test-api-key"), nil)
	if code != exitFailed {
		t.Fatalf("exit code = %d, want %d (cancelled); stderr: %s", code, exitFailed, stderr.String())
	}
	if !strings.Contains(stderr.String(), "cancelled") {
		t.Errorf("stderr = %q, want a cancelled report", stderr.String())
	}
	if len(f.callLog()) != 0 {
		t.Errorf("API calls happened on a cancelled lock wait: %v", f.callLog())
	}
}

func TestRunLockDirUnusableExitsUsageBeforeAPICall(t *testing.T) {
	f := newFakeMiddleware(t)
	convergedApp(t, f)
	composePath := writeCompose(t, testCompose)
	// A path that exists but is not a directory cannot host lock files.
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	var stdout, stderr strings.Builder
	code := run(context.Background(), &stdout, &stderr,
		append(baseArgs(composePath), "-lock-dir", filepath.Join(blocker, "locks")), testEnv(f, "test-api-key"), nil)
	if code != exitUsage {
		t.Fatalf("exit code = %d, want %d; stderr: %s", code, exitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String(), "lock") {
		t.Errorf("stderr = %q, want a lock error report", stderr.String())
	}
	if len(f.callLog()) != 0 {
		t.Errorf("API calls happened before the lock error: %v", f.callLog())
	}
}
