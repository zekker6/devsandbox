//go:build linux

package cgroups

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRunScopeProbeCached_HitsAndInvalidates(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "systemd-run")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	prevResolve := resolveSystemdRun
	resolveSystemdRun = func() (string, error) { return fakeBin, nil }
	t.Cleanup(func() { resolveSystemdRun = prevResolve })

	runtimeDir := filepath.Join(dir, "runtime")
	sockDir := filepath.Join(runtimeDir, "systemd")
	if err := os.MkdirAll(sockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockFile := filepath.Join(sockDir, "private")
	if err := os.WriteFile(sockFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)

	withProcCgroup(t, "0::"+conventionalCgroup()+"/app.slice\n")

	cachePath := filepath.Join(dir, "cache", scopeProbeCacheFilename)
	bootID := "boot-1"
	calls := 0
	probeFn := func([]string) error {
		calls++
		return nil
	}

	props := []string{"MemoryMax=4294967296"}
	if err := runScopeProbeCachedWith(props, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("first probe: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}

	// Identical call hits cache.
	if err := runScopeProbeCachedWith(props, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("second probe: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (cache hit)", calls)
	}

	// Different properties miss cache.
	if err := runScopeProbeCachedWith([]string{"MemoryMax=8589934592"}, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("different props probe: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 after props change", calls)
	}

	// Moving outside user manager cgroup (e.g. SSH session) misses cache.
	withProcCgroup(t, "0::/user.slice/user-1000.slice/session-5.scope\n")
	if err := runScopeProbeCachedWith([]string{"MemoryMax=8589934592"}, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("outside user manager probe: %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3 after cgroup placement change", calls)
	}

	// Failures are never cached.
	boom := errors.New("permission denied")
	failCalls := 0
	failFn := func([]string) error {
		failCalls++
		return boom
	}
	if err := runScopeProbeCachedWith([]string{"TasksMax=64"}, cachePath, func() string { return bootID }, failFn); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if err := runScopeProbeCachedWith([]string{"TasksMax=64"}, cachePath, func() string { return bootID }, failFn); !errors.Is(err, boom) {
		t.Fatalf("second err = %v, want %v", err, boom)
	}
	if failCalls != 2 {
		t.Errorf("failCalls = %d, want 2 (failures must never be cached)", failCalls)
	}
}
