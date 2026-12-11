package egress

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestProbeCached_HitsOnRepeatAndInvalidatesOnChange(t *testing.T) {
	dir := t.TempDir()
	ipBin := writeFakeBin(t, dir, "ip", "exit 0\n")
	fwBin := writeFakeBin(t, dir, "nft", "exit 0\n")
	cachePath := filepath.Join(dir, "cache", probeCacheFilename)

	tools := Tools{IP: ipBin, Firewall: fwBin, Backend: BackendNft}
	lockdown := ProbeLockdown()

	bootID := "boot-aaa"
	calls := 0
	probeFn := func(Tools, Lockdown) error {
		calls++
		return nil
	}

	// First call misses cache and runs probe.
	if err := probeCachedWith(tools, lockdown, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("first probeCachedWith: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1", calls)
	}

	// Second identical call hits cache.
	if err := probeCachedWith(tools, lockdown, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("second probeCachedWith: %v", err)
	}
	if calls != 1 {
		t.Fatalf("calls = %d, want 1 (cache hit)", calls)
	}

	// Changing boot ID invalidates cache.
	bootID = "boot-bbb"
	if err := probeCachedWith(tools, lockdown, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("post-reboot probeCachedWith: %v", err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2 after boot ID change", calls)
	}

	// Changing binary size/content invalidates cache.
	if err := os.WriteFile(fwBin, []byte("#!/bin/sh\n# upgraded\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := probeCachedWith(tools, lockdown, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("post-upgrade probeCachedWith: %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3 after binary change", calls)
	}

	// Any change to the rendered rule set invalidates cache: a UDP forward adds
	// rules, and so would an upgrade that changes what the lockdown applies.
	udpLockdown := lockdown
	udpLockdown.Forwards = []Forward{{Port: 5353, UDP: true}}
	if err := probeCachedWith(tools, udpLockdown, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("udp probeCachedWith: %v", err)
	}
	if calls != 4 {
		t.Fatalf("calls = %d, want 4 after adding UDP forward", calls)
	}
	portLockdown := lockdown
	portLockdown.ProxyPort = lockdown.ProxyPort + 1
	if err := probeCachedWith(tools, portLockdown, cachePath, func() string { return bootID }, probeFn); err != nil {
		t.Fatalf("port probeCachedWith: %v", err)
	}
	if calls != 5 {
		t.Fatalf("calls = %d, want 5 after a rule-set change", calls)
	}
}

func TestProbeCached_NeverCachesFailures(t *testing.T) {
	dir := t.TempDir()
	ipBin := writeFakeBin(t, dir, "ip", "exit 0\n")
	fwBin := writeFakeBin(t, dir, "nft", "exit 0\n")
	cachePath := filepath.Join(dir, "cache", probeCacheFilename)

	tools := Tools{IP: ipBin, Firewall: fwBin, Backend: BackendNft}
	lockdown := ProbeLockdown()

	boom := errors.New("nf_conntrack missing")
	calls := 0
	failFn := func(Tools, Lockdown) error {
		calls++
		return boom
	}

	if err := probeCachedWith(tools, lockdown, cachePath, func() string { return "boot-1" }, failFn); !errors.Is(err, boom) {
		t.Fatalf("err = %v, want %v", err, boom)
	}
	if err := probeCachedWith(tools, lockdown, cachePath, func() string { return "boot-1" }, failFn); !errors.Is(err, boom) {
		t.Fatalf("second err = %v, want %v", err, boom)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2 (failures must never be cached)", calls)
	}
}
