// Package seatbelt generates deny-by-default macOS sandbox profiles.
// Callers must resolve filesystem aliases before constructing a Policy: the
// generator validates path spelling but does not inspect the host filesystem.
package seatbelt

import (
	"context"
	"fmt"
	"os"
	"path"
	"runtime"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Executable is the system-provided Seatbelt launcher. Never resolve it via PATH.
const Executable = "/usr/bin/sandbox-exec"

// Available reports whether the native macOS launcher is installed.
func Available() error {
	if runtime.GOOS != "darwin" {
		return fmt.Errorf("seatbelt is only supported on macOS")
	}
	info, err := os.Stat(Executable)
	if err != nil {
		return fmt.Errorf("seatbelt launcher %s: %w", Executable, err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return fmt.Errorf("seatbelt launcher %s is not an executable regular file", Executable)
	}
	return nil
}

// Check compiles and applies profile to /usr/bin/true, without inheriting host
// environment variables or working directory. It never falls back to an
// unsandboxed execution. Successful compilation is not an enforcement test.
func Check(ctx context.Context, profile string) error {
	if err := Available(); err != nil {
		return err
	}
	cmd := checkCommand(ctx, profile)
	stderr := boundedOutput{limit: 4096}
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("seatbelt profile check: %w", ctx.Err())
		}
		return fmt.Errorf("seatbelt profile check failed: %w; stderr: %s", err, stderr.String())
	}
	return nil
}

// Policy describes the filesystem and networking available to a workload.
// Paths must be clean, absolute POSIX paths. ReadOnly paths remain read-only
// even beneath Writable paths. Ancestors of ReadOnly and Writable paths allow
// metadata queries, not directory listings or file contents. DenyRead also
// forbids writing, and all denials override grants. Writable roots,
// UnixSocketRoots, ReadOnly paths, and denied
// paths cannot be moved by renaming an ancestor. Network permits outbound IP
// connections and name lookups through mDNSResponder.
// A nonzero ProxyPort restricts them to IPv4 TCP on that localhost port and
// removes the name lookups, which would otherwise go around the proxy.
// UnixSocketRoots permits Unix socket bind, connect, and inbound operations only
// beneath the supplied private directories, independently of Network. Callers
// must supply canonical private roots, never host socket directories. Filesystem
// access still requires ReadOnly or Writable grants.
//
// LocalBinding and Trustd widen the policy and are off unless the caller sets
// them. LocalBinding permits listening on loopback ports and connecting to
// every loopback port, with or without ProxyPort. Seatbelt's "localhost" also
// matches the any-address, so it does not keep a listener off other interfaces.
// Trustd permits the certificate trust service, which fetches revocation data
// for the workload outside the proxy.
//
// DenialTag is appended to the system log line of each default denial, so one
// sandbox's denials can be told apart. It takes letters, digits, '.', '_' and '-'.
//
// A profile does not revoke already-open descriptors. The launcher must close
// unwanted descriptors and sanitize its environment before starting a workload.
// ReadOnly does not protect executable content beneath a Writable directory
// unless that content is itself listed as ReadOnly or DenyWrite.
type Policy struct {
	ReadOnly        []string
	Writable        []string
	DenyRead        []string
	DenyWrite       []string
	UnixSocketRoots []string
	DenialTag       string
	ProxyPort       int
	Network         bool
	LocalBinding    bool
	Trustd          bool
	HideEnvFiles    bool
	ProtectConfig   bool
	ConfigHidden    bool
}

// Profile renders a self-contained SBPL profile without reading host state.
func (p Policy) Profile() (string, error) {
	if p.ProxyPort < 0 || p.ProxyPort > 65535 {
		return "", fmt.Errorf("seatbelt proxy port must be between 0 and 65535: %d", p.ProxyPort)
	}
	if p.ProxyPort != 0 && !p.Network {
		return "", fmt.Errorf("seatbelt proxy port requires network access")
	}
	if p.LocalBinding && !p.Network {
		return "", fmt.Errorf("seatbelt local binding requires network access")
	}
	// The tag goes into an SBPL string and into the log predicate the user types.
	if strings.ContainsFunc(p.DenialTag, func(r rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-", r)
	}) {
		return "", fmt.Errorf("seatbelt denial tag %q: only letters, digits, '.', '_' and '-' are allowed", p.DenialTag)
	}
	for _, list := range []struct {
		name  string
		paths []string
	}{
		{"read-only", p.ReadOnly}, {"writable", p.Writable},
		{"deny-read", p.DenyRead}, {"deny-write", p.DenyWrite},
		{"unix-socket", p.UnixSocketRoots},
	} {
		for _, name := range list.paths {
			if err := validatePath(name); err != nil {
				return "", fmt.Errorf("seatbelt %s path %q: %w", list.name, name, err)
			}
		}
	}

	var b strings.Builder
	b.WriteString("(version 1)\n")
	if p.DenialTag == "" {
		b.WriteString("(deny default)\n")
	} else {
		fmt.Fprintf(&b, "(deny default (with message %s))\n", sbplString(p.DenialTag))
	}
	b.WriteString(baseProfile)
	var readableParents []string
	for _, name := range p.ReadOnly {
		pathRule(&b, "allow", "file-read*", "subpath", name)
		readableParents = append(readableParents, path.Dir(name))
	}
	for _, name := range p.Writable {
		pathRule(&b, "allow", "file-read* file-write*", "subpath", name)
		readableParents = append(readableParents, path.Dir(name))
	}
	// Git canonicalizes absolute paths by inspecting each ancestor. Subtree
	// grants do not authorize those queries outside the granted root.
	ancestorRules(&b, "allow", "file-read-metadata", readableParents)
	// A name lookup with the proxy on would tell a resolver the host name
	// directly. Proxy clients send the name to the proxy instead.
	nameLookups := p.Network && p.ProxyPort == 0
	if len(p.UnixSocketRoots) > 0 || nameLookups {
		// socket() has no path to filter. Bind/connect/accept remain confined
		// to explicit Unix paths; none of these rules grants IP listening.
		b.WriteString("(allow system-socket (socket-domain AF_UNIX))\n")
	}
	for _, name := range p.UnixSocketRoots {
		fmt.Fprintf(&b, "(allow network-bind network-inbound (local unix-socket (subpath %s)))\n", sbplString(name))
		fmt.Fprintf(&b, "(allow network-outbound (remote unix-socket (subpath %s)))\n", sbplString(name))
	}
	if p.Network {
		if p.ProxyPort != 0 {
			// Not ::1: another process can hold the same port there. A client on
			// a dual-stack socket reaches 127.0.0.1 as ::ffff:127.0.0.1, which
			// "localhost" does not match, so a JVM needs java.net.preferIPv4Stack.
			remote := fmt.Sprintf("localhost:%d", p.ProxyPort)
			fmt.Fprintf(&b, "(allow network-outbound (require-all (socket-domain AF_INET) (remote tcp %s)))\n", sbplString(remote))
		} else {
			b.WriteString("(allow network-outbound (remote ip \"*:*\"))\n")
			// getaddrinfo talks to mDNSResponder over this socket, not over IP.
			b.WriteString("(allow network-outbound (literal \"/private/var/run/mDNSResponder\") (literal \"/var/run/mDNSResponder\"))\n")
		}
	}
	if p.LocalBinding {
		b.WriteString("(allow network-bind network-inbound (local ip \"localhost:*\"))\n")
		b.WriteString("(allow network-outbound (remote ip \"localhost:*\"))\n")
	}
	if p.Trustd {
		b.WriteString("(allow mach-lookup (global-name \"com.apple.trustd.agent\"))\n")
	}

	// Concrete-operation rules take precedence over operation-class rules in
	// SBPL, regardless of order. Read denials must explicitly counter the
	// file-read-metadata grants above; file-read* alone does not suffice.
	const denyReadOperations = "file-read* file-read-metadata file-write*"

	// Explicit denials come last, including ancestor unlink rules. Protecting
	// only the named entry leaves it movable through a writable parent.
	// A writable root is persistent sandbox state, not a replaceable entry.
	ancestors := append([]string(nil), p.Writable...)
	ancestors = append(ancestors, p.UnixSocketRoots...)
	for _, list := range []struct {
		operations string
		paths      []string
	}{
		{"file-write*", p.ReadOnly},
		{denyReadOperations, p.DenyRead},
		{"file-write*", p.DenyWrite},
	} {
		for _, name := range list.paths {
			pathRule(&b, "deny", list.operations, "subpath", name)
			ancestors = append(ancestors, path.Dir(name))
		}
	}
	ancestorRules(&b, "deny", "file-write-unlink", ancestors)
	if p.HideEnvFiles {
		fmt.Fprintf(&b, "(deny %s (regex #\"(^|/)[.][eE][nN][vV]([.][^/]*)?(/|$)\"))\n", denyReadOperations)
	}
	if p.ProtectConfig || p.ConfigHidden {
		operations := "file-write*"
		if p.ConfigHidden {
			operations = denyReadOperations
		}
		fmt.Fprintf(&b, "(deny %s (regex #\"(^|/)[.][dD][eE][vV][sS][aA][nN][dD][bB][oO][xX][.][tT][oO][mM][lL](/|$)\"))\n", operations)
	}
	b.WriteString(finalDenials)
	return b.String(), nil
}

// These stay last. For one operation the last matching rule decides, and each
// of these narrows a grant above it.
//
// F_MAKECOMPRESSED (80) and F_TRANSFEREXTENTS (110) change a file through a
// read-only descriptor, and (deny default) does not cover system-fcntl.
//
// TIOCSTI (0x80017472) queues input on a terminal. The workload holds the host
// terminal as its controlling terminal, so the host shell would run that input
// after the workload exits. The number is spelled out because not every macOS
// release defines the symbol in SBPL.
const finalDenials = `(deny system-fcntl (fcntl-command 80 110))
(deny file-ioctl (ioctl-command 2147578994))
`

func validatePath(name string) error {
	if !utf8.ValidString(name) {
		return fmt.Errorf("invalid UTF-8")
	}
	if !path.IsAbs(name) || path.Clean(name) != name {
		return fmt.Errorf("must be an absolute, clean POSIX path")
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return fmt.Errorf("control characters are not allowed")
		}
	}
	return nil
}

// SBPL strings need only quote and backslash escaping here: validatePath has
// already rejected control characters. Go's \x and \u escapes are not Scheme.
func sbplString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func pathRule(b *strings.Builder, action, operations, filter, name string) {
	fmt.Fprintf(b, "(%s %s (%s %s))\n", action, operations, filter, sbplString(name))
}

// Include each starting path and its ancestors, emitting shared ancestors once.
func ancestorRules(b *strings.Builder, action, operations string, roots []string) {
	ancestors := make(map[string]struct{})
	for _, name := range roots {
		for {
			if _, exists := ancestors[name]; exists {
				break
			}
			ancestors[name] = struct{}{}
			if name == "/" {
				break
			}
			name = path.Dir(name)
		}
	}
	parents := make([]string, 0, len(ancestors))
	for name := range ancestors {
		parents = append(parents, name)
	}
	sort.Strings(parents)
	for _, name := range parents {
		pathRule(b, action, operations, "literal", name)
	}
}

// No home, temporary directory, volume, keychain, or broad /private/var access
// belongs in this baseline, and one Mach service only: the user and group
// lookup. Runtime/tool files outside these system roots must be supplied
// explicitly by the caller.
const baseProfile = `(allow process-exec)
(allow process-fork)
(allow signal (target same-sandbox))
(allow process-info* (target same-sandbox))
; (deny default) does not cover process-info-pidinfo, and pidinfo is enough to
; read the arguments and environment of a host process through kern.procargs2.
(deny process-info-pidinfo)
(allow process-info-pidinfo (target same-sandbox))
; getpwuid and getgrgid ask opendirectoryd. This service answers user and group
; lookups only; Libinfo sends no host lookup through it.
(allow mach-lookup (global-name "com.apple.system.opendirectoryd.libinfo"))
; Named semaphores, which Python multiprocessing needs for its locks.
(allow ipc-posix-sem)
(allow sysctl-read
  (sysctl-name "hw.activecpu")
  (sysctl-name "hw.byteorder")
  (sysctl-name "hw.cachelinesize")
  (sysctl-name "hw.cpufamily")
  (sysctl-name "hw.cputype")
  (sysctl-name "hw.cpusubtype")
  (sysctl-name "hw.logicalcpu")
  (sysctl-name "hw.logicalcpu_max")
  (sysctl-name "hw.machine")
  (sysctl-name "hw.memsize")
  (sysctl-name "hw.ncpu")
  (sysctl-name "hw.pagesize")
  ; libc getpagesize/sysconf uses numeric HW_PAGESIZE, named pagesize_compat.
  (sysctl-name "hw.pagesize_compat")
  (sysctl-name "hw.physicalcpu")
  (sysctl-name "hw.physicalcpu_max")
  (sysctl-name-prefix "hw.optional.arm.")
  (sysctl-name-prefix "hw.optional.armv8_")
  (sysctl-name "kern.argmax")
  (sysctl-name "kern.osrelease")
  (sysctl-name "kern.ostype")
  (sysctl-name "kern.osversion")
  (sysctl-name "kern.version")
  (sysctl-name "kern.maxfilesperproc")
  (sysctl-name "kern.usrstack64"))
; dyld/libignition needs root-directory reads during startup, not recursive access.
(allow file-read* (literal "/"))
; System sh and developer-tool launchers consult these host-owned selectors.
(allow file-read* (literal "/var/select/sh"))
(allow file-read* (literal "/private/var/select/sh"))
; An absent developer selector must return ENOENT so the launcher can fall back.
(allow file-read* file-test-existence (literal "/var/select/developer_dir"))
(allow file-read* file-test-existence (literal "/private/var/select/developer_dir"))
(allow file-read*
  (subpath "/System")
  (subpath "/usr")
  (subpath "/bin")
  (subpath "/sbin")
  (subpath "/Library/Apple")
  (subpath "/Library/Developer")
  (subpath "/Library/Frameworks")
  (subpath "/Applications/Xcode.app")
  (subpath "/opt/homebrew")
  (subpath "/nix/store")
  (subpath "/nix/var/nix/profiles")
  (subpath "/private/etc/ssl")
  (literal "/private/etc/passwd")
  (literal "/private/etc/group")
  (literal "/private/etc/hosts")
  (literal "/private/etc/resolv.conf")
  (literal "/private/etc/localtime")
  (literal "/private/etc/protocols")
  (literal "/private/etc/services")
  (subpath "/private/var/db/dyld")
  (subpath "/private/var/db/timezone"))
(allow file-read* file-write-data file-ioctl
  (require-all
    (require-any
      (literal "/dev/null")
      (literal "/dev/zero")
      (literal "/dev/random")
      (literal "/dev/urandom")
      (literal "/dev/tty"))
    (vnode-type CHARACTER-DEVICE)))
(allow file-read* file-write-data
  (literal "/dev/stdin")
  (literal "/dev/stdout")
  (literal "/dev/stderr")
  ; Opening /dev/fd/N duplicates a descriptor the process already holds. A
  ; shell needs the numbers above 2 for process substitution.
  (subpath "/dev/fd"))
(allow pseudo-tty)
(allow file-read* file-write* file-ioctl (literal "/dev/ptmx"))
(allow file-read* file-write*
  (require-all
    (regex #"^/dev/ttys[0-9]+$")
    (extension "com.apple.sandbox.pty")))
(allow file-ioctl (regex #"^/dev/ttys[0-9]+$"))
`
