package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/timothystewart6/truenas-app-reconciler/internal/reconcile"
)

// lockRetryInterval is how often a blocked lock acquisition re-checks both the
// lock and the run context. flock(2) itself cannot be interrupted by a
// signal or a context, so the wait is a non-blocking poll.
const lockRetryInterval = 100 * time.Millisecond

// acquireLocks takes the runner-local cross-process exclusion locks for a
// validated target in the documented order: the app lock first, then one lock
// per destination path (the Compose destination and every managed file path)
// in sorted order, matching the in-process lock order in the library. Each
// lock is an advisory flock(2) LOCK_EX held on one file in dir for the whole
// run, and the kernel releases it when the process exits or dies, so a crashed
// invocation cannot leave a stale lock.
//
// The app lock file is named after the app name, which the library validates
// to filesystem-safe characters. Path lock files are named after the sha256
// hex digest of the path, because paths contain separators and arbitrary
// characters that are not safe as file names. Two invocations reconcile the
// same app or share any managed path only when they take the same lock files,
// so conflicting invocations serialize and unrelated ones run in parallel.
//
// flock(2) is host-local: dir must be a filesystem every invocation of one
// runner shares (for example a directory bind-mounted writeable into each
// invocation on that runner). It cannot exclude across multiple runners.
func acquireLocks(ctx context.Context, dir string, target reconcile.Target) (func(), error) {
	release := func() {}
	if dir == "" {
		return release, nil
	}
	paths := make([]string, 0, len(target.Files)+1)
	paths = append(paths, target.Path)
	for _, mf := range target.Files {
		paths = append(paths, mf.Path)
	}
	sort.Strings(paths)

	names := make([]string, 0, len(paths)+1)
	names = append(names, "app-"+target.AppName+".lock")
	for _, p := range paths {
		sum := sha256.Sum256([]byte(p))
		names = append(names, "path-"+hex.EncodeToString(sum[:])+".lock")
	}

	var held []*os.File
	releaseAll := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Close()
		}
		held = nil
	}
	for _, name := range names {
		f, err := lockFile(ctx, dir, name)
		if err != nil {
			releaseAll()
			return func() {}, err
		}
		held = append(held, f)
	}
	return releaseAll, nil
}

// lockFile opens (creating if needed) one lock file in dir and takes an
// advisory LOCK_EX on it, polling until acquired or ctx is done.
func lockFile(ctx context.Context, dir, name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("reconcile: open lock file: %w", err)
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("reconcile: lock %q: %w", name, err)
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(lockRetryInterval):
		}
	}
}

// lockFileNames reports the lock file names a target would take, for tests
// and documentation. It mirrors acquireLocks.
func lockFileNames(target reconcile.Target) []string {
	paths := make([]string, 0, len(target.Files)+1)
	paths = append(paths, target.Path)
	for _, mf := range target.Files {
		paths = append(paths, mf.Path)
	}
	sort.Strings(paths)
	names := []string{"app-" + target.AppName + ".lock"}
	for _, p := range paths {
		sum := sha256.Sum256([]byte(p))
		names = append(names, "path-"+hex.EncodeToString(sum[:])+".lock")
	}
	return names
}

// acquireBatchLocks takes the runner-local cross-process exclusion locks for
// every discovered target of one batch invocation: one lock file per app name
// and per destination path across all targets, in one globally sorted,
// de-duplicated order that every invocation on the runner derives from the
// same sorted discovery, so two batch invocations can never deadlock on
// overlapping lock sets. Each lock is an advisory flock(2) LOCK_EX held on
// one file in dir for the whole run, and the kernel releases it when the
// process exits or dies.
func acquireBatchLocks(ctx context.Context, dir string, targets []reconcile.Target) (func(), error) {
	release := func() {}
	if dir == "" {
		return release, nil
	}
	seen := map[string]bool{}
	var names []string
	for _, target := range targets {
		for _, name := range lockFileNames(target) {
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	var held []*os.File
	releaseAll := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Close()
		}
		held = nil
	}
	for _, name := range names {
		f, err := lockFile(ctx, dir, name)
		if err != nil {
			releaseAll()
			return func() {}, err
		}
		held = append(held, f)
	}
	return releaseAll, nil
}
