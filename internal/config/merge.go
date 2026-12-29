// internal/config/merge.go
package config

import (
	"cmp"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"devsandbox/internal/notice"
	"devsandbox/internal/source"
)

// mergeConfigs merges overlay config into base config.
// Scalars: overlay wins if non-zero
// Maps: deep merge
// Arrays: concatenate (overlay first for higher priority)
func mergeConfigs(base, overlay *Config) *Config {
	if overlay == nil {
		return base
	}
	if base == nil {
		return overlay
	}

	result := *base // shallow copy

	// Proxy settings (pointer: overlay wins if set)
	if overlay.Proxy.Enabled != nil {
		result.Proxy.Enabled = overlay.Proxy.Enabled
	}
	if overlay.Proxy.MITM != nil {
		result.Proxy.MITM = overlay.Proxy.MITM
	}
	if overlay.Proxy.Port != 0 {
		result.Proxy.Port = overlay.Proxy.Port
	}
	if overlay.Proxy.MaxLogBodyBytes != nil {
		result.Proxy.MaxLogBodyBytes = overlay.Proxy.MaxLogBodyBytes
	}
	if overlay.Proxy.CAKeyType != "" {
		result.Proxy.CAKeyType = overlay.Proxy.CAKeyType
	}

	// Proxy extra env vars: prepend overlay (higher priority)
	if len(overlay.Proxy.ExtraEnv) > 0 {
		result.Proxy.ExtraEnv = append(
			overlay.Proxy.ExtraEnv,
			result.Proxy.ExtraEnv...,
		)
	}
	if len(overlay.Proxy.ExtraCAEnv) > 0 {
		result.Proxy.ExtraCAEnv = append(
			overlay.Proxy.ExtraCAEnv,
			result.Proxy.ExtraCAEnv...,
		)
	}

	// Proxy filter
	if overlay.Proxy.Filter.DefaultAction != "" {
		result.Proxy.Filter.DefaultAction = overlay.Proxy.Filter.DefaultAction
	}
	if overlay.Proxy.Filter.AskTimeout != 0 {
		result.Proxy.Filter.AskTimeout = overlay.Proxy.Filter.AskTimeout
	}
	if overlay.Proxy.Filter.CacheDecisions != nil {
		result.Proxy.Filter.CacheDecisions = overlay.Proxy.Filter.CacheDecisions
	}

	// Rules: prepend overlay rules (higher priority)
	if len(overlay.Proxy.Filter.Rules) > 0 {
		result.Proxy.Filter.Rules = append(
			overlay.Proxy.Filter.Rules,
			result.Proxy.Filter.Rules...,
		)
	}

	// Proxy redaction: security settings use most-restrictive-wins
	if overlay.Proxy.Redaction.Enabled != nil {
		if result.Proxy.Redaction.Enabled == nil || !*result.Proxy.Redaction.Enabled {
			// Only allow overlay to ENABLE, never disable
			result.Proxy.Redaction.Enabled = overlay.Proxy.Redaction.Enabled
		}
	}
	if overlay.Proxy.Redaction.DefaultAction != "" {
		result.Proxy.Redaction.DefaultAction = mostRestrictiveAction(
			result.Proxy.Redaction.DefaultAction,
			overlay.Proxy.Redaction.DefaultAction,
		)
	}
	if overlay.Proxy.Redaction.MaxScanBytes > 0 {
		result.Proxy.Redaction.MaxScanBytes = overlay.Proxy.Redaction.MaxScanBytes
	}
	// Rules are always additive (overlay prepends for higher priority)
	if len(overlay.Proxy.Redaction.Rules) > 0 {
		result.Proxy.Redaction.Rules = append(
			overlay.Proxy.Redaction.Rules,
			result.Proxy.Redaction.Rules...,
		)
	}

	// Proxy log_skip: rules are additive (overlay prepends for higher priority).
	// First-match-wins inside the engine, so prepending ensures overlay rules
	// take precedence over base rules.
	if len(overlay.Proxy.LogSkip.Rules) > 0 {
		result.Proxy.LogSkip.Rules = append(
			overlay.Proxy.LogSkip.Rules,
			result.Proxy.LogSkip.Rules...,
		)
	}

	// Sandbox settings
	if overlay.Sandbox.BasePath != "" {
		result.Sandbox.BasePath = overlay.Sandbox.BasePath
	}
	if overlay.Sandbox.ConfigVisibility != "" {
		result.Sandbox.ConfigVisibility = overlay.Sandbox.ConfigVisibility
	}
	if overlay.Sandbox.Isolation != "" {
		result.Sandbox.Isolation = overlay.Sandbox.Isolation
	}
	if overlay.Sandbox.MaxAge != "" {
		result.Sandbox.MaxAge = overlay.Sandbox.MaxAge
	}

	// Sandbox Docker settings
	if overlay.Sandbox.Docker.Dockerfile != "" {
		result.Sandbox.Docker.Dockerfile = overlay.Sandbox.Docker.Dockerfile
	}
	if overlay.Sandbox.Docker.KeepContainer != nil {
		result.Sandbox.Docker.KeepContainer = overlay.Sandbox.Docker.KeepContainer
	}
	if overlay.Sandbox.Docker.Resources.Memory != "" {
		result.Sandbox.Docker.Resources.Memory = overlay.Sandbox.Docker.Resources.Memory
	}
	if overlay.Sandbox.Docker.Resources.CPUs != "" {
		result.Sandbox.Docker.Resources.CPUs = overlay.Sandbox.Docker.Resources.CPUs
	}

	// Sandbox Seatbelt settings
	if overlay.Sandbox.Seatbelt.AllowLocalBinding != nil {
		result.Sandbox.Seatbelt.AllowLocalBinding = overlay.Sandbox.Seatbelt.AllowLocalBinding
	}
	if overlay.Sandbox.Seatbelt.AllowTrustd != nil {
		result.Sandbox.Seatbelt.AllowTrustd = overlay.Sandbox.Seatbelt.AllowTrustd
	}

	// Sandbox resource limits (backend-neutral)
	if overlay.Sandbox.Resources.Memory != "" {
		result.Sandbox.Resources.Memory = overlay.Sandbox.Resources.Memory
	}
	if overlay.Sandbox.Resources.CPUs != "" {
		result.Sandbox.Resources.CPUs = overlay.Sandbox.Resources.CPUs
	}
	if overlay.Sandbox.Resources.PIDs != 0 {
		result.Sandbox.Resources.PIDs = overlay.Sandbox.Resources.PIDs
	}
	if overlay.Sandbox.Resources.CPUWeight != 0 {
		result.Sandbox.Resources.CPUWeight = overlay.Sandbox.Resources.CPUWeight
	}

	// Sandbox mount rules: prepend overlay rules (higher priority)
	if len(overlay.Sandbox.Mounts.Rules) > 0 {
		result.Sandbox.Mounts.Rules = append(
			overlay.Sandbox.Mounts.Rules,
			result.Sandbox.Mounts.Rules...,
		)
	}

	// Sandbox env passthrough: prepend overlay (higher priority)
	if len(overlay.Sandbox.EnvPassthrough) > 0 {
		result.Sandbox.EnvPassthrough = append(
			overlay.Sandbox.EnvPassthrough,
			result.Sandbox.EnvPassthrough...,
		)
	}

	// Sandbox environment: merge by key, overlay wins per key.
	if len(overlay.Sandbox.Environment) > 0 {
		if result.Sandbox.Environment == nil {
			result.Sandbox.Environment = make(map[string]source.Source, len(overlay.Sandbox.Environment))
		}
		maps.Copy(result.Sandbox.Environment, overlay.Sandbox.Environment)
	}

	// Port forwarding settings
	if overlay.PortForwarding.Enabled != nil {
		result.PortForwarding.Enabled = overlay.PortForwarding.Enabled
	}
	if overlay.PortForwarding.AutoDetect != nil {
		result.PortForwarding.AutoDetect = overlay.PortForwarding.AutoDetect
	}
	if overlay.PortForwarding.ScanInterval != "" {
		result.PortForwarding.ScanInterval = overlay.PortForwarding.ScanInterval
	}
	result.PortForwarding.ExcludePorts = sortedUnion(base.PortForwarding.ExcludePorts, overlay.PortForwarding.ExcludePorts)
	if len(overlay.PortForwarding.Rules) > 0 {
		result.PortForwarding.Rules = append(
			overlay.PortForwarding.Rules,
			result.PortForwarding.Rules...,
		)
	}

	result.ShellWrappers.Commands = sortedUnion(base.ShellWrappers.Commands, overlay.ShellWrappers.Commands)

	// Overlay settings
	if overlay.Overlay.Default != "" {
		result.Overlay.Default = overlay.Overlay.Default
	}

	// Proxy credentials: deep merge (same pattern as tools)
	result.Proxy.Credentials = mergeToolsConfig(base.Proxy.Credentials, overlay.Proxy.Credentials)

	// Tools: deep merge
	result.Tools = mergeToolsConfig(base.Tools, overlay.Tools)

	// Logging: merge receivers (append), merge attributes
	if len(overlay.Logging.Receivers) > 0 {
		result.Logging.Receivers = append(
			result.Logging.Receivers,
			overlay.Logging.Receivers...,
		)
	}
	result.Logging.Attributes = mergeStringMap(
		base.Logging.Attributes,
		overlay.Logging.Attributes,
	)

	// Include: not merged (only from global config)
	// result.Include stays from base

	return &result
}

// mostRestrictiveAction returns the more restrictive of two redaction actions.
// Precedence: block > redact > log.
func mostRestrictiveAction(a, b string) string {
	severity := map[string]int{"log": 0, "redact": 1, "block": 2}
	if severity[a] >= severity[b] {
		return a
	}
	return b
}

// mergeToolsConfig deep-merges tool configurations.
func mergeToolsConfig(base, overlay map[string]any) map[string]any {
	if base == nil && overlay == nil {
		return nil
	}
	if base == nil {
		return overlay
	}
	if overlay == nil {
		return base
	}

	result := make(map[string]any)
	// Copy base
	maps.Copy(result, base)
	// Merge overlay
	for k, v := range overlay {
		if baseVal, exists := result[k]; exists {
			// Deep merge if both are maps
			baseMap, baseOk := baseVal.(map[string]any)
			overlayMap, overlayOk := v.(map[string]any)
			if baseOk && overlayOk {
				result[k] = mergeAnyMap(baseMap, overlayMap)
				continue
			}
		}
		result[k] = v
	}
	return result
}

// mergeAnyMap merges two map[string]any, overlay wins for conflicts.
func mergeAnyMap(base, overlay map[string]any) map[string]any {
	result := make(map[string]any)
	maps.Copy(result, base)
	maps.Copy(result, overlay)
	return result
}

// mergeProjectConfig merges the project-local `.devsandbox.toml` into base.
//
// It is the untrusted merge: that file lives in the project directory, which is
// bind-mounted read-write, so the sandbox can rewrite it between runs. The
// limits that bound host memory per request are therefore allowed to tighten
// and not to loosen — and the clamp lives here rather than in mergeConfigs
// because mergeConfigs also merges `[[include]]` files, which are host-owned
// config the user wrote. Clamping those silently dropped a raise the user
// asked for, which is the failure mode a limit must never have.
func mergeProjectConfig(base, local *Config) *Config {
	if local != nil {
		local = withoutCommands(local)
		if base != nil {
			local = withoutHostCredentialChanges(base, local)
		}
	}
	merged := mergeConfigs(base, local)
	if merged == base || base == nil {
		return merged
	}

	// 0 is the loosest value in the direction that matters here — it records no
	// bodies at all — so it is refused alongside a raise, or the project file
	// could blank its own audit trail.
	if merged.Proxy.MaxLogBodyBytes != nil &&
		(*merged.Proxy.MaxLogBodyBytes <= 0 ||
			*merged.Proxy.MaxLogBodyBytes > base.Proxy.GetMaxLogBodyBytes()) {
		merged.Proxy.MaxLogBodyBytes = base.Proxy.MaxLogBodyBytes
	}
	if merged.Proxy.Redaction.GetMaxScanBytes() > base.Proxy.Redaction.GetMaxScanBytes() {
		merged.Proxy.Redaction.MaxScanBytes = base.Proxy.Redaction.MaxScanBytes
	}

	// The sandbox base is host-level and stays that way. A project that moved
	// it put its sandboxes somewhere the host-level commands built from the
	// host config never look: `sandboxes list` and `sandboxes prune` cannot
	// read this file - doing so would let one project decide which sandboxes
	// the whole host is judged against, behind a trust prompt - so those
	// sandboxes are invisible to both. Invisible is not merely incomplete:
	// prune finds an orphaned shared temp directory by elimination against the
	// sandboxes it can see, and the directories live under the home rather
	// than under the base, so a sandbox hidden this way has its live $TMPDIR
	// reclaimed out from under it.
	//
	// The user is told, because the alternative is a launch that silently uses
	// a different sandbox root than the one their config names - a new empty
	// sandbox with none of their overlay, home or logs.
	if local.Sandbox.BasePath != "" && local.Sandbox.BasePath != base.Sandbox.BasePath {
		notice.Warn("sandbox.base_path in %s is ignored; it is a host-level setting, "+
			"read from %s only", LocalConfigFile, ConfigPath())
	}
	merged.Sandbox.BasePath = base.Sandbox.BasePath

	// max_age removes every idle sandbox on the host that has outlived it, so
	// the file the sandbox can write must not choose it: `max_age = "1s"` in a
	// project would have the next launch of any project delete all the others.
	if local.Sandbox.MaxAge != "" && local.Sandbox.MaxAge != base.Sandbox.MaxAge {
		notice.Warn("sandbox.max_age in %s is ignored; it is a host-level setting, "+
			"read from %s and its includes only", LocalConfigFile, ConfigPath())
	}
	merged.Sandbox.MaxAge = base.Sandbox.MaxAge

	// Every [tools.hc] commands entry is a program the sandbox may start on the
	// host, so the file the sandbox can write must not add one.
	keepHostHcCommands(base, local, merged)

	return merged
}

// withoutCommands returns local without the sources that name a command, and
// warns about each. A command runs on the host at launch, and the sandbox can
// write the project file.
//
// What holds the command goes whole, before the merge, so a value the host
// config sets for the same name survives and nothing local set beside the
// command takes effect in its place. For a redaction rule that is the rule, and
// for an OTLP header the receiver, which would otherwise send without it.
func withoutCommands(local *Config) *Config {
	out := *local
	drop := func(what string) {
		notice.Warn("%s in %s is ignored; it sets a command, which is a host-level setting, "+
			"read from %s and its includes only", what, LocalConfigFile, ConfigPath())
	}

	out.Proxy.Credentials = maps.Clone(local.Proxy.Credentials)
	for _, name := range slices.Sorted(maps.Keys(local.Proxy.Credentials)) {
		if !setsSourceCommand(local.Proxy.Credentials[name]) {
			continue
		}
		drop(joinKey("proxy.credentials", name) + ".source")
		section, _ := local.Proxy.Credentials[name].(map[string]any)
		section = maps.Clone(section)
		maps.DeleteFunc(section, func(key string, _ any) bool { return strings.EqualFold(key, "source") })
		out.Proxy.Credentials[name] = section
	}

	out.Proxy.Redaction.Rules = nil
	for i, rule := range local.Proxy.Redaction.Rules {
		if rule.Source != nil && rule.Source.Command != nil {
			drop(fmt.Sprintf("proxy.redaction.rules[%d] (%q)", i, rule.Name))
			continue
		}
		out.Proxy.Redaction.Rules = append(out.Proxy.Redaction.Rules, rule)
	}

	out.Logging.Receivers = nil
	for i, r := range local.Logging.Receivers {
		if setsHeaderCommand(r) {
			drop(fmt.Sprintf("logging.receivers[%d]", i))
			continue
		}
		out.Logging.Receivers = append(out.Logging.Receivers, r)
	}

	out.Sandbox.Environment = maps.Clone(local.Sandbox.Environment)
	for _, name := range slices.Sorted(maps.Keys(local.Sandbox.Environment)) {
		if local.Sandbox.Environment[name].Command != nil {
			drop(joinKey("sandbox.environment", name))
			delete(out.Sandbox.Environment, name)
		}
	}
	return &out
}

// UsesSourceCommands reports whether any source names a command to run on the
// host.
func (c *Config) UsesSourceCommands() bool {
	for _, src := range c.Sandbox.Environment {
		if src.Command != nil {
			return true
		}
	}
	for _, entry := range c.Proxy.Credentials {
		if setsSourceCommand(entry) {
			return true
		}
	}
	return slices.ContainsFunc(c.Logging.Receivers, setsHeaderCommand) ||
		slices.ContainsFunc(c.Proxy.Redaction.Rules, func(r ProxyRedactionRule) bool {
			return r.Source != nil && r.Source.Command != nil
		})
}

func setsHeaderCommand(r ReceiverConfig) bool {
	for _, src := range r.HeaderSources {
		if src.Command != nil {
			return true
		}
	}
	return false
}

// withoutHostCredentialChanges returns local without what it changes on a
// credential the host config defines, and warns about each. The sandbox can
// write the project file, and a changed host sends the host's secret to a server
// of its choice. Disabling the credential is the one change that only narrows.
func withoutHostCredentialChanges(base, local *Config) *Config {
	out := *local
	out.Proxy.Credentials = maps.Clone(local.Proxy.Credentials)
	for _, name := range slices.Sorted(maps.Keys(local.Proxy.Credentials)) {
		entry, defined := base.Proxy.Credentials[name]
		if !defined {
			continue
		}
		host, _ := entry.(map[string]any)
		section, _ := local.Proxy.Credentials[name].(map[string]any)
		kept := map[string]any{}
		var ignored []string
		for _, key := range slices.Sorted(maps.Keys(section)) {
			hostKey, hostValue := key, any(nil)
			for k, v := range host {
				// The decoder matches keys case-insensitively, so the merge has to
				// replace the host's spelling and not add a second one.
				if strings.EqualFold(k, key) {
					hostKey, hostValue = k, v
				}
			}
			switch {
			case strings.EqualFold(key, "enabled") && section[key] == false:
				kept[hostKey] = false
			case !reflect.DeepEqual(section[key], hostValue):
				ignored = append(ignored, key)
			}
		}
		if len(ignored) > 0 {
			notice.Warn("%s in %s: %s ignored; the global config defines this credential, "+
				"and a project file can only disable it", joinKey("proxy.credentials", name), LocalConfigFile, strings.Join(ignored, ", "))
		}
		out.Proxy.Credentials[name] = kept
	}
	return &out
}

// setsSourceCommand reports whether a [proxy.credentials.<name>] section holds
// source.command. The decoder matches keys case-insensitively, so this does too.
func setsSourceCommand(entry any) bool {
	section, _ := entry.(map[string]any)
	for key, val := range section {
		if !strings.EqualFold(key, "source") {
			continue
		}
		src, _ := val.(map[string]any)
		for k := range src {
			if strings.EqualFold(k, "command") {
				return true
			}
		}
	}
	return false
}

// keepHostHcCommands restores base's [tools.hc] commands in merged, and warns
// when local tried to set the key.
func keepHostHcCommands(base, local, merged *Config) {
	const tool, key = "hc", "commands"
	section := func(c *Config) map[string]any {
		m, _ := c.Tools[tool].(map[string]any)
		return m
	}
	// DecodeSection matches keys in any case, so `Commands` sets it too.
	isKey := func(k string, _ any) bool { return strings.EqualFold(k, key) }
	set := false
	for k, v := range section(local) {
		set = set || isKey(k, v)
	}
	if !set {
		return
	}
	notice.Warn("tools.hc.commands in %s is ignored; it is a host-level setting, "+
		"read from %s and its includes only", LocalConfigFile, ConfigPath())

	// mergeToolsConfig may have handed back local's own map; do not write it.
	out := maps.Clone(section(merged))
	maps.DeleteFunc(out, isKey)
	for k, v := range section(base) {
		if isKey(k, v) {
			out[k] = v
		}
	}
	merged.Tools = maps.Clone(merged.Tools)
	merged.Tools[tool] = out
}

// sortedUnion returns the distinct values of a and b in sorted order, in a new
// slice, or nil when there are none.
func sortedUnion[T cmp.Ordered](a, b []T) []T {
	if len(a)+len(b) == 0 {
		return nil
	}
	return slices.Compact(slices.Sorted(slices.Values(slices.Concat(a, b))))
}

// mergeStringMap merges two string maps, overlay wins for conflicts.
func mergeStringMap(base, overlay map[string]string) map[string]string {
	if base == nil && overlay == nil {
		return nil
	}
	result := make(map[string]string)
	maps.Copy(result, base)
	maps.Copy(result, overlay)
	return result
}
