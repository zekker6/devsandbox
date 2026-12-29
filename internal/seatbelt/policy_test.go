package seatbelt

import (
	"context"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func mustProfile(t *testing.T, p Policy) string {
	t.Helper()
	profile, err := p.Profile()
	if err != nil {
		t.Fatal(err)
	}
	return profile
}

func TestProfileRejectsUnsafePaths(t *testing.T) {
	paths := []string{"", "relative", "./file", "/a/../b", "/a/./b", "/a//b", "//a", "/a/", "/a\x00b", "/a\nb", "/a\rb", "/a\tb", "/a\x7fb", "/a\u009bb", "/a\u202eb", "/a\xff"}
	for _, name := range paths {
		t.Run(name, func(t *testing.T) {
			for _, p := range []Policy{
				{ReadOnly: []string{name}}, {Writable: []string{name}},
				{DenyRead: []string{name}}, {DenyWrite: []string{name}},
				{UnixSocketRoots: []string{name}},
			} {
				profile, err := p.Profile()
				if err == nil || profile != "" {
					t.Fatalf("unsafe path %q returned profile %q, error %v", name, profile, err)
				}
			}
		})
	}
}

func TestProfileQuotesPaths(t *testing.T) {
	name := `/work/a" (allow default) ;\résumé`
	profile := mustProfile(t, Policy{Writable: []string{name}})
	want := `(allow file-read* file-write* (subpath "/work/a\" (allow default) ;\\résumé"))`
	if !strings.Contains(profile, want+"\n") {
		t.Fatalf("missing safely encoded rule %s in:\n%s", want, profile)
	}
	if strings.Contains(profile, `\x`) || strings.Contains(profile, `\u00`) {
		t.Fatal("profile used Go rather than Scheme string escapes")
	}
}

func TestProfileReadsEachXcode(t *testing.T) {
	const pattern = `^/Applications/Xcode[^/]*[.]app(/|$)`
	if !strings.Contains(mustProfile(t, Policy{}), `(regex #"`+pattern+`")`) {
		t.Fatal("the baseline does not grant the Xcode applications")
	}
	xcode := regexp.MustCompile(pattern)
	for name, want := range map[string]bool{
		"/Applications/Xcode.app/Contents/Developer":      true,
		"/Applications/Xcode_26.6.app/Contents/Developer": true,
		"/Applications/Xcode-beta.app":                    true,
		"/Applications/Xcode.application":                 false,
		"/Applications/Xcode/Other.app":                   false,
		"/Applications/Other.app/Xcode.app":               false,
		"/Users/me/Applications/Xcode.app":                false,
	} {
		if got := xcode.MatchString(name); got != want {
			t.Errorf("match %s = %v, want %v", name, got, want)
		}
	}
}

func TestProfileGrantsThenDenies(t *testing.T) {
	p := Policy{
		Writable: []string{"/work", "/secrets"}, ReadOnly: []string{"/work/config"},
		DenyRead: []string{"/secrets/token"}, DenyWrite: []string{"/work/repo/.git"},
		HideEnvFiles: true, ProtectConfig: true, Network: true, ProxyPort: 3128,
	}
	profile := mustProfile(t, p)
	lastGrant := strings.LastIndex(profile, "(allow ")
	for _, rule := range []string{
		`(deny file-write* (subpath "/work/config"))`,
		`(deny file-read* file-read-metadata file-write* (subpath "/secrets/token"))`,
		`(deny file-write* (subpath "/work/repo/.git"))`,
		`(deny file-write-unlink (literal "/"))`,
		`(deny file-write-unlink (literal "/work"))`,
		`(deny file-write-unlink (literal "/work/repo"))`,
		`(deny file-write-unlink (literal "/secrets"))`,
		`(deny file-read* file-read-metadata file-write* (regex #"(^|/)[.][eE][nN][vV]([.][^/]*)?(/|$)"))`,
		`(deny file-write* (regex #"(^|/)[.][dD][eE][vV][sS][aA][nN][dD][bB][oO][xX][.][tT][oO][mM][lL](/|$)"))`,
	} {
		if i := strings.Index(profile, rule); i <= lastGrant {
			t.Errorf("denial missing or precedes a grant: %s", rule)
		}
	}
	if strings.Contains(profile, `(deny file-write* (subpath "/work"))`) {
		t.Fatal("ancestor protection denied ordinary project modification")
	}
	if got := strings.Count(profile, `(deny file-write-unlink (literal "/work"))`); got != 1 {
		t.Fatalf("ancestor denial emitted %d times", got)
	}
	for range 10 {
		if got := mustProfile(t, p); got != profile {
			t.Fatal("profile generation is nondeterministic")
		}
	}
}

func TestProfileAncestorMetadata(t *testing.T) {
	p := Policy{
		Writable:        []string{"/Users/dev/projects/repo"},
		ReadOnly:        []string{"/Users/dev/tools/git", "/Users/dev/tools/helper"},
		DenyRead:        []string{"/denied/private/token"},
		DenyWrite:       []string{"/protected/state/file"},
		UnixSocketRoots: []string{"/sockets/private"},
	}
	profile := mustProfile(t, p)
	var grants []string
	for line := range strings.SplitSeq(profile, "\n") {
		if strings.HasPrefix(line, "(allow file-read-metadata ") {
			grants = append(grants, line)
		}
	}
	want := []string{
		`(allow file-read-metadata (literal "/"))`,
		`(allow file-read-metadata (literal "/Users"))`,
		`(allow file-read-metadata (literal "/Users/dev"))`,
		`(allow file-read-metadata (literal "/Users/dev/projects"))`,
		`(allow file-read-metadata (literal "/Users/dev/tools"))`,
	}
	if !reflect.DeepEqual(grants, want) {
		t.Fatalf("ancestor metadata grants = %q, want %q", grants, want)
	}
	for _, name := range []string{"/Users", "/Users/dev", "/Users/dev/projects", "/Users/dev/tools"} {
		for _, operations := range []string{"file-read*", "file-read* file-write*", "file-read-data"} {
			for _, filter := range []string{"literal", "subpath"} {
				if strings.Contains(profile, "(allow "+operations+" ("+filter+" "+sbplString(name)+"))") {
					t.Fatalf("ancestor gained content access: %s", name)
				}
			}
		}
	}
	for range 10 {
		if got := mustProfile(t, p); got != profile {
			t.Fatal("ancestor metadata grants are nondeterministic")
		}
	}
}

func TestProfileWritableRootCannotBeReplaced(t *testing.T) {
	profile := mustProfile(t, Policy{Writable: []string{"/sandbox/home"}})
	lastGrant := strings.LastIndex(profile, "(allow ")
	for _, name := range []string{"/sandbox/home", "/sandbox", "/"} {
		rule := `(deny file-write-unlink (literal "` + name + `"))`
		if strings.Index(profile, rule) <= lastGrant {
			t.Errorf("missing final root/ancestor unlink protection: %s", rule)
		}
	}
	if strings.Contains(profile, `(deny file-write* (subpath "/sandbox/home"))`) {
		t.Fatal("root protection prevents writing its contents")
	}
}

// networkRules returns every rule that creates a socket or lets one be used.
func networkRules(profile string) []string {
	var rules []string
	for line := range strings.SplitSeq(profile, "\n") {
		if strings.HasPrefix(line, "(allow network-") || strings.HasPrefix(line, "(allow system-socket") {
			rules = append(rules, line)
		}
	}
	return rules
}

func TestProfileNetwork(t *testing.T) {
	const (
		anyIP    = `(allow network-outbound (remote ip "*:*"))`
		lookups  = `(allow network-outbound (literal "/private/var/run/mDNSResponder") (literal "/var/run/mDNSResponder"))`
		unix     = `(allow system-socket (socket-domain AF_UNIX))`
		bind     = `(allow network-bind (local ip "*:*"))`
		inbound  = `(allow network-inbound (local ip "*:*"))`
		loopback = `(allow network-outbound (remote ip "localhost:*"))`
	)
	proxy := func(port string) string {
		return `(allow network-outbound (require-all (socket-domain AF_INET) (remote tcp "localhost:` + port + `")))`
	}
	for _, tc := range []struct {
		name string
		p    Policy
		want []string
	}{
		{"off", Policy{}, nil},
		{"outbound", Policy{Network: true}, []string{unix, anyIP, lookups}},
		// A lookup would go around the proxy, so proxy mode has no resolver socket.
		{"proxy", Policy{Network: true, ProxyPort: 8080}, []string{proxy("8080")}},
		{"lowest", Policy{Network: true, ProxyPort: 1}, []string{proxy("1")}},
		{"highest", Policy{Network: true, ProxyPort: 65535}, []string{proxy("65535")}},
		{"local binding", Policy{Network: true, LocalBinding: true}, []string{unix, anyIP, lookups, bind, inbound, loopback}},
		// The proxy stays the only destination outside loopback: no rule here
		// has a remote address other than localhost.
		{"proxy local binding", Policy{Network: true, ProxyPort: 8080, LocalBinding: true}, []string{proxy("8080"), bind, inbound, loopback}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := mustProfile(t, tc.p)
			if got := networkRules(profile); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("network grants = %q, want %q", got, tc.want)
			}
			if strings.Contains(profile, "trustd") {
				t.Error("trust service granted without the opt-in")
			}
		})
	}
	for _, p := range []Policy{{ProxyPort: -1}, {Network: true, ProxyPort: 65536}, {ProxyPort: 8080}, {LocalBinding: true}} {
		if profile, err := p.Profile(); err == nil || profile != "" {
			t.Errorf("invalid policy %+v returned %q, %v", p, profile, err)
		}
	}
}

func TestProfileTrustd(t *testing.T) {
	const rule = `(allow mach-lookup (global-name "com.apple.trustd.agent"))` + "\n"
	if strings.Contains(mustProfile(t, Policy{Network: true, ProxyPort: 8080}), "trustd") {
		t.Fatal("trust service granted without the opt-in")
	}
	if !strings.Contains(mustProfile(t, Policy{Network: true, ProxyPort: 8080, Trustd: true}), rule) {
		t.Fatal("trust service opt-in did not grant com.apple.trustd.agent")
	}
}

// The three denials narrow a grant, so each has to come after it: for one
// operation the last matching rule decides.
func TestProfileHardeningDenials(t *testing.T) {
	root := "/sandbox/home/.tmp"
	profile := mustProfile(t, Policy{
		ReadOnly: []string{"/host/tool"}, Writable: []string{"/work"}, DenyRead: []string{"/work/secret"},
		UnixSocketRoots: []string{root}, Network: true, LocalBinding: true, Trustd: true,
		HideEnvFiles: true, ConfigHidden: true,
	})
	if !strings.HasSuffix(profile, "(deny system-fcntl (fcntl-command 80 110))\n(deny file-ioctl (ioctl-command 2147578994))\n") {
		t.Fatal("the fcntl and TIOCSTI denials must be the last rules")
	}
	if tiocsti := uint32(0x80017472); !strings.Contains(profile, "(ioctl-command "+strconv.FormatUint(uint64(tiocsti), 10)+")") {
		t.Fatal("the terminal-input denial does not name TIOCSTI")
	}
	allow := strings.Index(profile, "(allow process-info* (target same-sandbox))\n")
	deny := strings.Index(profile, "(deny process-info-pidinfo)\n")
	own := strings.Index(profile, "(allow process-info-pidinfo (target same-sandbox))\n")
	if allow < 0 || deny < allow || own < deny {
		t.Fatalf("pidinfo rules out of order: class allow %d, deny %d, same-sandbox allow %d", allow, deny, own)
	}
	if strings.Count(profile, "(allow process-info-pidinfo") != 1 {
		t.Fatal("pidinfo must be granted for the same sandbox only")
	}
}

func TestProfileDenialTag(t *testing.T) {
	const tag = ` (with message "devsandbox-app-1a2b3c4d-seatbelt"))`
	policy := Policy{
		ReadOnly: []string{"/host/tool"}, Writable: []string{"/work"}, DenyRead: []string{"/work/secret"},
		DenyWrite: []string{"/work/locked"}, UnixSocketRoots: []string{"/sandbox/home/.tmp"},
		HideEnvFiles: true, ConfigHidden: true,
	}
	untagged := mustProfile(t, policy)
	policy.DenialTag = "devsandbox-app-1a2b3c4d-seatbelt"
	profile := mustProfile(t, policy)
	if !strings.HasPrefix(profile, "(version 1)\n(deny default"+tag+"\n") {
		t.Fatalf("default denial is not tagged: %q", profile[:80])
	}
	// A denial without the tag is one that the documented log predicate does
	// not show: a hidden path, a protected file, a refused terminal call.
	denials := strings.Count(profile, "\n(deny ")
	if denials < 12 || strings.Count(profile, tag+"\n") != denials {
		t.Fatalf("%d of %d deny rules have the tag", strings.Count(profile, tag+"\n"), denials)
	}
	for _, rule := range []string{
		`(deny process-info-pidinfo` + tag,
		`(deny file-read* file-read-metadata file-write* (subpath "/work/secret")` + tag,
		`(deny file-write-unlink (literal "/work")` + tag,
		`(deny file-ioctl (ioctl-command 2147578994)` + tag,
	} {
		if !strings.Contains(profile, rule+"\n") {
			t.Errorf("missing tagged rule: %s", rule)
		}
	}
	// The tag changes the log line only.
	if strings.ReplaceAll(profile, tag, ")") != untagged {
		t.Fatal("the tag changed a rule")
	}
	for _, tag := range []string{`a"b`, "a b", "a)b", "a\nb", "é"} {
		if profile, err := (Policy{DenialTag: tag}).Profile(); err == nil || profile != "" {
			t.Errorf("tag %q returned %q, %v", tag, profile, err)
		}
	}
}

func TestProfileBaselineRuntime(t *testing.T) {
	profile := mustProfile(t, Policy{})
	for _, rule := range []string{
		`(allow mach-lookup (global-name "com.apple.system.opendirectoryd.libinfo"))`,
		"(allow ipc-posix-sem)",
		`  (subpath "/dev/fd"))`,
		`  (subpath "/Library/Frameworks")`,
		`  (subpath "/nix/store")`,
		`  (subpath "/nix/var/nix/profiles")`,
	} {
		if !strings.Contains(profile, rule+"\n") {
			t.Errorf("missing baseline rule: %s", rule)
		}
	}
	if strings.Count(profile, "mach-lookup") != 1 {
		t.Fatal("the baseline must grant the user lookup service and no other Mach service")
	}
}

// gethostname, getifaddrs and getloadavg fail without these names, and
// hw.optional.arm64 is how a program finds its architecture.
func TestProfileBaselineHostQueries(t *testing.T) {
	profile := mustProfile(t, Policy{})
	for _, rule := range []string{
		`(sysctl-name "kern.hostname")`,
		`(sysctl-name "kern.osproductversion")`,
		`(sysctl-name "machdep.cpu.brand_string")`,
		`(sysctl-name "vm.loadavg")`,
		`(sysctl-name "hw.nperflevels")`,
		`(sysctl-name-prefix "hw.perflevel")`,
		`(sysctl-name-prefix "hw.optional.arm")`,
		`(sysctl-name-prefix "net.routetable.")`,
	} {
		if !strings.Contains(profile, "  "+rule) {
			t.Errorf("missing sysctl grant: %s", rule)
		}
	}
	// kern.proc gives the process table of the host, and kern.bootargs its
	// boot configuration.
	for _, forbidden := range []string{`"kern.proc`, `"kern.bootargs`, `(sysctl-name-prefix "kern.`, `(sysctl-name-prefix "hw.")`} {
		if strings.Contains(profile, forbidden) {
			t.Errorf("unexpected sysctl grant: %s", forbidden)
		}
	}
}

func TestProfilePrivateUnixSockets(t *testing.T) {
	roots := []string{"/sandbox/home/.runtime", "/sandbox/home/.tmp"}
	for _, tc := range []struct {
		name string
		p    Policy
		ip   []string
	}{
		{"off", Policy{}, nil},
		{"proxy", Policy{Network: true, ProxyPort: 8080}, []string{`(allow network-outbound (require-all (socket-domain AF_INET) (remote tcp "localhost:8080")))`}},
		{"outbound", Policy{Network: true}, []string{
			`(allow network-outbound (remote ip "*:*"))`,
			`(allow network-outbound (literal "/private/var/run/mDNSResponder") (literal "/var/run/mDNSResponder"))`,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.p.UnixSocketRoots = roots
			profile := mustProfile(t, tc.p)
			want := []string{
				`(allow system-socket (socket-domain AF_UNIX))`,
				`(allow network-bind network-inbound (local unix-socket (subpath "/sandbox/home/.runtime")))`,
				`(allow network-outbound (remote unix-socket (subpath "/sandbox/home/.runtime")))`,
				`(allow network-bind network-inbound (local unix-socket (subpath "/sandbox/home/.tmp")))`,
				`(allow network-outbound (remote unix-socket (subpath "/sandbox/home/.tmp")))`,
			}
			want = append(want, tc.ip...)
			if got := networkRules(profile); !reflect.DeepEqual(got, want) {
				t.Fatalf("network grants = %q, want %q", got, want)
			}
			for _, root := range roots {
				if strings.Contains(profile, `(allow file-read* file-write* (subpath "`+root+`"))`) ||
					strings.Contains(profile, `(allow file-read* (subpath "`+root+`"))`) {
					t.Fatalf("socket root implicitly granted filesystem access: %s", root)
				}
				if !strings.Contains(profile, `(deny file-write-unlink (literal "`+root+`"))`) {
					t.Fatalf("socket root can be replaced: %s", root)
				}
			}
		})
	}
}

func TestProfileQuotesUnixSocketRoots(t *testing.T) {
	name := `/sandbox/a" (allow default) ;\résumé`
	profile := mustProfile(t, Policy{UnixSocketRoots: []string{name}})
	for _, rule := range []string{
		`(allow network-bind network-inbound (local unix-socket (subpath "/sandbox/a\" (allow default) ;\\résumé")))`,
		`(allow network-outbound (remote unix-socket (subpath "/sandbox/a\" (allow default) ;\\résumé")))`,
	} {
		if !strings.Contains(profile, rule+"\n") {
			t.Fatalf("missing safely encoded rule %s in:\n%s", rule, profile)
		}
	}
}

func TestProfileBaselineRootDirectory(t *testing.T) {
	profile := mustProfile(t, Policy{})
	if !strings.Contains(profile, "(allow file-read* (literal \"/\"))\n") {
		t.Fatal("baseline must allow reading the root directory for dyld startup")
	}
	if strings.Count(profile, `(literal "/")`) != 1 {
		t.Fatal("baseline root access must be limited to the read-only rule")
	}
}

func TestProfileBaselinePageSize(t *testing.T) {
	profile := mustProfile(t, Policy{})
	for _, name := range []string{"hw.pagesize", "hw.pagesize_compat"} {
		if !strings.Contains(profile, `(sysctl-name "`+name+`")`) {
			t.Errorf("missing page-size query: %s", name)
		}
	}
	if strings.Contains(profile, "(allow sysctl-read)") {
		t.Fatal("page-size support must not grant unrestricted sysctl reads")
	}
}

func TestProfileBaselineSystemSelectors(t *testing.T) {
	profile := mustProfile(t, Policy{})
	for _, dir := range []string{"/var/select", "/private/var/select"} {
		for _, selector := range []struct{ name, operations string }{
			{"sh", "file-read*"},
			{"developer_dir", "file-read* file-test-existence"},
		} {
			literal := `(literal "` + dir + `/` + selector.name + `")`
			if !strings.Contains(profile, "(allow "+selector.operations+" "+literal+")\n") {
				t.Errorf("missing read-only selector grant: %s/%s", dir, selector.name)
			}
			if strings.Count(profile, literal) != 1 {
				t.Errorf("selector must have only its read-only grant: %s/%s", dir, selector.name)
			}
		}
	}
}

func TestProfileBaselineDoesNotExposeHostData(t *testing.T) {
	profile := mustProfile(t, Policy{})
	if !strings.HasPrefix(profile, "(version 1)\n(deny default)\n") {
		t.Fatal("profile is not deny-by-default")
	}
	for _, name := range []string{"/", "/Users", "/home", "/private", "/var", "/var/select", "/private/var", "/private/var/select", "/private/etc", "/tmp", "/private/tmp", "/Volumes", "/dev"} {
		if strings.Contains(profile, `(subpath "`+name+`")`) {
			t.Errorf("broad baseline filesystem grant: %s", name)
		}
	}
	for _, forbidden := range []string{"iokit-open", "ipc-posix-shm", "AppleEvents", "lsopen", "trustd", "SecurityServer", "sysctl-write", "network-", "system-socket", "(allow file-test-existence)", "(allow file-read* file-test-existence)"} {
		if strings.Contains(profile, forbidden) {
			t.Errorf("unexpected baseline capability: %s", forbidden)
		}
	}
}

func TestProfileConfigVisibility(t *testing.T) {
	for _, p := range []Policy{{ProtectConfig: true}, {ConfigHidden: true}, {ProtectConfig: true, ConfigHidden: true}} {
		profile := mustProfile(t, p)
		operations := "file-write*"
		if p.ConfigHidden {
			operations = "file-read* file-read-metadata file-write*"
		}
		want := `(deny ` + operations + ` (regex #"(^|/)[.][dD][eE][vV][sS][aA][nN][dD][bB][oO][xX][.][tT][oO][mM][lL](/|$)"))`
		if !strings.Contains(profile, want) {
			t.Errorf("missing config protection: %s", want)
		}
	}
	if strings.Contains(mustProfile(t, Policy{}), "devsandbox[.]toml") {
		t.Fatal("unexpected config protection when disabled")
	}
}

func TestCheckCommandSanitizesEnvironment(t *testing.T) {
	for _, name := range []string{"DYLD_INSERT_LIBRARIES", "DYLD_LIBRARY_PATH", "BASH_ENV", "ENV", "HOME", "TMPDIR"} {
		t.Setenv(name, "/untrusted")
	}
	cmd := checkCommand(context.Background(), "(version 1)")
	wantArgs := []string{Executable, "-p", "(version 1)", "/usr/bin/true"}
	if cmd.Path != Executable || !reflect.DeepEqual(cmd.Args, wantArgs) || cmd.Dir != "/" {
		t.Fatalf("unsafe check command: path %q, argv %q, dir %q", cmd.Path, cmd.Args, cmd.Dir)
	}
	wantEnv := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "LANG=C", "LC_ALL=C"}
	if !reflect.DeepEqual(cmd.Env, wantEnv) {
		t.Fatalf("check inherited host environment: %q", cmd.Env)
	}
}

func TestBoundedOutput(t *testing.T) {
	b := boundedOutput{limit: 6}
	for _, text := range []string{"ab\x1b", "cd\nef", "discarded"} {
		if n, err := b.Write([]byte(text)); n != len(text) || err != nil {
			t.Fatalf("write returned %d, %v", n, err)
		}
	}
	if len(b.data) != 6 || b.String() != `"ab\x1bcd\n" (truncated)` {
		t.Fatalf("unexpected bounded output %q", b.String())
	}
	b = boundedOutput{limit: 3}
	if _, err := b.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if b.String() != `"abc"` {
		t.Fatalf("exactly-full output incorrectly truncated: %s", b.String())
	}
}

func TestUnavailableOutsideDarwin(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("non-Darwin availability check")
	}
	if err := Available(); err == nil {
		t.Fatal("Seatbelt reported available outside macOS")
	}
	if err := Check(context.Background(), mustProfile(t, Policy{})); err == nil {
		t.Fatal("profile check silently succeeded without Seatbelt")
	}
}
