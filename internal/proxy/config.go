package proxy

import (
	"net"
	"os"
	"path/filepath"
	"strconv"

	"devsandbox/internal/config"
	"devsandbox/internal/logging"
)

const (
	// DefaultBindAddress is used for bwrap mode (localhost only).
	DefaultBindAddress = "127.0.0.1"
	// DockerBridgeInterface is the default Docker bridge network interface.
	DockerBridgeInterface = "docker0"
)

const (
	DefaultProxyPort   = 8080 // Standard proxy port, matches config.toml default
	MaxPortRetries     = 50   // Number of ports to try if default is busy
	CADirName          = ".ca"
	CACertFile         = "ca.crt"
	CAKeyFile          = "ca.key"
	LogBaseDirName     = "logs"
	ProxyLogDirName    = "proxy"
	InternalLogDirName = "internal"
)

type Config struct {
	Enabled bool
	MITM    bool // When false, CONNECT requests are tunneled without TLS interception. Default: true.
	// CAKeyType is config.CAKeyTypeECDSA or config.CAKeyTypeRSA for a CA this
	// launch creates; empty means ECDSA. An existing CA is kept whatever its
	// type, and an explicit value it does not match is reported as not applied.
	CAKeyType string
	// AuthToken is the per-session credential every client must present as
	// Proxy-Authorization: Basic base64(proxyenv.AuthUser + ":" + AuthToken).
	// The listener is reachable by every local process - other users, a
	// sandbox that shares the host network namespace, a container that can
	// reach the gateway - and the proxy injects credentials into what it
	// forwards, so without this the injected tokens were usable by any of
	// them. NewServer refuses an empty token; there is no opt-out, for the
	// same reason the egress lockdown has none. Generate it with NewAuthToken.
	AuthToken      string
	Port           int
	BindAddress    string // IP to bind to (default "127.0.0.1"). For Docker, use DockerBridgeIP().
	SandboxBase    string // Root directory for this sandbox instance
	CADir          string
	CACertPath     string
	CAKeyPath      string
	LogDir         string // logs/proxy - for proxy request logs
	InternalLogDir string // logs/internal - for internal error logs

	// LogReceivers is the list of remote log receiver configurations.
	LogReceivers []config.ReceiverConfig

	// LogAttributes are custom attributes added to all log entries.
	LogAttributes map[string]string

	// LogFilterDecisions, when true, emits proxy.filter.decision audit events
	// for every filter match (allow/deny/ask). When false (default), only
	// deny and ask decisions emit events.
	LogFilterDecisions bool

	// Filter contains HTTP request filtering configuration.
	Filter *FilterConfig

	// LogSkip contains rules for suppressing request log entries.
	// Matched entries are dropped from both the local jsonl file and remote
	// dispatchers. nil/empty → no entries are skipped.
	LogSkip *LogSkipConfig

	// CredentialInjectors add authentication to requests for specific domains.
	// Built by BuildCredentialInjectors() from [proxy.credentials] config.
	// If nil/empty, no credential injection is performed.
	CredentialInjectors []CredentialInjector

	// Dispatcher is an optional shared log dispatcher for remote forwarding.
	// If set, the server uses it instead of creating its own from LogReceivers.
	Dispatcher *logging.Dispatcher

	// Redaction contains content redaction configuration.
	Redaction *RedactionConfig

	// ProjectDir is the project directory for resolving .env files.
	ProjectDir string

	// AskSession names this launch to ask-mode clients.
	AskSession AskSession

	// MaxLogBodyBytes bounds how many bytes of a request or response body the
	// request logger records. nil → config.DefaultMaxLogBodyBytes, 0 → no
	// bodies. Read through GetMaxLogBodyBytes.
	MaxLogBodyBytes *int
}

// GetMaxLogBodyBytes returns the request-log body capture limit, defaulting to
// config.DefaultMaxLogBodyBytes when unset. An explicit 0 is honored: it means
// record no bodies, not "fall back to the default".
func (c *Config) GetMaxLogBodyBytes() int {
	if c == nil || c.MaxLogBodyBytes == nil {
		return config.DefaultMaxLogBodyBytes
	}
	return max(*c.MaxLogBodyBytes, 0)
}

func NewConfig(sandboxBase string, port int) *Config {
	caDir := filepath.Join(sandboxBase, CADirName)
	logBase := filepath.Join(sandboxBase, LogBaseDirName)
	return &Config{
		Enabled:        true,
		MITM:           true,
		Port:           port,
		SandboxBase:    sandboxBase,
		CADir:          caDir,
		CACertPath:     filepath.Join(caDir, CACertFile),
		CAKeyPath:      filepath.Join(caDir, CAKeyFile),
		LogDir:         filepath.Join(logBase, ProxyLogDirName),
		InternalLogDir: filepath.Join(logBase, InternalLogDirName),
	}
}

// AskSocketDir returns the directory for the ask mode sockets.
func AskSocketDir(sandboxBase string) string {
	return filepath.Join(sandboxBase, LogBaseDirName, ProxyLogDirName, ".ask")
}

// AskSessionSocketPath returns the ask socket of the launch whose devsandbox
// pid is pid.
func AskSessionSocketPath(sandboxBase string, pid int) string {
	return filepath.Join(AskSocketDir(sandboxBase), strconv.Itoa(pid)+".sock")
}

// LegacyAskSocketPath returns the one per-project socket a build before the
// per-session sockets used. Nothing in this build listens there; a session of
// such a build can still hold it.
func LegacyAskSocketPath(sandboxBase string) string {
	return filepath.Join(AskSocketDir(sandboxBase), "ask.sock")
}

func (c *Config) EnsureCADir() error {
	return os.MkdirAll(c.CADir, 0o700)
}

func (c *Config) CAExists() bool {
	_, certErr := os.Stat(c.CACertPath)
	_, keyErr := os.Stat(c.CAKeyPath)
	return certErr == nil && keyErr == nil
}

// GetBindAddress returns the bind address, defaulting to 127.0.0.1.
func (c *Config) GetBindAddress() string {
	if c.BindAddress != "" {
		return c.BindAddress
	}
	return DefaultBindAddress
}

// DockerBridgeIP returns the IP address of the Docker bridge interface (docker0).
// This is used when running in Docker mode so containers can reach the proxy.
// Returns empty string if the interface doesn't exist or has no IP.
func DockerBridgeIP() string {
	iface, err := net.InterfaceByName(DockerBridgeInterface)
	if err != nil {
		return ""
	}

	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}

	for _, addr := range addrs {
		if ipNet, ok := addr.(*net.IPNet); ok {
			if ipv4 := ipNet.IP.To4(); ipv4 != nil {
				return ipv4.String()
			}
		}
	}

	return ""
}
