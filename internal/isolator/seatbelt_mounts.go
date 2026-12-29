package isolator

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"

	"devsandbox/internal/notice"
	"devsandbox/internal/sandbox"
	"devsandbox/internal/sandbox/mounts"
	"devsandbox/internal/termsafe"
)

// applyMountRules turns sandbox.mounts rules into policy entries. Seatbelt
// restricts a path where it is and cannot show it at another place, so a rule
// takes effect at the host path it matched: readonly makes that path readable
// and not writable, hidden makes it unreadable.
func (p *nativePlan) applyMountRules(cfg *sandbox.Config) error {
	engine := cfg.MountsConfig
	if engine == nil || len(engine.Rules()) == 0 {
		return nil
	}
	matched := make(map[string]mounts.Rule)
	for path, rule := range engine.ExpandedPaths() {
		// A relative pattern is expanded against the project below.
		if filepath.IsAbs(path) {
			matched[path] = rule
		}
	}
	for path, rule := range engine.ExpandedPathsInDir(cfg.ProjectDir) {
		if _, exists := matched[path]; !exists {
			matched[path] = rule
		}
	}
	writable := []string{cfg.ProjectDir, cfg.SandboxHome}
	for _, typed := range slices.Sorted(maps.Keys(matched)) {
		rule := matched[typed]
		// The pattern has the user's letter case. The policy and the symlink
		// check below need the spelling that the volume stores.
		path, err := nativeSpelling(typed)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("seatbelt mount rule %q: %w", rule.Pattern, err)
		}
		resolved, err := nativeRealPath(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("seatbelt mount rule %q: %w", rule.Pattern, err)
		}
		if nativeWithin(resolved, cfg.SandboxRoot) {
			return fmt.Errorf("seatbelt mount rule %q matches %s, which contains the sandbox state directory; name the paths below it that you need",
				rule.Pattern, resolved)
		}
		switch rule.Mode {
		case mounts.ModeHidden:
			// Hiding exposes nothing, so this follows a link wherever it leads.
			p.policy.DenyRead = append(p.policy.DenyRead, path)
			if resolved != path {
				p.policy.DenyRead = append(p.policy.DenyRead, resolved)
			}
		case mounts.ModeReadOnly:
			link, target, root, err := sandbox.SymlinkEscape(path, writable)
			if err != nil {
				return fmt.Errorf("seatbelt mount rule %q: %w", rule.Pattern, err)
			}
			if link != "" {
				// Skipped, not fatal: the workload can plant the link, so an
				// error would let it block its own next launch.
				notice.Alert("seatbelt: mount rule %q (mode readonly) was not applied to %s: the symlink %s leads to %s, "+
					"outside %s, the sandbox-writable directory it is in. To make the target readable, add a rule that names it directly.",
					rule.Pattern, termsafe.Escape(path), termsafe.Escape(link), termsafe.Escape(target), termsafe.Escape(root))
				continue
			}
			p.policy.ReadOnly = append(p.policy.ReadOnly, resolved)
		default:
			return fmt.Errorf("seatbelt mount rule %q: mode %s is not supported", rule.Pattern, rule.Mode)
		}
		engine.EmitMountDecision(resolved, resolved, rule)
	}
	return nil
}
