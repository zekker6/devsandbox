// Package config provides configuration file support for devsandbox.
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"devsandbox/internal/cgroups"
	"devsandbox/internal/notice"
	"devsandbox/internal/shellwrap"
	"devsandbox/internal/source"
	"github.com/BurntSushi/toml"
)

const (
	// MinPort is the minimum valid port number.
	MinPort = 1
	// MaxPort is the maximum valid port number.
	MaxPort = 65535
	// MaxAskTimeout is the maximum ask timeout in seconds (10 minutes).
	MaxAskTimeout = 600
	// DefaultMaxLogBodyBytes is how much of a request or response body the
	// proxy records in a log entry when proxy.max_log_body_bytes is unset.
	DefaultMaxLogBodyBytes = 256 * 1024
	// MaxLogBodyBytesLimit caps proxy.max_log_body_bytes. An entry carries a
	// base64 request body and a response body on one line, and `devsandbox logs
	// proxy` reads those lines with a fixed 8 MiB bound - so a limit set past
	// this leaves the reader refusing records the writer produced, dropping the
	// remainder of the file it meets one in. Two thirds of the reader's bound
	// leaves room for base64 expansion and the entry's own fields.
	MaxLogBodyBytesLimit = 2 * 1024 * 1024
	// DefaultMaxRedactionScanBytes bounds the request body the redaction scan
	// buffers when proxy.redaction.max_scan_bytes is unset. The scan needs the
	// whole body before it can decide, so this is host memory a single request
	// can hold - and the proxy runs outside the sandbox's resource limits. A
	// body past the limit is blocked rather than forwarded on a partial scan.
	DefaultMaxRedactionScanBytes = 10 * 1024 * 1024
)

// Config represents the devsandbox configuration file.
type Config struct {
	// Proxy contains proxy mode settings.
	Proxy ProxyConfig `toml:"proxy"`

	// Sandbox contains sandbox settings.
	Sandbox SandboxConfig `toml:"sandbox"`

	// Overlay contains global overlayfs settings.
	Overlay OverlayConfig `toml:"overlay"`

	// Tools contains per-tool configuration as raw maps.
	// Each tool is responsible for parsing its own section.
	Tools map[string]any `toml:"tools"`

	// Logging contains remote logging settings.
	Logging LoggingConfig `toml:"logging"`

	// PortForwarding contains port forwarding settings.
	PortForwarding PortForwardingConfig `toml:"port_forwarding"`

	// ShellWrappers selects extra commands the host shell wrappers route
	// through devsandbox.
	ShellWrappers ShellWrappersConfig `toml:"shell_wrappers"`

	// Include contains conditional config includes.
	Include []Include `toml:"include"`
}

// ProxyConfig contains proxy-related configuration.
type ProxyConfig struct {
	// Enabled sets whether proxy mode is enabled by default.
	// Uses pointer to distinguish between unset (nil) and explicit false.
	Enabled *bool `toml:"enabled"`

	// MITM enables HTTPS Man-in-the-Middle interception.
	// When false, HTTPS connections are tunneled through without decryption.
	// Default: true (nil = enabled).
	MITM *bool `toml:"mitm"`

	// CAKeyType selects the key algorithm of a newly created proxy CA and of
	// the leaf certificates it signs: "ecdsa" (P-256, the default) or "rsa"
	// (RSA-4096 CA, RSA-2048 leaves) for TLS clients that cannot verify ECDSA.
	// A sandbox that already has a CA keeps it whatever this says.
	CAKeyType string `toml:"ca_key_type"`

	// Port is the default proxy server port.
	Port int `toml:"port"`

	// Filter contains HTTP request filtering configuration.
	Filter ProxyFilterConfig `toml:"filter"`

	// Credentials contains per-injector credential injection configuration.
	// Each key is an injector name (e.g., "github"), and the value is
	// a map of injector-specific settings. Each injector parses its own config.
	// All injectors are disabled by default.
	Credentials map[string]any `toml:"credentials"`

	// ExtraEnv is a list of additional environment variable names that will be
	// set to the proxy URL when proxy mode is enabled.
	// Useful for tools with non-standard proxy configuration (e.g., YARN_HTTP_PROXY).
	// The built-in set these are appended to lives in internal/proxyenv, shared by
	// every backend.
	ExtraEnv []string `toml:"extra_env"`

	// ExtraCAEnv is a list of additional environment variable names that will be
	// set to the CA certificate path when proxy mode is enabled.
	// Useful for tools with non-standard CA bundle configuration.
	// The built-in set these are appended to lives in internal/proxyenv, shared by
	// every backend.
	ExtraCAEnv []string `toml:"extra_ca_env"`

	// Redaction contains content redaction scanning configuration.
	Redaction ProxyRedactionConfig `toml:"redaction"`

	// LogSkip contains rules for suppressing request log entries.
	// Matched entries are dropped from both the local jsonl file and remote
	// log dispatchers (syslog/OTLP). Empty rules → nothing is skipped.
	LogSkip ProxyLogSkipConfig `toml:"log_skip"`

	// MaxLogBodyBytes bounds how many bytes of a request or response body are
	// recorded in a log entry. The body itself always reaches its destination
	// whole; only the recorded copy is bounded, and an entry cut short is
	// marked with req_body_truncated / resp_body_truncated.
	// nil → DefaultMaxLogBodyBytes. 0 records no bodies at all.
	// Read through GetMaxLogBodyBytes.
	MaxLogBodyBytes *int `toml:"max_log_body_bytes"`
}

// GetMaxLogBodyBytes returns the request-log body capture limit, defaulting to
// DefaultMaxLogBodyBytes when unset.
func (p ProxyConfig) GetMaxLogBodyBytes() int {
	if p.MaxLogBodyBytes == nil {
		return DefaultMaxLogBodyBytes
	}
	return *p.MaxLogBodyBytes
}

// IsEnabled returns whether proxy is enabled (defaults to false).
func (p ProxyConfig) IsEnabled() bool {
	if p.Enabled == nil {
		return false
	}
	return *p.Enabled
}

// Proxy CA key algorithms accepted by proxy.ca_key_type.
const (
	CAKeyTypeECDSA = "ecdsa"
	CAKeyTypeRSA   = "rsa"
)

// IsMITMEnabled returns whether MITM is enabled (defaults to true).
func (p ProxyConfig) IsMITMEnabled() bool {
	if p.MITM == nil {
		return true
	}
	return *p.MITM
}

// ProxyFilterConfig contains HTTP filtering settings.
// Filtering is enabled when DefaultAction is set.
type ProxyFilterConfig struct {
	// DefaultAction is the action when no rule matches.
	// Setting this enables filtering:
	// - "block": block unmatched requests (whitelist behavior)
	// - "allow": allow unmatched requests (blacklist behavior)
	// - "ask": prompt user for unmatched requests
	DefaultAction string `toml:"default_action"`

	// AskTimeout is the timeout in seconds for ask mode decisions.
	// Default: 30
	AskTimeout int `toml:"ask_timeout"`

	// CacheDecisions enables caching of ask mode decisions for the session.
	// Default: true
	CacheDecisions *bool `toml:"cache_decisions"`

	// Rules is the list of filter rules.
	Rules []ProxyFilterRule `toml:"rules"`
}

// ProxyFilterRule defines a single filtering rule.
type ProxyFilterRule struct {
	// Pattern is the pattern to match (exact, glob, or regex).
	Pattern string `toml:"pattern"`

	// Action specifies what to do: "allow", "block", or "ask".
	Action string `toml:"action"`

	// Scope defines what to match: "host", "path", or "url".
	// Default: "host"
	Scope string `toml:"scope"`

	// Type specifies pattern type: "exact", "glob", or "regex".
	// Default: "glob"
	Type string `toml:"type"`

	// Reason is shown when blocking a request.
	Reason string `toml:"reason"`
}

// ProxyLogSkipConfig contains rules for suppressing request log entries.
// Skip is absolute: matched entries are dropped from both the local jsonl
// file and remote log dispatchers, with no carve-out for errors or blocks.
type ProxyLogSkipConfig struct {
	// Rules is the list of skip rules; first match wins.
	Rules []ProxyLogSkipRule `toml:"rules"`
}

// ProxyLogSkipRule defines a single log-skip rule.
type ProxyLogSkipRule struct {
	// Pattern is the pattern to match (exact, glob, or regex).
	Pattern string `toml:"pattern"`

	// Scope defines what to match: "host", "path", or "url".
	// Default: "host"
	Scope string `toml:"scope"`

	// Type specifies pattern type: "exact", "glob", or "regex".
	// Default: "glob" (regex auto-detected on metacharacters).
	Type string `toml:"type"`
}

// ProxyRedactionConfig contains content redaction settings.
type ProxyRedactionConfig struct {
	// Enabled enables content redaction scanning.
	// Default: false (nil = disabled).
	Enabled *bool `toml:"enabled"`

	// DefaultAction is the action when a secret is detected.
	// "block", "redact", or "log". Default: "block".
	DefaultAction string `toml:"default_action"`

	// Rules is the list of redaction rules.
	Rules []ProxyRedactionRule `toml:"rules"`

	// MaxScanBytes bounds how much of a request body the redaction scan
	// buffers before deciding. A body past this is blocked, since a partial
	// scan cannot prove the rest carries no secret.
	// 0 → DefaultMaxRedactionScanBytes. Read through GetMaxScanBytes.
	MaxScanBytes int `toml:"max_scan_bytes"`
}

// GetMaxScanBytes returns the redaction scan limit, defaulting to
// DefaultMaxRedactionScanBytes when unset.
func (c ProxyRedactionConfig) GetMaxScanBytes() int {
	if c.MaxScanBytes <= 0 {
		return DefaultMaxRedactionScanBytes
	}
	return c.MaxScanBytes
}

// ProxyRedactionRule defines a single redaction rule.
type ProxyRedactionRule struct {
	// Name is an optional human-readable identifier.
	// Auto-generated as "rule-<index>" if omitted.
	Name string `toml:"name"`

	// Action overrides the default action for this rule.
	Action string `toml:"action"`

	// Source resolves the secret value. Mutually exclusive with Pattern.
	Source *ProxyRedactionSource `toml:"source"`

	// Pattern is a regex pattern to match. Mutually exclusive with Source.
	Pattern string `toml:"pattern"`
}

// ProxyRedactionSource defines where to get the secret value.
type ProxyRedactionSource struct {
	// Value is a static secret string.
	Value string `toml:"value"`
	// Env is the name of an environment variable.
	Env string `toml:"env"`
	// File is a path to a file containing the secret.
	File string `toml:"file"`
	// EnvFileKey is a key to look up in project .env files.
	EnvFileKey string `toml:"env_file_key"`
	// Command is the argv of a host program that prints the secret.
	Command []string `toml:"command"`
}

// ConfigVisibility defines how .devsandbox.toml is exposed to the sandbox.
type ConfigVisibility string

const (
	// ConfigVisibilityHidden hides the config file from the sandbox (default).
	ConfigVisibilityHidden ConfigVisibility = "hidden"
	// ConfigVisibilityReadOnly exposes the config file as read-only.
	ConfigVisibilityReadOnly ConfigVisibility = "readonly"
	// ConfigVisibilityReadWrite exposes the config file as read-write.
	ConfigVisibilityReadWrite ConfigVisibility = "readwrite"
)

// IsolationBackend defines the isolation backend type.
type IsolationBackend string

const (
	// IsolationAuto automatically selects the best available backend.
	IsolationAuto IsolationBackend = "auto"
	// IsolationBwrap uses bubblewrap for isolation (Linux only).
	IsolationBwrap IsolationBackend = "bwrap"
	// IsolationDocker uses Docker containers for isolation (cross-platform).
	IsolationDocker IsolationBackend = "docker"
	// IsolationKrun runs the sandbox image inside a libkrun microVM
	// (podman + --runtime krun) for hardware-level isolation.
	IsolationKrun IsolationBackend = "krun"
	// IsolationSeatbelt uses Seatbelt for isolation (macOS only).
	IsolationSeatbelt IsolationBackend = "seatbelt"
)

// DockerConfig contains Docker-specific sandbox settings.
type DockerConfig struct {
	// Dockerfile is the path to the Dockerfile used to build the sandbox image.
	// Defaults to ~/.config/devsandbox/Dockerfile if not set.
	Dockerfile string `toml:"dockerfile"`

	// KeepContainer keeps the container after exit for fast restarts.
	// Defaults to true.
	KeepContainer *bool `toml:"keep_container"`

	// Resources contains container resource limits.
	Resources DockerResourcesConfig `toml:"resources"`
}

// DockerResourcesConfig contains Docker container resource limits.
type DockerResourcesConfig struct {
	// Memory limit (e.g., "4g", "512m").
	Memory string `toml:"memory"`
	// CPU limit (e.g., "2", "0.5").
	CPUs string `toml:"cpus"`
}

// ResourcesConfig contains backend-neutral sandbox resource limits.
type ResourcesConfig struct {
	// Memory limit (e.g., "4g", "512m"). Empty means unlimited.
	Memory string `toml:"memory"`
	// CPUs limit (e.g., "2", "0.5"). Empty means unlimited.
	CPUs string `toml:"cpus"`
	// PIDs is the maximum number of processes/threads. Zero means unlimited.
	PIDs int `toml:"pids"`
	// CPUWeight is the scheduler share against other processes while the CPU
	// is contended (1-10000, default 100), or "idle". Zero leaves it unset.
	CPUWeight cgroups.CPUWeight `toml:"cpu_weight"`
}

// Limits converts the section to the limit type the isolator and cgroups layers
// use, so the conversion exists once rather than at each call site.
func (r ResourcesConfig) Limits() cgroups.Limits {
	return cgroups.Limits{Memory: r.Memory, CPUs: r.CPUs, PIDs: r.PIDs, CPUWeight: r.CPUWeight}
}

// IsKeepContainerEnabled returns whether container persistence is enabled (defaults to true).
func (d DockerConfig) IsKeepContainerEnabled() bool {
	if d.KeepContainer == nil {
		return true
	}
	return *d.KeepContainer
}

// SeatbeltConfig contains settings for the native macOS backend. Each one
// widens the Seatbelt policy, so each is off unless it is set.
type SeatbeltConfig struct {
	// AllowLocalBinding lets the workload listen on IP ports, on every local
	// address, and connect to every loopback port, in proxy mode too.
	AllowLocalBinding *bool `toml:"allow_local_binding"`

	// AllowTrustd lets the workload use the macOS certificate trust service,
	// which fetches revocation data for it outside the proxy.
	AllowTrustd *bool `toml:"allow_trustd"`
}

// IsLocalBindingAllowed returns whether IP listeners are allowed (defaults to false).
func (s SeatbeltConfig) IsLocalBindingAllowed() bool {
	return s.AllowLocalBinding != nil && *s.AllowLocalBinding
}

// IsTrustdAllowed returns whether the certificate trust service is allowed (defaults to false).
func (s SeatbeltConfig) IsTrustdAllowed() bool {
	return s.AllowTrustd != nil && *s.AllowTrustd
}

// SandboxConfig contains sandbox-related configuration.
type SandboxConfig struct {
	// BasePath is the directory where sandbox homes are stored.
	// Defaults to ~/.local/share/devsandbox if not set.
	BasePath string `toml:"base_path"`

	// Mounts contains custom mount rules.
	Mounts MountsConfig `toml:"mounts"`

	// ConfigVisibility controls how .devsandbox.toml is exposed to the sandbox.
	// Values: "hidden" (default), "readonly", "readwrite"
	ConfigVisibility ConfigVisibility `toml:"config_visibility"`

	// Isolation specifies the isolation backend.
	// Values: "auto" (default), "bwrap", "docker"
	Isolation IsolationBackend `toml:"isolation"`

	// UseEmbedded controls whether embedded bwrap/pasta binaries are used.
	// When false, only system-installed binaries are used.
	// Uses pointer to distinguish between unset (nil) and explicit false.
	// Default: true
	UseEmbedded *bool `toml:"use_embedded"`

	// HideEnvFiles controls whether .env files are hidden from the sandbox.
	// When true, .env files are overlaid with /dev/null to prevent credential leaks.
	// When false, .env files are visible inside the sandbox.
	// Uses pointer to distinguish between unset (nil) and explicit false.
	// Default: true
	HideEnvFiles *bool `toml:"hide_env_files"`

	// EnvPassthrough is a list of host environment variable names to pass through
	// to the sandbox. Variables not set on the host are silently skipped.
	EnvPassthrough []string `toml:"env_passthrough"`

	// Environment sets env vars inside the sandbox. Each key is a variable
	// name; each value is a resolved source (value / env / file). Declaring
	// the same variable name in both EnvPassthrough and Environment is a
	// validation error.
	Environment map[string]source.Source `toml:"environment"`

	// Docker contains Docker-specific settings.
	Docker DockerConfig `toml:"docker"`

	// Seatbelt contains settings for the native macOS backend.
	Seatbelt SeatbeltConfig `toml:"seatbelt"`

	// Resources contains backend-neutral sandbox resource limits honored by
	// all isolation backends.
	Resources ResourcesConfig `toml:"resources"`

	// MaxAge bounds how long a sandbox lives after it was created ("30d",
	// "2w", "12h"). Each launch removes every idle sandbox older than this,
	// including the one it is about to use, which is then recreated empty.
	// Empty disables expiry. Host-level: a project .devsandbox.toml cannot
	// set it, because it decides the fate of every project's sandbox.
	MaxAge string `toml:"max_age"`
}

// ResolvedResources merges the backend-neutral [sandbox.resources] section over the
// deprecated [sandbox.docker.resources] section, field by field, with the new section
// winning. Merging per field means setting only pids in the new section does not
// discard an existing docker-scoped memory limit.
//
// This is the value the docker and krun backends read, and only them. The
// deprecated section names docker in the key path and was never honored by
// bwrap, so feeding it to bwrap would turn a docker-scoped config into a hard
// preflight failure on any host that cannot enforce cgroup limits - the
// opposite of the backward compatibility the alias exists for. bwrap reads
// Sandbox.Resources directly.
func (s SandboxConfig) ResolvedResources() ResourcesConfig {
	resolved := ResourcesConfig{
		Memory: s.Docker.Resources.Memory,
		CPUs:   s.Docker.Resources.CPUs,
	}
	if s.Resources.Memory != "" {
		resolved.Memory = s.Resources.Memory
	}
	if s.Resources.CPUs != "" {
		resolved.CPUs = s.Resources.CPUs
	}
	if s.Resources.PIDs != 0 {
		resolved.PIDs = s.Resources.PIDs
	}
	resolved.CPUWeight = s.Resources.CPUWeight
	return resolved
}

// GetConfigVisibility returns the config visibility (defaults to hidden).
func (s SandboxConfig) GetConfigVisibility() ConfigVisibility {
	if s.ConfigVisibility == "" {
		return ConfigVisibilityHidden
	}
	return s.ConfigVisibility
}

// ProjectConfigMountSource returns the host path every backend binds read-only
// over the project's .devsandbox.toml to apply visibility, or "" when nothing
// is mounted: the file is absent or visibility is readwrite.
//
// readonly exposes the file only when it is a regular file, not a symlink. The
// project directory is sandbox-writable, so a link's target is whatever
// sandboxed code named, and binding it would hand the next launch any host file
// that parses as TOML. Such a file is hidden instead.
func ProjectConfigMountSource(projectDir string, visibility ConfigVisibility) string {
	path := filepath.Join(projectDir, LocalConfigFile)
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	switch visibility {
	case ConfigVisibilityReadWrite:
		return ""
	case ConfigVisibilityReadOnly:
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
			return path
		}
	}
	return os.DevNull
}

// GetIsolation returns the isolation backend (defaults to auto).
func (s SandboxConfig) GetIsolation() IsolationBackend {
	if s.Isolation == "" {
		return IsolationAuto
	}
	return s.Isolation
}

// IsUseEmbeddedEnabled returns whether embedded binaries are enabled (defaults to true).
func (s SandboxConfig) IsUseEmbeddedEnabled() bool {
	if s.UseEmbedded == nil {
		return true
	}
	return *s.UseEmbedded
}

// GetMaxAge returns the sandbox expiry age, or 0 when expiry is disabled. The
// value is checked by Validate, so an unparsable one reads as disabled here.
func (s SandboxConfig) GetMaxAge() time.Duration {
	if s.MaxAge == "" {
		return 0
	}
	d, err := ParseDuration(s.MaxAge)
	if err != nil {
		return 0
	}
	return d
}

// ParseDuration parses a human-friendly duration: anything time.ParseDuration
// accepts, or a whole number of days or weeks ("30d", "2w").
func ParseDuration(s string) (time.Duration, error) {
	if len(s) < 2 {
		return 0, fmt.Errorf("duration too short")
	}

	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}

	unit := s[len(s)-1]
	valueStr := s[:len(s)-1]
	value, err := strconv.Atoi(valueStr)
	if err != nil {
		return 0, fmt.Errorf("invalid number: %s", valueStr)
	}

	switch unit {
	case 'd':
		return time.Duration(value) * 24 * time.Hour, nil
	case 'w':
		return time.Duration(value) * 7 * 24 * time.Hour, nil
	default:
		return 0, fmt.Errorf("unknown unit: %c (use h, d, or w)", unit)
	}
}

// IsHideEnvFilesEnabled returns whether .env file hiding is enabled (defaults to true).
func (s SandboxConfig) IsHideEnvFilesEnabled() bool {
	if s.HideEnvFiles == nil {
		return true
	}
	return *s.HideEnvFiles
}

// MountsConfig defines custom mount rules for the sandbox.
type MountsConfig struct {
	// Rules is the list of mount rules.
	Rules []MountRule `toml:"rules"`
}

// MountRule defines a single mount rule.
type MountRule struct {
	// Pattern is the glob pattern to match paths.
	// Supports ~ expansion and ** for recursive matching.
	// Examples: "~/.config/myapp", "**/secrets/**", "/opt/tools"
	Pattern string `toml:"pattern"`

	// Mode specifies how to handle matching paths:
	// - "hidden": overlay with /dev/null (files only - directory matches are skipped
	//   with a warning; match the files inside a directory instead, e.g. "**/secrets/**")
	// - "readonly": mount as read-only bind mount
	// - "readwrite": mount as read-write bind mount
	// - "overlay": mount with persistent overlayfs (writes saved to sandbox)
	// - "tmpoverlay": mount with tmpfs overlay (writes discarded on exit)
	// Default: "readonly"
	Mode string `toml:"mode"`
}

// OverlayConfig contains global overlay/mount mode settings for tool bindings.
type OverlayConfig struct {
	// Default sets the mount mode for all tool bindings.
	// Values: "split" (default), "overlay", "tmpoverlay", "readonly", "readwrite"
	Default string `toml:"default"`
}

// GetDefault returns the default mount mode (defaults to "split").
func (o OverlayConfig) GetDefault() string {
	if o.Default == "" {
		return "split"
	}
	return o.Default
}

// ToolSection returns the `[tools.<name>]` section of an untyped tools map, or
// nil when the tool has no section or the section is not a table.
//
// It takes the map rather than a *Config receiver because both isolation
// backends carry the tools map as a bare field. One definition means a change
// to how a tool section resolves cannot reach one backend and miss the other,
// which would give the same config file different mount behavior per backend.
func ToolSection(toolsConfig map[string]any, toolName string) map[string]any {
	section, ok := toolsConfig[toolName]
	if !ok {
		return nil
	}
	m, ok := section.(map[string]any)
	if !ok {
		return nil
	}
	return m
}

// ToolMountMode returns the tool's mount_mode, or "" when the section is
// absent or the key is unset or not a string. An empty result falls through to
// the global default at ResolveBindingType.
func ToolMountMode(toolsConfig map[string]any, toolName string) string {
	mode, _ := ToolSection(toolsConfig, toolName)["mount_mode"].(string)
	return mode
}

// GetToolConfig returns the configuration map for a specific tool.
// Returns nil if the tool has no configuration.
func (c *Config) GetToolConfig(toolName string) map[string]any {
	return ToolSection(c.Tools, toolName)
}

// LoggingConfig contains remote logging configuration.
type LoggingConfig struct {
	// Receivers is a list of remote log destinations.
	Receivers []ReceiverConfig `toml:"receivers"`

	// Attributes are custom key-value pairs added to all log entries.
	Attributes map[string]string `toml:"attributes"`

	// LogFilterDecisions controls whether allow filter decisions are emitted
	// as audit events. When false (default), only deny/ask decisions log.
	// When true, every filter decision logs - high volume, only enable for
	// audit traces over short windows.
	LogFilterDecisions bool `toml:"log_filter_decisions"`
}

// ReceiverConfig defines a single log receiver.
type ReceiverConfig struct {
	// Type is the receiver type: "syslog", "syslog-remote", or "otlp".
	Type string `toml:"type"`

	// Address is the remote server address (for syslog-remote and otlp).
	Address string `toml:"address"`

	// Endpoint is the OTLP endpoint URL (alias for Address, for otlp type).
	Endpoint string `toml:"endpoint"`

	// Protocol is the transport protocol:
	// - For syslog-remote: "udp" or "tcp" (default: udp)
	// - For otlp: "http" or "grpc" (default: http)
	Protocol string `toml:"protocol"`

	// Facility is the syslog facility (e.g., "local0").
	Facility string `toml:"facility"`

	// Tag is the syslog program tag.
	Tag string `toml:"tag"`

	// Headers are custom HTTP headers for OTLP. Values are stored verbatim and
	// are best for non-secret metadata. For tokens or other secrets, prefer
	// HeaderSources, which resolves from env vars, files, or literal values.
	Headers map[string]string `toml:"headers"`

	// HeaderSources defines OTLP headers whose values are resolved from a
	// host environment variable, a file, or a literal value. This keeps
	// secrets out of the config file. Sources take precedence over Headers
	// when the same header name is set in both.
	HeaderSources map[string]source.Source `toml:"header_sources"`

	// BatchSize is the OTLP batch size before flush.
	BatchSize int `toml:"batch_size"`

	// FlushInterval is the OTLP flush interval (e.g., "5s").
	FlushInterval string `toml:"flush_interval"`

	// Insecure disables TLS verification for gRPC connections.
	Insecure bool `toml:"insecure"`
}

// PortForwardingConfig contains port forwarding settings.
type PortForwardingConfig struct {
	// Enabled enables port forwarding.
	Enabled *bool `toml:"enabled"`

	// AutoDetect enables automatic detection of listening ports in the sandbox.
	// Disabled by default for security.
	AutoDetect *bool `toml:"auto_detect"`

	// ScanInterval is how often to scan for new listening ports (e.g., "2s").
	// Defaults to "2s".
	ScanInterval string `toml:"scan_interval"`

	// ExcludePorts is a list of ports to never auto-forward.
	ExcludePorts []int `toml:"exclude_ports"`

	// Rules is the list of port forwarding rules.
	Rules []PortForwardingRule `toml:"rules"`
}

// IsEnabled returns whether port forwarding is enabled (defaults to false).
func (p PortForwardingConfig) IsEnabled() bool {
	if p.Enabled == nil {
		return false
	}
	return *p.Enabled
}

// IsAutoDetectEnabled returns whether auto-detect is enabled (defaults to false).
func (p PortForwardingConfig) IsAutoDetectEnabled() bool {
	if p.AutoDetect == nil {
		return false
	}
	return *p.AutoDetect
}

// GetScanInterval returns the scan interval, defaulting to 2s.
func (p PortForwardingConfig) GetScanInterval() time.Duration {
	if p.ScanInterval == "" {
		return 2 * time.Second
	}
	d, err := time.ParseDuration(p.ScanInterval)
	if err != nil {
		return 2 * time.Second
	}
	return d
}

// PortForwardingRule defines a single port forwarding rule.
type PortForwardingRule struct {
	// Name is an optional identifier for this rule.
	// If empty, auto-generated as "{direction}-{protocol}-{sandbox_port}".
	Name string `toml:"name"`

	// Direction is "inbound" (host→sandbox) or "outbound" (sandbox→host).
	Direction string `toml:"direction"`

	// Protocol is "tcp" or "udp". Defaults to "tcp".
	Protocol string `toml:"protocol"`

	// HostPort is the port on the host side.
	HostPort int `toml:"host_port"`

	// SandboxPort is the port on the sandbox side.
	SandboxPort int `toml:"sandbox_port"`
}

// ShellWrappersConfig configures the host shell wrappers for commands that are
// not supported agents.
type ShellWrappersConfig struct {
	// Commands are the names wrapped to run as `devsandbox run-command <name>`.
	// Empty by default; every config layer adds to the set.
	Commands []string `toml:"commands"`
}

// EffectiveCommands returns Commands deduplicated and sorted, so the generated
// wrappers do not depend on the order names were listed in.
func (s ShellWrappersConfig) EffectiveCommands() []string {
	return sortedUnion(s.Commands, nil)
}

// DefaultConfig returns a Config with default values.
func DefaultConfig() *Config {
	return &Config{
		Proxy: ProxyConfig{
			Enabled: nil, // nil means disabled (default false)
			Port:    8080,
		},
		Sandbox: SandboxConfig{
			BasePath: "", // Empty means use default XDG path
		},
		Overlay: OverlayConfig{},
		Tools:   make(map[string]any),
	}
}

// configDir returns the devsandbox config directory path.
// Uses XDG_CONFIG_HOME/devsandbox or ~/.config/devsandbox
func ConfigDir() string {
	configHome := os.Getenv("XDG_CONFIG_HOME")
	if configHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		configHome = filepath.Join(home, ".config")
	}
	return filepath.Join(configHome, "devsandbox")
}

// ConfigPath returns the path to the config file.
func ConfigPath() string {
	return filepath.Join(ConfigDir(), "config.toml")
}

// DefaultDockerfilePath returns the default Dockerfile path in the config directory.
func DefaultDockerfilePath() string {
	return filepath.Join(ConfigDir(), "Dockerfile")
}

// LoadFrom reads the configuration from the specified path.
// Returns default config if file doesn't exist.
func LoadFrom(path string) (*Config, error) {
	cfg := DefaultConfig()

	if path == "" {
		return cfg, nil
	}

	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}

	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, err
	}
	reportUnknownKeys(path, data)

	// Expand ~ in base path
	if cfg.Sandbox.BasePath != "" {
		cfg.Sandbox.BasePath = expandHome(cfg.Sandbox.BasePath)
	}

	// Validate configuration values
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	return cfg, nil
}

// Validate checks configuration values for security and correctness.
func (c *Config) Validate() error {
	// Check the sections whose schema lives in another package first, so a
	// value of the wrong type is reported before anything reads it.
	if err := validateFreeForm("tools", c.Tools); err != nil {
		return err
	}
	if err := validateFreeForm("proxy.credentials", c.Proxy.Credentials); err != nil {
		return err
	}

	// Validate proxy port
	if c.Proxy.CAKeyType != "" && c.Proxy.CAKeyType != CAKeyTypeECDSA && c.Proxy.CAKeyType != CAKeyTypeRSA {
		return fmt.Errorf("proxy.ca_key_type must be %q or %q, got %q", CAKeyTypeECDSA, CAKeyTypeRSA, c.Proxy.CAKeyType)
	}

	if c.Proxy.Port != 0 {
		if c.Proxy.Port < MinPort || c.Proxy.Port > MaxPort {
			return fmt.Errorf("proxy.port must be between %d and %d, got %d", MinPort, MaxPort, c.Proxy.Port)
		}
	}

	// Validate extra env var names
	for i, name := range c.Proxy.ExtraEnv {
		if name == "" {
			return fmt.Errorf("proxy.extra_env[%d]: variable name cannot be empty", i)
		}
	}
	for i, name := range c.Proxy.ExtraCAEnv {
		if name == "" {
			return fmt.Errorf("proxy.extra_ca_env[%d]: variable name cannot be empty", i)
		}
	}

	// Validate env passthrough var names
	for i, name := range c.Sandbox.EnvPassthrough {
		if name == "" {
			return fmt.Errorf("sandbox.env_passthrough[%d]: variable name cannot be empty", i)
		}
	}

	// Validate environment variable sources
	passthroughSet := make(map[string]struct{}, len(c.Sandbox.EnvPassthrough))
	for _, name := range c.Sandbox.EnvPassthrough {
		passthroughSet[name] = struct{}{}
	}
	for name, src := range c.Sandbox.Environment {
		if name == "" {
			return fmt.Errorf("sandbox.environment: variable name cannot be empty")
		}
		if src.IsZero() {
			return fmt.Errorf("sandbox.environment[%q]: must set value, env, file, or command", name)
		}
		if _, dup := passthroughSet[name]; dup {
			return fmt.Errorf("sandbox.environment[%q]: also listed in sandbox.env_passthrough; declare this variable in exactly one place", name)
		}
	}

	// Validate ask timeout (must be positive if set)
	if c.Proxy.Filter.AskTimeout < 0 {
		return fmt.Errorf("proxy.filter.ask_timeout cannot be negative, got %d", c.Proxy.Filter.AskTimeout)
	}
	if c.Proxy.Filter.AskTimeout > MaxAskTimeout {
		return fmt.Errorf("proxy.filter.ask_timeout cannot exceed %d seconds, got %d", MaxAskTimeout, c.Proxy.Filter.AskTimeout)
	}

	// Validate log body capture limit (0 is a valid opt-out, negative is not)
	if c.Proxy.MaxLogBodyBytes != nil {
		if *c.Proxy.MaxLogBodyBytes < 0 {
			return fmt.Errorf("proxy.max_log_body_bytes cannot be negative, got %d", *c.Proxy.MaxLogBodyBytes)
		}
		if *c.Proxy.MaxLogBodyBytes > MaxLogBodyBytesLimit {
			return fmt.Errorf("proxy.max_log_body_bytes cannot exceed %d bytes, got %d",
				MaxLogBodyBytesLimit, *c.Proxy.MaxLogBodyBytes)
		}
	}

	// Validate base path (no path traversal)
	if c.Sandbox.BasePath != "" {
		if err := validatePath(c.Sandbox.BasePath); err != nil {
			return fmt.Errorf("sandbox.base_path: %w", err)
		}
	}

	if c.Sandbox.MaxAge != "" {
		d, err := ParseDuration(c.Sandbox.MaxAge)
		if err != nil {
			return fmt.Errorf("sandbox.max_age: invalid duration %q: %w", c.Sandbox.MaxAge, err)
		}
		if d <= 0 {
			return fmt.Errorf("sandbox.max_age must be positive, got %q", c.Sandbox.MaxAge)
		}
	}

	// Validate config visibility
	validVisibilities := map[ConfigVisibility]bool{
		"": true, ConfigVisibilityHidden: true, ConfigVisibilityReadOnly: true, ConfigVisibilityReadWrite: true,
	}
	if !validVisibilities[c.Sandbox.ConfigVisibility] {
		return fmt.Errorf("sandbox.config_visibility must be 'hidden', 'readonly', or 'readwrite', got %q", c.Sandbox.ConfigVisibility)
	}

	// Validate overlay default
	validOverlayDefaults := map[string]bool{
		"split": true, "overlay": true, "tmpoverlay": true,
		"readonly": true, "readwrite": true, "": true,
	}
	if !validOverlayDefaults[c.Overlay.Default] {
		return fmt.Errorf("overlay.default must be 'split', 'overlay', 'tmpoverlay', 'readonly', or 'readwrite', got %q", c.Overlay.Default)
	}

	// Validate per-tool mount_mode (also accepts "disabled" to skip a tool entirely)
	validToolMountModes := map[string]bool{
		"split": true, "overlay": true, "tmpoverlay": true,
		"readonly": true, "readwrite": true, "disabled": true, "": true,
	}
	for name, toolRaw := range c.Tools {
		toolCfg, ok := toolRaw.(map[string]any)
		if !ok {
			continue
		}
		mode, ok := toolCfg["mount_mode"].(string)
		if !ok || mode == "" {
			continue
		}
		// A tool that contributes no mounts declares no mount_mode, so the key
		// is already reported as unknown and ignored. Rejecting its value here
		// too would call one key ignorable and fatal in the same breath.
		if !toolDeclaresKey(name, "mount_mode") {
			continue
		}
		if !validToolMountModes[mode] {
			return fmt.Errorf("tools.%s.mount_mode must be 'split', 'overlay', 'tmpoverlay', 'readonly', 'readwrite', or 'disabled', got %q", name, mode)
		}
	}

	// Validate filter rules
	validActions := map[string]bool{"allow": true, "block": true, "ask": true, "": true}
	if c.Proxy.Filter.DefaultAction != "" && !validActions[c.Proxy.Filter.DefaultAction] {
		return fmt.Errorf("proxy.filter.default_action must be 'allow', 'block', or 'ask', got %q", c.Proxy.Filter.DefaultAction)
	}

	for i, rule := range c.Proxy.Filter.Rules {
		if rule.Pattern == "" {
			return fmt.Errorf("proxy.filter.rules[%d].pattern cannot be empty", i)
		}
		if rule.Action != "" && !validActions[rule.Action] {
			return fmt.Errorf("proxy.filter.rules[%d].action must be 'allow', 'block', or 'ask', got %q", i, rule.Action)
		}
	}

	// Validate log_skip rules
	validScopes := map[string]bool{"host": true, "path": true, "url": true, "": true}
	validPatternTypes := map[string]bool{"exact": true, "glob": true, "regex": true, "": true}
	for i, rule := range c.Proxy.LogSkip.Rules {
		if rule.Pattern == "" {
			return fmt.Errorf("proxy.log_skip.rules[%d].pattern cannot be empty", i)
		}
		if !validScopes[rule.Scope] {
			return fmt.Errorf("proxy.log_skip.rules[%d].scope must be 'host', 'path', or 'url', got %q", i, rule.Scope)
		}
		if !validPatternTypes[rule.Type] {
			return fmt.Errorf("proxy.log_skip.rules[%d].type must be 'exact', 'glob', or 'regex', got %q", i, rule.Type)
		}
	}

	// Validate mount rules
	validMountModes := map[string]bool{
		"hidden": true, "readonly": true, "readwrite": true,
		"overlay": true, "tmpoverlay": true, "": true,
	}
	for i, rule := range c.Sandbox.Mounts.Rules {
		if rule.Pattern == "" {
			return fmt.Errorf("sandbox.mounts.rules[%d].pattern cannot be empty", i)
		}
		if !validMountModes[rule.Mode] {
			return fmt.Errorf("sandbox.mounts.rules[%d].mode must be 'hidden', 'readonly', 'readwrite', 'overlay', or 'tmpoverlay', got %q", i, rule.Mode)
		}
	}

	// Validate port forwarding rules
	if err := c.validatePortForwarding(); err != nil {
		return err
	}

	for i, name := range c.ShellWrappers.Commands {
		if err := shellwrap.ValidateCommandName(name); err != nil {
			return fmt.Errorf("shell_wrappers.commands[%d]: %w", i, err)
		}
	}

	// Validate isolation backend
	if c.Sandbox.Isolation != "" {
		switch c.Sandbox.Isolation {
		case IsolationAuto, IsolationBwrap, IsolationDocker, IsolationKrun, IsolationSeatbelt:
			// valid
		default:
			return fmt.Errorf("invalid isolation backend %q: must be one of: auto, bwrap, docker, krun, seatbelt", c.Sandbox.Isolation)
		}
	}

	// Validate redaction config
	if err := c.validateRedaction(); err != nil {
		return err
	}

	// Validate logging receivers
	if err := c.validateLogging(); err != nil {
		return err
	}

	// Validate resource limits in both the deprecated docker-scoped section and
	// the backend-neutral one.
	deprecated := ResourcesConfig{
		Memory: c.Sandbox.Docker.Resources.Memory,
		CPUs:   c.Sandbox.Docker.Resources.CPUs,
	}
	if err := validateResources(deprecated, "sandbox.docker.resources"); err != nil {
		return err
	}
	if err := validateResources(c.Sandbox.Resources, "sandbox.resources"); err != nil {
		return err
	}

	return nil
}

// validateResources checks a resource limit block. section names the TOML block
// so the error tells the user which one to fix.
//
// The memory form is delegated to internal/cgroups rather than restated here, so
// the config layer can only accept values that package can actually translate.
// The cpu rules stay local: cgroups additionally rejects values that round to
// CPUQuota=0%, which is a systemd-scope constraint that says nothing about the
// same value under docker.
func validateResources(r ResourcesConfig, section string) error {
	if err := cgroups.ValidateMemory(r.Memory); err != nil {
		return fmt.Errorf("[%s]: %w", section, err)
	}
	if r.CPUs != "" {
		// NaN fails every comparison, so a bare v <= 0 lets "NaN" through; Inf
		// survives it too. Both would reach a backend as a nonsense quota.
		v, err := strconv.ParseFloat(r.CPUs, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return fmt.Errorf("invalid [%s] cpu limit %q: must be a positive number like '0.5', '2'", section, r.CPUs)
		}
	}
	if r.PIDs < 0 {
		return fmt.Errorf("invalid [%s] pids limit %d: must be zero (unlimited) or a positive number", section, r.PIDs)
	}
	if err := cgroups.ValidateCPUWeight(r.CPUWeight); err != nil {
		return fmt.Errorf("[%s]: %w", section, err)
	}
	return nil
}

// validatePortForwarding validates port forwarding configuration.
func (c *Config) validatePortForwarding() error {
	if c.PortForwarding.ScanInterval != "" {
		interval, err := time.ParseDuration(c.PortForwarding.ScanInterval)
		if err != nil {
			return fmt.Errorf("port_forwarding.scan_interval: invalid duration %q: %w", c.PortForwarding.ScanInterval, err)
		}
		if interval <= 0 {
			return fmt.Errorf("port_forwarding.scan_interval: must be positive, got %q", c.PortForwarding.ScanInterval)
		}
	}

	if !c.PortForwarding.IsEnabled() {
		return nil
	}

	validDirections := map[string]bool{"inbound": true, "outbound": true}
	validProtocols := map[string]bool{"tcp": true, "udp": true, "": true}

	// Track ports for duplicate detection
	// Key: "inbound-tcp-3000" for inbound host_port, "outbound-tcp-5432" for outbound sandbox_port
	inboundPorts := make(map[string]string)  // port key -> rule name
	outboundPorts := make(map[string]string) // port key -> rule name

	for i := range c.PortForwarding.Rules {
		rule := &c.PortForwarding.Rules[i]

		// Validate direction
		if !validDirections[rule.Direction] {
			return fmt.Errorf("port_forwarding.rules[%d]: direction must be 'inbound' or 'outbound', got %q", i, rule.Direction)
		}

		// Validate protocol (default to tcp)
		if rule.Protocol == "" {
			rule.Protocol = "tcp"
		}
		if !validProtocols[rule.Protocol] {
			return fmt.Errorf("port_forwarding.rules[%d]: protocol must be 'tcp' or 'udp', got %q", i, rule.Protocol)
		}

		// Validate ports
		if rule.HostPort < MinPort || rule.HostPort > MaxPort {
			return fmt.Errorf("port_forwarding.rules[%d]: host_port must be %d-%d, got %d", i, MinPort, MaxPort, rule.HostPort)
		}
		if rule.SandboxPort < MinPort || rule.SandboxPort > MaxPort {
			return fmt.Errorf("port_forwarding.rules[%d]: sandbox_port must be %d-%d, got %d", i, MinPort, MaxPort, rule.SandboxPort)
		}

		// Auto-generate name if empty
		if rule.Name == "" {
			rule.Name = fmt.Sprintf("%s-%s-%d", rule.Direction, rule.Protocol, rule.SandboxPort)
		}

		// Check for duplicates
		if rule.Direction == "inbound" {
			key := fmt.Sprintf("%s-%d", rule.Protocol, rule.HostPort)
			if existing, ok := inboundPorts[key]; ok {
				return fmt.Errorf("port forwarding conflict: inbound %s port %d used by both %q and %q",
					rule.Protocol, rule.HostPort, existing, rule.Name)
			}
			inboundPorts[key] = rule.Name
		} else {
			key := fmt.Sprintf("%s-%d", rule.Protocol, rule.SandboxPort)
			if existing, ok := outboundPorts[key]; ok {
				return fmt.Errorf("port forwarding conflict: outbound %s port %d used by both %q and %q",
					rule.Protocol, rule.SandboxPort, existing, rule.Name)
			}
			outboundPorts[key] = rule.Name
		}
	}

	return nil
}

// validateRedaction validates the proxy redaction configuration.
func (c *Config) validateRedaction() error {
	r := c.Proxy.Redaction

	validActions := map[string]bool{"block": true, "redact": true, "log": true, "": true}
	if !validActions[r.DefaultAction] {
		return fmt.Errorf("proxy.redaction: invalid default_action %q (must be block, redact, or log)", r.DefaultAction)
	}

	if r.MaxScanBytes < 0 {
		return fmt.Errorf("proxy.redaction.max_scan_bytes must be >= 0, got %d", r.MaxScanBytes)
	}

	for i, rule := range r.Rules {
		hasSource := rule.Source != nil
		hasPattern := rule.Pattern != ""

		if hasSource && hasPattern {
			return fmt.Errorf("proxy.redaction.rules[%d]: source and pattern are mutually exclusive", i)
		}
		if !hasSource && !hasPattern {
			return fmt.Errorf("proxy.redaction.rules[%d]: either source or pattern is required", i)
		}

		if hasSource {
			src := rule.Source
			if src.Value == "" && src.Env == "" && src.File == "" && src.EnvFileKey == "" && src.Command == nil {
				return fmt.Errorf("proxy.redaction.rules[%d]: source must have at least one field set", i)
			}
		}

		if hasPattern {
			if _, err := regexp.Compile(rule.Pattern); err != nil {
				return fmt.Errorf("proxy.redaction.rules[%d]: invalid regex pattern: %w", i, err)
			}
		}

		if !validActions[rule.Action] {
			return fmt.Errorf("proxy.redaction.rules[%d]: action must be 'block', 'redact', or 'log', got %q", i, rule.Action)
		}
	}

	return nil
}

// validateLogging validates the logging receivers, including OTLP header sources.
func (c *Config) validateLogging() error {
	for i, r := range c.Logging.Receivers {
		for name, src := range r.HeaderSources {
			if name == "" {
				return fmt.Errorf("logging.receivers[%d].header_sources: header name cannot be empty", i)
			}
			if src.IsZero() {
				return fmt.Errorf("logging.receivers[%d].header_sources[%q]: must set value, env, file, or command", i, name)
			}
		}
	}
	return nil
}

// validatePath checks a path for security issues like path traversal.
func validatePath(path string) error {
	// Check for path traversal attempts in original path
	// We check before cleaning because Clean() resolves ".." which hides the attempt
	if strings.Contains(path, "..") {
		return fmt.Errorf("path contains traversal sequence: %q", path)
	}

	// Clean the path
	cleaned := filepath.Clean(path)

	// Path must be absolute
	if !filepath.IsAbs(cleaned) {
		return fmt.Errorf("path must be absolute: %q", path)
	}

	return nil
}

// expandHome expands ~ to the user's home directory.
func expandHome(path string) string {
	if len(path) == 0 || path[0] != '~' {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	if len(path) == 1 {
		return home
	}
	if path[1] != '/' {
		return path
	}
	return filepath.Join(home, path[2:])
}

// GenerateDefault returns the default configuration as a TOML string
// with comments explaining each option.
//
// When editing the [sandbox] block, keep the [sandbox.environment] examples
// last: those sub-tables end the [sandbox] table, so a plain key added after
// them would land in the wrong section once a user uncomments it.
func GenerateDefault() string {
	return `# devsandbox configuration file
# Location: ~/.config/devsandbox/config.toml

# Proxy mode settings
[proxy]
# Enable proxy mode by default (can be overridden with --proxy flag)
enabled = false

# Default proxy server port
port = 8080

# MITM (Man-in-the-Middle) HTTPS interception.
# When true (default), the proxy intercepts HTTPS connections using a generated CA certificate.
# When false, HTTPS connections are tunneled through without decryption (transparent proxy).
# Disabling MITM means credential injection, content redaction, and request filtering
# will not work for HTTPS traffic - only for plain HTTP.
# mitm = true

# Key algorithm for a newly created proxy CA: "ecdsa" (default) or "rsa".
# Use "rsa" only for a tool that cannot verify ECDSA certificates. A sandbox that
# already has a CA keeps it; remove its .ca directory to generate a new one.
# ca_key_type = "ecdsa"

# Bytes of each request/response body recorded in the proxy request log
# (default: 262144). The body itself is always forwarded whole; only the
# recorded copy is bounded, and a shortened entry is marked truncated.
# Set to 0 to record no bodies at all. Maximum 2097152 (2 MiB): past that an
# entry exceeds what "devsandbox logs proxy" reads back, so it is rejected at
# startup. A project .devsandbox.toml may only lower this.
# max_log_body_bytes = 262144

# Additional environment variables set to the proxy URL when proxy is active.
# The built-in set is always applied and is the same on every backend - see
# docs/proxy.md, "Proxy Environment Variables".
# Add tool-specific proxy vars here:
# extra_env = ["CUSTOM_HTTP_PROXY", "MY_TOOL_PROXY"]

# Additional environment variables set to the CA certificate path when proxy is active.
# The built-in set is always applied - see docs/proxy.md, "CA Certificate".
# Add tool-specific CA bundle vars here:
# extra_ca_env = ["MY_TOOL_CA_BUNDLE", "CUSTOM_SSL_CERT"]

# HTTP request filtering (requires proxy mode)
# Filtering is enabled when default_action is set.
# [proxy.filter]
# Default action when no rule matches (enables filtering):
# - "block": block unmatched requests (whitelist behavior)
# - "allow": allow unmatched requests (blacklist behavior)
# - "ask": prompt user for unmatched requests
# default_action = "block"

# Timeout in seconds for ask mode (default: 30)
# ask_timeout = 30

# Cache ask mode decisions for session (default: true)
# cache_decisions = true

# Filter rules (evaluated in order, first match wins)
# Defaults: type = "glob", scope = "host"
# [[proxy.filter.rules]]
# pattern = "*.github.com"
# action = "allow"

# [[proxy.filter.rules]]
# pattern = "api.anthropic.com"
# action = "allow"

# [[proxy.filter.rules]]
# pattern = "*.tracking.io"
# action = "block"
# reason = "Tracking domain blocked"

# Log-skip rules drop matching requests from proxy logs entirely.
# Use this for noisy traffic you don't want to see in logs/proxy/requests.jsonl
# or in any configured remote log dispatcher. Skip is absolute: matched
# entries are dropped even on errors or filter blocks.
# Defaults: type = "glob", scope = "host"
# [[proxy.log_skip.rules]]
# pattern = "telemetry.example.com"

# [[proxy.log_skip.rules]]
# pattern = "*/v1/traces"
# scope = "url"
# type = "glob"

# Credential injection (requires proxy mode)
# Injects authentication tokens into outbound requests for specific domains.
# Tokens are read from host environment and never exposed to the sandbox.
# All injectors are disabled by default.

# GitHub API token injection (reads GITHUB_TOKEN or GH_TOKEN from host)
# [proxy.credentials.github]
# enabled = true
# # overwrite = true       # replace any Authorization header on api.github.com
# #                         # requests; useful when the sandbox sees a placeholder
# #                         # GH_TOKEN (e.g. to satisfy the gh CLI) while the real
# #                         # token stays on the host.
# # [proxy.credentials.github.source]
# # env = "GH_RO_TOKEN"     # read the real token from this host env var
# # command = ["fnox", "get", "GH_RO_TOKEN"]  # or run this host program at launch

# Content redaction (requires proxy mode; MITM for anything beyond plain HTTP)
# Scans outgoing request bodies, headers, and URLs for secrets.
# Only requests that reach the proxy are scanned - see docs/proxy.md#redaction-coverage.
# [proxy.redaction]
# enabled = true
# default_action = "block"  # "block", "redact", or "log"

# Largest request body the secret scan will hold while deciding
# (default: 10485760, 10 MiB). A body past this - or one that stalls for 30s -
# is blocked, not forwarded unscanned, since a scan of part of a body proves
# nothing about the rest. A project .devsandbox.toml may only lower this.
# max_scan_bytes = 10485760

# Source-based rule: detects exact secret value
# [[proxy.redaction.rules]]
# name = "api-secret"
# action = "block"
# [proxy.redaction.rules.source]
# env = "API_SECRET_KEY"     # from environment variable
# # value = "literal-secret" # OR static value
# # file = "~/.secrets/key"  # OR from file
# # env_file_key = "DB_PASS" # OR from .env file key
# # command = ["fnox", "get", "API_SECRET_KEY"]  # OR from this host program

# Pattern-based rule: detects regex matches
# [[proxy.redaction.rules]]
# name = "openai-keys"
# action = "redact"
# pattern = "sk-[a-zA-Z0-9]{32,}"

# Sandbox settings
[sandbox]
# Base directory for sandbox homes
# Defaults to ~/.local/share/devsandbox if not set
# base_path = "~/.local/share/devsandbox"

# Use embedded bwrap and pasta binaries (Linux only, default: true)
# When false, only system-installed binaries are used.
# use_embedded = true

# Hide .env files from the sandbox (default: true)
# When true, .env files are overlaid with /dev/null to prevent credential leaks.
# Scanned up to 3 directory levels below the project root, skipping node_modules,
# .git, vendor and .venv - matches outside that scope stay readable.
# Set to false if sandboxed tools need to read .env files directly.
# Can also be overridden at runtime with --no-hide-env flag.
# hide_env_files = true

# Pass host environment variables into the sandbox.
# Listed variables are copied from the host; unset variables are silently skipped.
# env_passthrough = ["MY_API_KEY", "CUSTOM_TOOL_CONFIG"]

# Control visibility of .devsandbox.toml inside the sandbox
# - "hidden" (default): config file is not visible to sandboxed processes
# - "readonly": config file is visible but read-only
# - "readwrite": config file is visible and writable
# config_visibility = "hidden"

# Set env vars inside the sandbox. Each key is a variable name; each
# sub-table is a source (value / env / file, priority: value > env > file; or
# command, which runs a host program at launch and cannot be combined).
# On conflict with env_passthrough, explicit values win.
# These sub-tables end the [sandbox] section: add plain [sandbox] keys above them.
# [sandbox.environment.GH_TOKEN]
# value = "placeholder"
#
# [sandbox.environment.PINNED_TOKEN]
# env = "HOST_VAR_NAME"   # rename on passthrough
#
# [sandbox.environment.FROM_FILE]
# file = "~/.config/devsandbox/token"
#
# [sandbox.environment.DB_PASSWORD]
# command = ["fnox", "get", "DB_PASSWORD"]   # the sandbox can read this value

# Custom mount rules - control how paths are mounted in the sandbox
# Note: Home directory paths (~/.ssh, ~/.aws, etc.) are NOT mounted by default.
# .env files in the project are hidden by default (see hide_env_files above).
#
# Use these rules to:
# - Mount additional paths from the host filesystem
# - Hide sensitive files within the project
# - Control read/write access to specific paths
#
# Modes:
# - "hidden": overlay with /dev/null (files only - directory matches are skipped with a
#   warning; no mode hides a directory, so match the files inside it instead)
# - "readonly": mount as read-only bind mount
# - "readwrite": mount as read-write bind mount
# - "overlay": mount with persistent overlayfs (writes saved to sandbox)
# - "tmpoverlay": mount with tmpfs overlay (writes discarded on exit)
#
# Patterns support glob syntax with ** for recursive matching and ~ for home.

# Example: Mount app config directory as read-only
# [[sandbox.mounts.rules]]
# pattern = "~/.config/myapp"
# mode = "readonly"

# Example: Hide secret files within the project (the directories themselves stay visible)
# [[sandbox.mounts.rules]]
# pattern = "**/secrets/**"
# mode = "hidden"

# Example: Mount cache with overlay (persistent writes)
# [[sandbox.mounts.rules]]
# pattern = "~/.cache/myapp"
# mode = "overlay"

# Docker-specific settings
# [sandbox.docker]
# Path to Dockerfile for building the sandbox image.
# Defaults to ~/.config/devsandbox/Dockerfile
# The default Dockerfile contains: FROM ghcr.io/zekker6/devsandbox:latest
# Edit it to add custom tools or configuration.
# dockerfile = "/path/to/Dockerfile"

# Seatbelt-specific settings (only used when isolation = "seatbelt").
# Each one widens the policy, so both default to false.
# [sandbox.seatbelt]
# Let the workload listen on IP ports, on every local address, and connect to
# every loopback port. In proxy mode this opens a path to host services around
# the proxy.
# allow_local_binding = false
# Let the workload use the macOS certificate trust service, which Go programs
# need to verify TLS. The service fetches revocation data outside the proxy.
# allow_trustd = false

# Sandbox resource limits. Backend-neutral: the same block applies to bwrap,
# docker and krun. Every field is optional and unset means unlimited, except on
# krun, which defaults to memory = "4g" and cpus = "2".
#
# On bwrap (the default backend on Linux) the limits are applied with a systemd
# transient scope, which needs cgroup v2 and a systemd user manager with the
# memory/cpu/pids controllers delegated to user@<uid>.service. If a configured
# limit cannot be enforced the launch is aborted with an error naming what is
# missing, rather than running unlimited - so only set these once you want that
# guarantee. pids is not enforceable on krun, which warns and skips it.
# cpu_weight is applied on bwrap only; docker and krun warn and skip it.
#
# Prefer this block over the deprecated [sandbox.docker.resources], which is
# still honored but applies to the docker and krun backends only.
# [sandbox.resources]
# Memory limit, base 1024; a bare integer means bytes.
# memory = "4g"
# CPU limit as a number of cores; "0.5" is half a core.
# cpus = "2"
# Maximum number of processes and threads.
# pids = 2048
# CPU share against your other apps while the CPU is busy (1-10000, default
# 100). Lower it to keep the desktop responsive under heavy sandbox load; it
# caps nothing on an idle host. "idle" runs the sandbox only when your other
# apps leave the CPU free (Linux 5.15 or newer).
# cpu_weight = 20

# Overlay filesystem settings (global)
[overlay]
# Default mount mode for every tool binding (per-tool mount_mode overrides it):
# - "split" (default): configs/runtime dirs get a discarded tmpfs overlay,
#   cache/data/state dirs get a persistent overlay
# - "overlay": persistent overlay for all bindings
# - "tmpoverlay": writable overlay, changes discarded when the sandbox exits
# - "readonly": read-only bind mounts, no writes at all
# - "readwrite": direct read-write bind mounts to the host (no isolation)
# default = "split"

# Tool-specific configuration
# Each tool can have its own section under [tools.<name>]

# Git access settings
[tools.git]
# Git access mode:
# - "readonly" (default): .git mounted read-only (no commits), no credentials
# - "readwrite": full git access with credentials, SSH keys, GPG keys
# - "disabled": no git config, but .git writable (commits need --author)
mode = "readonly"

# Mise tool manager settings
[tools.mise]
# Mount mode for the mise directories, overriding [overlay] default.
# Accepts the same values as overlay.default plus "disabled" to skip mise entirely.
# mount_mode = "split"

# Ignore the host's global mise config (~/.config/mise/config.toml) in the sandbox.
# When true, the global tool list is not resolved at startup - useful when it pins
# "@latest" versions that stall on a proxied or egress-locked sandbox.
# The project's .mise.toml and ~/.config/mise/settings.toml still apply.
ignore_global_config = false

# XDG Desktop Portal settings (Linux only)
# Provides desktop notifications for sandboxed apps via xdg-desktop-portal.
# Requires: xdg-dbus-proxy, xdg-desktop-portal + a backend
# [tools.portal]
# notifications = true    # Allow sending desktop notifications

# Remote logging configuration
# Proxy logs can be forwarded to remote destinations
[logging]

# Audit-grade filter decision logging.
# When false (default), only block/ask decisions emit proxy.filter.decision events.
# When true, every filter decision (including allow) emits an event - high volume,
# only enable for short audit windows.
# log_filter_decisions = false

# Custom attributes added to all log entries
# [logging.attributes]
# environment = "development"
# host = "myhost"

# Example: Local syslog
# [[logging.receivers]]
# type = "syslog"
# facility = "local0"
# tag = "devsandbox"

# Example: Remote syslog server
# [[logging.receivers]]
# type = "syslog-remote"
# address = "logs.example.com:514"
# protocol = "udp"  # or "tcp"
# facility = "local0"
# tag = "devsandbox"

# Example: OpenTelemetry collector (HTTP)
# [[logging.receivers]]
# type = "otlp"
# endpoint = "http://localhost:4318/v1/logs"
# protocol = "http"  # default
# # Static headers - values stored verbatim in the config file.
# # Use this for non-secret metadata only.
# headers = { "X-Team" = "platform" }
# # Header sources - resolved at runtime from env vars, files, or literals.
# # Use this for auth tokens to keep secrets out of the config file.
# # The host env var must be set; resolving to an empty string is an error.
# # [logging.receivers.header_sources.Authorization]
# # env = "OTLP_AUTH_TOKEN"  # reads $OTLP_AUTH_TOKEN, e.g. "Bearer …"
# # [logging.receivers.header_sources."X-API-Key"]
# # file = "~/.config/devsandbox/otlp-key"  # reads file, trims whitespace
# # command = ["fnox", "get", "OTLP_KEY"]     # or runs this host program at launch
# batch_size = 100
# flush_interval = "5s"

# Example: OpenTelemetry collector (gRPC)
# [[logging.receivers]]
# type = "otlp"
# endpoint = "localhost:4317"
# protocol = "grpc"
# insecure = true  # disable TLS for local testing
# batch_size = 100
# flush_interval = "5s"

# Port forwarding (requires network isolation)
# Forward TCP/UDP ports between host and sandbox.
# Requires proxy mode or pasta for network isolation.
#
# [port_forwarding]
# enabled = true
#
# Inbound: host can connect to services inside sandbox
# [[port_forwarding.rules]]
# name = "devserver"
# direction = "inbound"
# protocol = "tcp"  # or "udp", defaults to "tcp"
# host_port = 3000
# sandbox_port = 3000
#
# Outbound: sandbox can connect to host services
# [[port_forwarding.rules]]
# name = "database"
# direction = "outbound"
# host_port = 5432
# sandbox_port = 5432

# Shell command wrappers
# Commands listed here run inside devsandbox when typed in a host shell that
# evaluates "devsandbox shell-wrappers activate". Nothing is wrapped by default.
# Lists from this file, matching includes, and a trusted .devsandbox.toml are
# combined. "<name>-no-ds" or "command <name>" still runs the host command.
#
# [shell_wrappers]
# commands = ["npm", "bun", "node"]
`
}

// LoadOptions configures the config loading behavior.
type LoadOptions struct {
	// TrustStore is used for local config trust verification.
	// If nil, local configs are skipped.
	TrustStore *TrustStore

	// SkipLocalConfig disables loading .devsandbox.toml even if trusted.
	SkipLocalConfig bool

	// OnLocalConfigPrompt is called when a local config needs trust approval.
	// If nil, PromptTrustStdio is used.
	// Return true to trust, false to skip.
	OnLocalConfigPrompt func(projectDir, content string, changed bool) (bool, error)
}

// LocalConfigFile is the name of the local config file.
const LocalConfigFile = ".devsandbox.toml"

// LoadConfig loads the full configuration for the current working directory.
// It loads the trust store and config together, reducing boilerplate.
// Returns the config, trust store, and the resolved project directory.
func LoadConfig() (*Config, *TrustStore, string, error) {
	return LoadConfigWithOptions(nil)
}

// LoadConfigWithOptions is like LoadConfig but accepts explicit load options
// (e.g., to skip local .devsandbox.toml loading for scratchpad sessions).
// A nil opts argument is equivalent to calling LoadConfig.
func LoadConfigWithOptions(opts *LoadOptions) (*Config, *TrustStore, string, error) {
	projectDir, err := os.Getwd()
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed to get current directory: %w", err)
	}

	trustStore, err := LoadTrustStore(TrustStorePath())
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed to load trust store: %w", err)
	}

	merged := &LoadOptions{TrustStore: trustStore}
	if opts != nil {
		merged.SkipLocalConfig = opts.SkipLocalConfig
		merged.OnLocalConfigPrompt = opts.OnLocalConfigPrompt
		// TrustStore from caller takes precedence if provided.
		if opts.TrustStore != nil {
			merged.TrustStore = opts.TrustStore
		}
	}

	cfg, err := LoadWithProjectDir(ConfigPath(), projectDir, merged)
	if err != nil {
		return nil, nil, "", fmt.Errorf("failed to load config: %w", err)
	}

	return cfg, trustStore, projectDir, nil
}

// LoadWithProjectDir loads configuration with project-specific overrides.
// It loads: global config -> matching includes -> local .devsandbox.toml (if trusted)
func LoadWithProjectDir(globalPath, projectDir string, opts *LoadOptions) (*Config, error) {
	if opts == nil {
		opts = &LoadOptions{}
	}

	cfg, err := LoadFrom(globalPath)
	if err != nil {
		return nil, err
	}

	if len(cfg.Include) > 0 {
		cfg, err = applyIncludes(cfg, projectDir)
		if err != nil {
			return nil, err
		}
	}

	if !opts.SkipLocalConfig {
		localCfg, err := loadLocalConfig(projectDir, opts)
		if err != nil {
			return nil, err
		}
		if localCfg != nil {
			cfg = mergeProjectConfig(cfg, localCfg)
		}
	}

	// Warn once on the merged result. Warning per file would fire twice for a
	// user with both a global and a project config.
	warnDeprecatedDockerResources(cfg)
	return cfg, nil
}

// deprecatedDockerResourcesWarned keeps the deprecation notice to one per
// process. A single command can load the config more than once - devsandbox
// doctor does, once for the run itself and once for the config file check - and
// repeating the same warning makes it read like two distinct problems.
var deprecatedDockerResourcesWarned sync.Once

// warnDeprecatedDockerResources warns when the deprecated docker-scoped resource
// section is in use. Call it on the fully merged config.
func warnDeprecatedDockerResources(cfg *Config) {
	if cfg.Sandbox.Docker.Resources.Memory == "" && cfg.Sandbox.Docker.Resources.CPUs == "" {
		return
	}
	deprecatedDockerResourcesWarned.Do(func() {
		notice.Warn("[sandbox.docker.resources] is deprecated and is honored by the docker and krun " +
			"backends only; move it to [sandbox.resources], which every backend including bwrap applies")
	})
}

// applyIncludes processes matching include files and merges them into cfg.
//
// sandbox.base_path is pinned to the global config's value across the merge.
// An include is selected by the working directory, so letting one set the base
// makes it a per-directory setting - and the host-level commands built on it
// are not run from the project directory. `sandboxes list` and `sandboxes
// prune` would then judge the host against whichever base the directory they
// happen to be run from selects, and prune finds an orphaned shared temp
// directory by elimination against the sandboxes under that base. Those
// directories live under the home rather than under the base, so a sandbox the
// wrong base hides could have its live $TMPDIR reclaimed as an orphan. Same
// reasoning as mergeProjectConfig's pin, for the same key.
func applyIncludes(cfg *Config, projectDir string) (*Config, error) {
	matching, err := getMatchingIncludes(cfg.Include, projectDir)
	if err != nil {
		return nil, fmt.Errorf("invalid include configuration: %w", err)
	}
	globalBase := cfg.Sandbox.BasePath
	for _, inc := range matching {
		includePath := expandHome(inc.Path)
		includeCfg, err := loadIncludeFile(includePath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				notice.Warn("include file %s not found, skipping", includePath)
				continue
			}
			return nil, fmt.Errorf("failed to load include %s: %w", includePath, err)
		}
		if includeCfg.Sandbox.BasePath != "" && includeCfg.Sandbox.BasePath != globalBase {
			notice.Warn("sandbox.base_path in %s is ignored; it is a host-level setting, "+
				"read from %s only", includePath, ConfigPath())
		}
		cfg = mergeConfigs(cfg, includeCfg)
		cfg.Sandbox.BasePath = globalBase
	}
	return cfg, nil
}

// loadIncludeFile loads a config file for inclusion.
// Returns error if file doesn't exist or has parse errors.
func loadIncludeFile(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, fmt.Errorf("file not found: %w", err)
	}
	if err != nil {
		return nil, err
	}

	cfg := &Config{}
	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse error: %w", err)
	}
	reportUnknownKeys(path, data)

	// Validate included config
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("validation error: %w", err)
	}

	// Warn if include file has nested includes
	if len(cfg.Include) > 0 {
		notice.Warn("nested includes in %s are ignored", path)
		cfg.Include = nil
	}

	return cfg, nil
}

// loadLocalConfig loads and validates the local .devsandbox.toml file.
func loadLocalConfig(projectDir string, opts *LoadOptions) (*Config, error) {
	localPath := filepath.Join(projectDir, LocalConfigFile)

	data, err := readLocalConfigFile(localPath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read local config: %w", err)
	}

	if opts.TrustStore == nil {
		return nil, fmt.Errorf("TrustStore is required to load local config")
	}

	// The trust prompt must show what devsandbox will actually apply, so it is
	// rendered from the recognized keys alone - anything else in the file is
	// dropped from the display and reported separately.
	tree, unknown, err := pruneUnknownKeys(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse local config: %w", err)
	}

	display, err := renderTOML(tree)
	if err != nil {
		return nil, fmt.Errorf("failed to render local config for approval: %w", err)
	}

	hash := hashBytes(data)
	if err := ensureTrusted(projectDir, hash, display, opts); err != nil {
		if errors.Is(err, errConfigNotTrusted) {
			return nil, nil // Skip untrusted config
		}
		return nil, err
	}

	// Reported only once the file is applied. A declined config is skipped
	// whole, so naming the keys it would have ignored describes nothing that
	// happened - and the warning would still have to be confirmed at launch.
	warnUnknownKeys(localPath, unknown)

	cfg := &Config{}
	if err := toml.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("failed to parse local config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid local config: %w", err)
	}

	if len(cfg.Include) > 0 {
		notice.Warn("includes in local config are ignored")
		cfg.Include = nil
	}

	return cfg, nil
}

// maxLocalConfigBytes bounds how much of a project config is read.
const maxLocalConfigBytes = 1 << 20

// readLocalConfigFile reads a project config, refusing anything that is not a
// regular file after symlinks are followed and anything over
// maxLocalConfigBytes.
//
// The project directory is writable from inside the sandbox, and shell wrapper
// activation reads this file unattended at every host shell start. A FIFO would
// block the open until a writer appeared, and a link to /dev/tty or /dev/stdin
// would consume the line herdr types into a restored pane - neither fails, so
// the fallback that keeps a broken project file from costing the shell its
// wrappers would never run. O_NONBLOCK keeps the open from waiting, and the
// check runs on the opened descriptor so a swap after it cannot change what is
// read.
func readLocalConfigFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		if isNullDevice(fi) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxLocalConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxLocalConfigBytes {
		return nil, fmt.Errorf("%s exceeds the %d-byte limit", path, maxLocalConfigBytes)
	}
	return data, nil
}

// isNullDevice reports whether fi is the null device. The default
// config_visibility binds /dev/null over the project config inside the sandbox,
// so that file is hidden rather than refused - refusing it would fail every
// config load a nested devsandbox command makes. Pointing the file at
// /dev/null grants nothing deleting it would not. The device number is compared
// instead of the inode, because the sandbox's /dev is its own mount.
func isNullDevice(fi os.FileInfo) bool {
	if fi.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	if err != nil {
		return false
	}
	got, ok := fi.Sys().(*syscall.Stat_t)
	want, nullOK := null.Sys().(*syscall.Stat_t)
	return ok && nullOK && got.Rdev == want.Rdev
}

// ensureTrusted verifies trust for a local config, prompting if needed.
// Returns nil if trusted/approved, error if denied or prompt failed.
// display holds the recognized configuration shown for approval; trust is
// still recorded against the hash of the whole file.
func ensureTrusted(projectDir, hash, display string, opts *LoadOptions) error {
	existing := opts.TrustStore.GetTrusted(projectDir)
	if existing != nil && existing.Hash == hash {
		return nil // Already trusted
	}

	promptFn := opts.OnLocalConfigPrompt
	if promptFn == nil {
		promptFn = PromptTrustStdio
	}

	changed := existing != nil // Has entry but hash differs
	approved, err := promptFn(projectDir, display, changed)
	if err != nil {
		return fmt.Errorf("trust prompt failed: %w", err)
	}
	if !approved {
		notice.Info("Skipping local config (not trusted)")
		return errConfigNotTrusted
	}

	opts.TrustStore.AddTrust(projectDir, hash)
	if err := opts.TrustStore.Save(); err != nil {
		return fmt.Errorf("failed to save trust approval: %w (trust not persisted, you will be prompted again)", err)
	}
	return nil
}

// errConfigNotTrusted is a sentinel error for untrusted configs that should be skipped.
var errConfigNotTrusted = fmt.Errorf("config not trusted")

// hashBytes computes SHA256 hash of data.
func hashBytes(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}
