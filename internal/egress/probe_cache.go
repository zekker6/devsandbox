package egress

import (
	"crypto/sha256"
	"encoding/hex"
	"os"

	"devsandbox/internal/probecache"
)

const probeCacheFilename = "egress-probe.json"

type probeCacheKey struct {
	BootID  string  `json:"boot_id"`
	UID     int     `json:"uid"`
	GID     int     `json:"gid"`
	Backend Backend `json:"backend"`
	IPPath  string  `json:"ip_path"`
	IPSize  int64   `json:"ip_size"`
	IPMtime int64   `json:"ip_mtime"`
	FWPath  string  `json:"fw_path"`
	FWSize  int64   `json:"fw_size"`
	FWMtime int64   `json:"fw_mtime"`
	// RulesHash is the SHA-256 of the probe script, so an upgrade that changes
	// the rule set misses the cache and probes live instead of failing later
	// inside the pasta prologue.
	RulesHash string `json:"rules_hash"`
}

// ProbeCached behaves like Probe, but caches a successful probe result per
// kernel boot, resolved binary metadata and rendered rule set (see
// internal/probecache), so repeat proxy launches avoid spawning a throwaway
// user+net namespace on every invocation.
//
// Failures are never cached. The pasta wrapper script itself remains
// fail-closed (exit 78 + ReadyFile), and callers invoke InvalidateProbeCache if
// a launch-time lockdown ever aborts. `devsandbox doctor` calls Probe directly
// so diagnostics always execute a live check.
func ProbeCached(t Tools, l Lockdown) error {
	return probeCachedWith(t, l, probecache.Path(probeCacheFilename), probecache.BootID, Probe)
}

// InvalidateProbeCache removes the cached egress probe result so the next
// launch runs a fresh live probe.
func InvalidateProbeCache() {
	probecache.Remove(probecache.Path(probeCacheFilename))
}

func probeCachedWith(
	t Tools,
	l Lockdown,
	cachePath string,
	bootIDFn func() string,
	probeFn func(Tools, Lockdown) error,
) error {
	want, ok := buildProbeCacheKey(t, l, bootIDFn)
	ok = ok && cachePath != ""
	if ok && probecache.Hit(cachePath, want) {
		return nil
	}

	if err := probeFn(t, l); err != nil {
		return err
	}

	if ok {
		probecache.Store(cachePath, want)
	}
	return nil
}

func buildProbeCacheKey(t Tools, l Lockdown, bootIDFn func() string) (probeCacheKey, bool) {
	bootID := bootIDFn()
	if bootID == "" {
		return probeCacheKey{}, false
	}
	ipInfo, err := os.Stat(t.IP)
	if err != nil {
		return probeCacheKey{}, false
	}
	fwInfo, err := os.Stat(t.Firewall)
	if err != nil {
		return probeCacheKey{}, false
	}
	script, err := probeScript(t, l)
	if err != nil {
		return probeCacheKey{}, false
	}
	sum := sha256.Sum256([]byte(script))
	return probeCacheKey{
		BootID:    bootID,
		UID:       os.Getuid(),
		GID:       os.Getgid(),
		Backend:   t.Backend,
		IPPath:    t.IP,
		IPSize:    ipInfo.Size(),
		IPMtime:   ipInfo.ModTime().UnixNano(),
		FWPath:    t.Firewall,
		FWSize:    fwInfo.Size(),
		FWMtime:   fwInfo.ModTime().UnixNano(),
		RulesHash: hex.EncodeToString(sum[:]),
	}, true
}
