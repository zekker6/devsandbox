package proxy

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"devsandbox/internal/notice"
	"devsandbox/internal/procstate"
)

// shortTempDir creates a short temp directory suitable for Unix socket paths.
// macOS limits socket paths to 104 bytes; t.TempDir() paths are too long.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-")
	if err != nil {
		t.Fatalf("failed to create short temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// shortAskTimers shrinks the hello deadline of both ends for the duration of
// a test. The production value is seconds, and the silent-peer
// scenarios below wait it out on purpose.
func shortAskTimers(t *testing.T) {
	t.Helper()
	oldHello := askHelloTimeout
	askHelloTimeout = 300 * time.Millisecond
	t.Cleanup(func() { askHelloTimeout = oldHello })
}

// testAskSessionFor describes a launch whose devsandbox pid is pid. The ask
// server sweeps sibling sockets of dead pids at start, so a test that runs two
// servers in one root gives each the pid of a process that is alive.
func testAskSessionFor(pid int) AskSession {
	return AskSession{
		ID:      fmt.Sprintf("test-0a1b2c3d:%d", pid),
		Name:    "test",
		Project: "/work/test",
		PID:     pid,
		Pane:    "w1:p1",
	}
}

func testAskSession() AskSession {
	return testAskSessionFor(os.Getpid())
}

// testAskSocketPath is where a proxy built from newTestConfig listens.
func testAskSocketPath(sandboxBase string) string {
	return AskSessionSocketPath(sandboxBase, os.Getpid())
}

// newTestAskServer starts an ask server for this test process's pid under dir.
func newTestAskServer(t *testing.T, dir string, logger askLogger) *AskServer {
	t.Helper()
	server, err := NewAskServer(dir, testAskSession(), logger)
	if err != nil {
		t.Fatalf("NewAskServer failed: %v", err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server
}

func discardLogger() askLogger {
	return log.New(io.Discard, "", 0)
}

// fakeListener owns a Unix socket and counts the connections it accepts,
// standing in for a process of an older build that still holds ask.sock.
type fakeListener struct {
	listener net.Listener
	accepted atomic.Int32

	mu    sync.Mutex
	conns []net.Conn
}

func listenUnix(t *testing.T, socketPath string) *fakeListener {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		t.Fatalf("mkdir failed: %v", err)
	}
	l, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	f := &fakeListener{listener: l}
	t.Cleanup(f.Close)

	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			f.accepted.Add(1)
			f.mu.Lock()
			f.conns = append(f.conns, conn)
			f.mu.Unlock()
		}
	}()
	return f
}

// Close stops accepting and drops every accepted connection. Closing the
// listener also unlinks the socket file.
func (f *fakeListener) Close() {
	_ = f.listener.Close()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.conns {
		_ = c.Close()
	}
	f.conns = nil
}

func allowAll(req AskRequest) AskResponse {
	return AskResponse{ID: req.ID, Action: FilterActionAllow}
}

func blockAll(req AskRequest) AskResponse {
	return AskResponse{ID: req.ID, Action: FilterActionBlock}
}

// serveAsMonitor answers every request read from dec with respond until the
// connection ends. Other message types are read and ignored.
func serveAsMonitor(dec *json.Decoder, enc *json.Encoder, respond func(AskRequest) AskResponse) {
	for {
		var msg struct {
			Type string `json:"type"`
			AskRequest
		}
		if err := dec.Decode(&msg); err != nil {
			return
		}
		if msg.Type != "request" {
			continue
		}
		if err := enc.Encode(respond(msg.AskRequest)); err != nil {
			return
		}
	}
}

// dialAskClient dials a proxy's ask socket and completes the client's side of
// the handshake in the given role.
func dialAskClient(t *testing.T, socketPath string, role AskRole) (net.Conn, *json.Decoder, *json.Encoder, AskSession) {
	t.Helper()
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		t.Fatalf("%s dial failed: %v", role, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	br := bufio.NewReader(conn)
	session, err := AskClientHandshake(conn, br, role)
	if err != nil {
		t.Fatalf("%s handshake failed: %v", role, err)
	}
	return conn, json.NewDecoder(br), json.NewEncoder(conn), session
}

// dialAsMonitor dials a proxy's ask socket as a monitor.
func dialAsMonitor(t *testing.T, socketPath string) (net.Conn, *json.Decoder, *json.Encoder) {
	t.Helper()
	conn, dec, enc, _ := dialAskClient(t, socketPath, AskRoleMonitor)
	return conn, dec, enc
}

// waitForAskMonitor blocks until server has registered a monitor connection.
func waitForAskMonitor(t *testing.T, server *AskServer) {
	t.Helper()
	waitForMonitorState(t, server, true)
}

func waitForMonitorState(t *testing.T, server *AskServer, want bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for server.HasMonitor() != want {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for HasMonitor() == %v", want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForAskPeers blocks until server has n clients of any role.
func waitForAskPeers(t *testing.T, server *AskServer, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		server.mu.Lock()
		got := len(server.peers)
		server.mu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %d ask clients, have %d", n, got)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startMonitor dials server's ask socket and answers every request with
// respond. It returns once the server has registered it.
func startMonitor(t *testing.T, server *AskServer, respond func(AskRequest) AskResponse) {
	t.Helper()
	_, dec, enc := dialAsMonitor(t, server.SocketPath())
	go serveAsMonitor(dec, enc, respond)
	waitForAskMonitor(t, server)
}

func askOnce(t *testing.T, server *AskServer, id string) (AskResponse, error) {
	t.Helper()
	return server.Ask(&AskRequest{
		ID:     id,
		Method: "GET",
		URL:    "https://example.com",
		Host:   "example.com",
	}, 2*time.Second)
}

func mustExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Errorf("%s must exist: %v", path, err)
	}
}

func mustNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s must be gone, Lstat err = %v", path, err)
	}
}

// Each ask-mode proxy listens on its own socket, named after the devsandbox
// pid of its launch. The tests below pin where that socket is and what the
// server does to the other files beside it.

func TestAskServer_ListensOnSessionSocket(t *testing.T) {
	dir := shortTempDir(t)
	server := newTestAskServer(t, dir, discardLogger())

	want := filepath.Join(dir, "logs", "proxy", ".ask", fmt.Sprintf("%d.sock", os.Getpid()))
	if got := server.SocketPath(); got != want {
		t.Errorf("SocketPath() = %q, want %q", got, want)
	}
	if got := AskSessionSocketPath(dir, os.Getpid()); got != want {
		t.Errorf("AskSessionSocketPath = %q, want %q", got, want)
	}
	conn, err := net.Dial("unix", want)
	if err != nil {
		t.Fatalf("nothing listens on %s: %v", want, err)
	}
	_ = conn.Close()

	info, err := os.Stat(AskSocketDir(dir))
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Errorf("socket directory mode = %o, want 700: another user could dial and answer", got)
	}
}

func TestNewAskServer_RequiresSessionPID(t *testing.T) {
	for _, pid := range []int{0, -1} {
		t.Run(fmt.Sprint(pid), func(t *testing.T) {
			dir := shortTempDir(t)
			server, err := NewAskServer(dir, testAskSessionFor(pid), discardLogger())
			if err == nil {
				_ = server.Close()
				t.Fatal("NewAskServer accepted a session without a pid")
			}
		})
	}
}

// Two sessions of one project share the sandbox root. Each listens on its own
// socket, whichever started first, and each is answered by its own monitor.
func TestAskServer_TwoSessionsOfOneRootBothListen(t *testing.T) {
	dir := shortTempDir(t)

	first, err := NewAskServer(dir, testAskSessionFor(os.Getpid()), discardLogger())
	if err != nil {
		t.Fatalf("first NewAskServer failed: %v", err)
	}
	defer func() { _ = first.Close() }()
	second, err := NewAskServer(dir, testAskSessionFor(os.Getppid()), discardLogger())
	if err != nil {
		t.Fatalf("second NewAskServer failed: %v", err)
	}
	defer func() { _ = second.Close() }()

	if first.SocketPath() == second.SocketPath() {
		t.Fatalf("both sessions listen on %s", first.SocketPath())
	}
	startMonitor(t, first, allowAll)
	startMonitor(t, second, blockAll)

	if resp, err := askOnce(t, first, "first-1"); err != nil || resp.Action != FilterActionAllow {
		t.Errorf("first session: resp %+v, err %v, want allow", resp, err)
	}
	if resp, err := askOnce(t, second, "second-1"); err != nil || resp.Action != FilterActionBlock {
		t.Errorf("second session: resp %+v, err %v, want block", resp, err)
	}
}

// A killed session leaves its socket file behind, and the kernel can hand its
// pid to this launch. No other live process can own <own pid>.sock, so the
// file is replaced instead of failing the launch with "address already in use".
func TestAskServer_ReplacesLeftoverFileAtOwnPath(t *testing.T) {
	dir := shortTempDir(t)
	socketPath := AskSessionSocketPath(dir, os.Getpid())
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		t.Fatal(err)
	}
	stale, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = stale.Close()
	mustExist(t, socketPath)

	server := newTestAskServer(t, dir, discardLogger())
	startMonitor(t, server, allowAll)
	if resp, err := askOnce(t, server, "own-1"); err != nil || resp.Action != FilterActionAllow {
		t.Errorf("resp %+v, err %v, want allow", resp, err)
	}
}

// fakeProbe answers for the pids a test names and Unknown for the rest.
func fakeProbe(states map[int]procstate.State) func(int) procstate.State {
	return func(pid int) procstate.State {
		if s, ok := states[pid]; ok {
			return s
		}
		return procstate.Unknown
	}
}

func seedAskDir(t *testing.T, dir string, names ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// reapedPID returns the pid of a process that has exited and been reaped.
func reapedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run helper process: %v", err)
	}
	return cmd.Process.Pid
}

func TestNewAskServer_SweepsDeadSiblings(t *testing.T) {
	dir := shortTempDir(t)
	dead := AskSessionSocketPath(dir, reapedPID(t))
	live := AskSessionSocketPath(dir, os.Getppid())
	seedAskDir(t, AskSocketDir(dir), filepath.Base(dead), filepath.Base(live))

	server := newTestAskServer(t, dir, discardLogger())

	mustNotExist(t, dead)
	mustExist(t, live)
	mustExist(t, server.SocketPath())
}

// A stale socket that cannot be removed does not cost the launch its own
// socket, and the user is told that the cleanup did not run.
func TestNewAskServer_WarnsWhenTheSweepFails(t *testing.T) {
	dir := shortTempDir(t)
	// A directory that is not empty cannot be removed as a file, also by root.
	stuck := AskSessionSocketPath(dir, reapedPID(t))
	if err := os.MkdirAll(filepath.Join(stuck, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	var stderr syncBuffer
	if err := notice.Setup("", false, &stderr); err != nil {
		t.Fatalf("notice.Setup: %v", err)
	}
	t.Cleanup(func() { _ = notice.Setup("", false, nil) })

	server := newTestAskServer(t, dir, discardLogger())

	mustExist(t, server.SocketPath())
	if got := stderr.String(); !strings.Contains(got, "failed to remove stale ask sockets") || !strings.Contains(got, stuck) {
		t.Errorf("notices = %q, want a warning that names %s", got, stuck)
	}
}

// Only a pid the kernel reports as gone authorizes removing its socket. An
// uncertain probe keeps the file: the leak is one socket file, and a wrong
// unlink cuts a live session off from its monitor.
func TestSweepAskSockets(t *testing.T) {
	t.Run("missing directory", func(t *testing.T) {
		n, err := SweepAskSockets(filepath.Join(t.TempDir(), "absent"), fakeProbe(nil))
		if n != 0 || err != nil {
			t.Errorf("SweepAskSockets = %d, %v, want 0, nil", n, err)
		}
	})

	t.Run("removes only the sockets of dead pids", func(t *testing.T) {
		dir := t.TempDir()
		kept := []string{"23.sock", "24.sock", "ask.sock", "007.sock", "x.sock", "21.lock"}
		seedAskDir(t, dir, append([]string{"21.sock", "22.sock"}, kept...)...)
		n, err := SweepAskSockets(dir, fakeProbe(map[int]procstate.State{
			21: procstate.Dead,
			22: procstate.Dead,
			23: procstate.Live,
			24: procstate.Unknown,
			7:  procstate.Dead,
		}))
		if n != 2 || err != nil {
			t.Errorf("SweepAskSockets = %d, %v, want 2, nil", n, err)
		}
		mustNotExist(t, filepath.Join(dir, "21.sock"))
		mustNotExist(t, filepath.Join(dir, "22.sock"))
		for _, name := range kept {
			mustExist(t, filepath.Join(dir, name))
		}
	})
}

// A launch can get the pid of a dead session while a sweep is between its
// probe of that pid and the unlink. The socket the launch then listens on is
// not the one the sweep decided on.
func TestSweepAskSockets_SparesASocketCreatedAfterTheProbe(t *testing.T) {
	root := shortTempDir(t)
	dir := AskSocketDir(root)
	path := AskSessionSocketPath(root, os.Getpid())
	seedAskDir(t, dir, filepath.Base(path))

	started := make(chan *AskServer, 1)
	var server *AskServer
	n, err := SweepAskSockets(dir, func(int) procstate.State {
		go func() {
			s, err := NewAskServer(root, testAskSession(), discardLogger())
			if err != nil {
				t.Errorf("NewAskServer: %v", err)
			}
			started <- s
		}()
		select {
		case server = <-started:
		case <-time.After(200 * time.Millisecond):
		}
		return procstate.Dead
	})
	if n != 1 || err != nil {
		t.Errorf("SweepAskSockets = %d, %v, want 1, nil", n, err)
	}
	if server == nil {
		server = <-started
	}
	if server == nil {
		t.FailNow()
	}
	defer func() { _ = server.Close() }()
	mustExist(t, path)
}

func TestAskSocketPID(t *testing.T) {
	cases := []struct {
		name    string
		wantPID int
		wantOK  bool
	}{
		{name: "4242.sock", wantPID: 4242, wantOK: true},
		{name: "ask.sock"},
		{name: "ask.lock"},
		{name: "0.sock"},
		{name: "-5.sock"},
		{name: "+5.sock"},
		{name: "007.sock"},
		{name: "12.sock.tmp"},
		{name: "12"},
		{name: ".sock"},
	}
	for _, tc := range cases {
		pid, ok := AskSocketPID(tc.name)
		if pid != tc.wantPID || ok != tc.wantOK {
			t.Errorf("AskSocketPID(%q) = %d, %v, want %d, %v", tc.name, pid, ok, tc.wantPID, tc.wantOK)
		}
	}
}

// ask.sock is where a build before the per-session sockets listened. A session
// of that build can still be running: this build must neither dial its socket
// nor remove it.
func TestAskServer_LeavesLiveLegacySocketAlone(t *testing.T) {
	dir := shortTempDir(t)
	legacyPath := LegacyAskSocketPath(dir)
	legacy := listenUnix(t, legacyPath)

	server := newTestAskServer(t, dir, discardLogger())
	if _, err := askOnce(t, server, "legacy-1"); !errors.Is(err, ErrNoMonitor) {
		t.Errorf("Ask err = %v, want ErrNoMonitor", err)
	}
	_ = server.Close()

	if got := legacy.accepted.Load(); got != 0 {
		t.Errorf("the proxy dialed the legacy socket %d times", got)
	}
	mustExist(t, legacyPath)
	conn, err := net.Dial("unix", legacyPath)
	if err != nil {
		t.Fatalf("legacy socket no longer answers: %v", err)
	}
	_ = conn.Close()
}

func TestAskServer_CloseRemovesOnlyItsOwnSocket(t *testing.T) {
	dir := shortTempDir(t)
	first, err := NewAskServer(dir, testAskSessionFor(os.Getpid()), discardLogger())
	if err != nil {
		t.Fatalf("first NewAskServer failed: %v", err)
	}
	second, err := NewAskServer(dir, testAskSessionFor(os.Getppid()), discardLogger())
	if err != nil {
		t.Fatalf("second NewAskServer failed: %v", err)
	}
	defer func() { _ = second.Close() }()

	if err := first.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	mustNotExist(t, first.SocketPath())
	mustExist(t, second.SocketPath())
	startMonitor(t, second, allowAll)
	if resp, err := askOnce(t, second, "second-1"); err != nil || resp.Action != FilterActionAllow {
		t.Errorf("surviving session: resp %+v, err %v, want allow", resp, err)
	}
}

func TestAskQueue_SetsDeadline(t *testing.T) {
	dir := shortTempDir(t)
	server := newTestAskServer(t, dir, discardLogger())

	receivedCh := make(chan AskRequest, 1)
	startMonitor(t, server, func(req AskRequest) AskResponse {
		receivedCh <- req
		return allowAll(req)
	})

	queue := NewAskQueue(server, nil, 45*time.Second)
	before := time.Now()
	_, _ = queue.RequestApproval(&AskRequest{
		ID:     "timeout-test",
		Method: "GET",
		URL:    "https://example.com",
		Host:   "example.com",
	})

	select {
	case req := <-receivedCh:
		if got := req.Deadline.Sub(before); got < 45*time.Second || got > 46*time.Second {
			t.Errorf("deadline is %v after the request, want the queue's 45s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("monitor did not receive request")
	}
}

// The proxy never dials: it listens, reads the client's hello first and
// answers only a peer it accepts. The tests below pin which peers those are
// and what each side learns from the exchange.

// rawHello sends first on a fresh connection to socketPath and returns the
// connection with the reader the test continues on.
func rawHello(t *testing.T, socketPath string, first any) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("unix", socketPath)
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if first != nil {
		if err := json.NewEncoder(conn).Encode(first); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	return conn, bufio.NewReader(conn)
}

func TestAskServer_AdmitsMonitorAndObserver(t *testing.T) {
	for _, role := range []AskRole{AskRoleMonitor, AskRoleObserver} {
		t.Run(string(role), func(t *testing.T) {
			dir := shortTempDir(t)
			server := newTestAskServer(t, dir, discardLogger())

			conn, br := rawHello(t, server.SocketPath(), AskHello{Proto: AskProto, Role: role})
			_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
			line, err := br.ReadBytes('\n')
			if err != nil {
				t.Fatalf("no hello back from the proxy: %v", err)
			}
			var hello AskHello
			if err := json.Unmarshal(line, &hello); err != nil {
				t.Fatalf("proxy hello %q: %v", line, err)
			}
			if hello.Proto != "devsandbox-ask/2" || hello.Role != AskRoleProxy {
				t.Errorf("proxy hello = %+v, want proto devsandbox-ask/2 and role proxy", hello)
			}
			if hello.Session == nil || *hello.Session != testAskSession() {
				t.Errorf("proxy hello session = %+v, want %+v", hello.Session, testAskSession())
			}
		})
	}
}

func TestAskServer_MonitorAnswersCount(t *testing.T) {
	dir := shortTempDir(t)
	server := newTestAskServer(t, dir, discardLogger())
	startMonitor(t, server, allowAll)

	resp, err := askOnce(t, server, "a-1")
	if err != nil {
		t.Fatalf("Ask failed: %v", err)
	}
	if resp.Action != FilterActionAllow {
		t.Errorf("action = %q, want allow", resp.Action)
	}
}

// An observer is shown requests and decides nothing: an answer it sends must
// not resolve the request, which stays open for the monitor.
func TestAskServer_ObserverAnswerResolvesNothing(t *testing.T) {
	dir := shortTempDir(t)
	var logBuf syncBuffer
	server := newTestAskServer(t, dir, log.New(&logBuf, "", 0))

	_, obsDec, obsEnc, _ := dialAskClient(t, server.SocketPath(), AskRoleObserver)
	_, monDec, monEnc := dialAsMonitor(t, server.SocketPath())
	waitForAskPeers(t, server, 2)

	observerAnswered := make(chan struct{})
	go func() {
		var req AskRequest
		if err := obsDec.Decode(&req); err != nil {
			return
		}
		_ = obsEnc.Encode(AskResponse{ID: req.ID, Action: FilterActionAllow})
		close(observerAnswered)
	}()
	stillPending := make(chan bool, 1)
	go func() {
		var req AskRequest
		if err := monDec.Decode(&req); err != nil {
			return
		}
		select {
		case <-observerAnswered:
		case <-time.After(2 * time.Second):
		}
		// Give the proxy time to act on the observer's line first.
		time.Sleep(100 * time.Millisecond)
		server.mu.Lock()
		_, pending := server.pending[req.ID]
		server.mu.Unlock()
		stillPending <- pending
		_ = monEnc.Encode(AskResponse{ID: req.ID, Action: FilterActionBlock})
	}()

	resp, err := askOnce(t, server, "o-1")
	if err != nil {
		t.Fatalf("Ask failed: %v", err)
	}
	if resp.Action != FilterActionBlock {
		t.Errorf("action = %q, want the monitor's block", resp.Action)
	}
	if !<-stillPending {
		t.Error("the request was no longer pending after the observer's decision")
	}
	if got := logBuf.String(); !strings.Contains(got, "observer") || !strings.Contains(got, `"o-1"`) {
		t.Errorf("the dropped decision was not logged: %q", got)
	}
}

func TestAskServer_ObserverIsNotAMonitor(t *testing.T) {
	dir := shortTempDir(t)
	server := newTestAskServer(t, dir, discardLogger())
	dialAskClient(t, server.SocketPath(), AskRoleObserver)

	waitForAskPeers(t, server, 1)
	if server.HasMonitor() {
		t.Error("HasMonitor() = true with only an observer connected")
	}
}

// A refused peer is closed on and answered nothing, so it never learns it
// reached a proxy and never becomes a monitor whose answers count. The
// refusal is logged, because the peer is told nothing and a monitor from an
// older build otherwise just never receives a request.
func TestAskServer_RejectsPeersItMustRefuse(t *testing.T) {
	shortAskTimers(t)

	cases := []struct {
		name    string
		first   any
		wantLog string
	}{
		{name: "proxy hello", first: AskHello{Proto: AskProto, Role: AskRoleProxy}, wantLog: `peer is a "proxy"`},
		{name: "unknown role", first: AskHello{Proto: AskProto, Role: "admin"}, wantLog: `peer is a "admin"`},
		{name: "previous protocol", first: AskHello{Proto: "devsandbox-ask/1", Role: AskRoleMonitor}, wantLog: `"devsandbox-ask/1"`},
		{name: "response before hello", first: AskResponse{ID: "1", Action: FilterActionAllow}, wantLog: "hello"},
		{name: "silent", first: nil, wantLog: "no hello from peer"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortTempDir(t)
			var logBuf syncBuffer
			server := newTestAskServer(t, dir, log.New(&logBuf, "", 0))

			conn, _ := rawHello(t, server.SocketPath(), tc.first)
			_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
			buf := make([]byte, 64)
			n, readErr := conn.Read(buf)
			if n != 0 || !errors.Is(readErr, io.EOF) {
				t.Fatalf("proxy answered a peer it must refuse: %q, err = %v", buf[:n], readErr)
			}

			if server.HasMonitor() {
				t.Error("a refused peer was registered as a monitor")
			}
			if _, err := askOnce(t, server, "b-1"); !errors.Is(err, ErrNoMonitor) {
				t.Errorf("Ask err = %v, want ErrNoMonitor", err)
			}

			// The line is written after the connection is closed, so the EOF
			// above does not order it.
			wantPrefix := "ask mode: refused a connection on " + server.SocketPath() + ": "
			deadline := time.Now().Add(3 * time.Second)
			for !strings.Contains(logBuf.String(), wantPrefix) {
				if time.Now().After(deadline) {
					t.Fatalf("refusal not logged: %q, want %q", logBuf.String(), wantPrefix)
				}
				time.Sleep(10 * time.Millisecond)
			}
			if got := logBuf.String(); !strings.Contains(got, tc.wantLog) {
				t.Errorf("refusal log = %q, want it to name the cause %q", got, tc.wantLog)
			}
		})
	}
}

// The client's side: it sends its hello first and takes the session block
// only from a peer that answers as a proxy of this protocol.
func TestAskClientHandshake(t *testing.T) {
	shortAskTimers(t)

	session := testAskSession()
	cases := []struct {
		name    string
		answer  any
		wantErr string
	}{
		{name: "proxy hello", answer: AskHello{Proto: AskProto, Role: AskRoleProxy, Session: &session}},
		{name: "monitor hello", answer: AskHello{Proto: AskProto, Role: AskRoleMonitor}, wantErr: `peer is a "monitor", not a "proxy"`},
		{name: "proxy hello without a session", answer: AskHello{Proto: AskProto, Role: AskRoleProxy}, wantErr: "no session"},
		{name: "previous protocol", answer: AskHello{Proto: "devsandbox-ask/1", Role: AskRoleProxy}, wantErr: `"devsandbox-ask/1"`},
		{name: "request instead of hello", answer: AskRequest{ID: "1", Host: "example.com"}, wantErr: "hello"},
		{name: "silent peer", answer: nil, wantErr: "no hello from peer"},
		{name: "peer closes", answer: io.EOF, wantErr: "hello"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ours, theirs := net.Pipe()
			defer func() { _ = ours.Close() }()
			defer func() { _ = theirs.Close() }()

			received := make(chan AskHello, 1)
			go func() {
				defer close(received)
				var hello AskHello
				if err := json.NewDecoder(theirs).Decode(&hello); err != nil {
					return
				}
				received <- hello
				switch answer := tc.answer.(type) {
				case nil:
				case error:
					_ = theirs.Close()
				default:
					_ = json.NewEncoder(theirs).Encode(answer)
				}
			}()

			start := time.Now()
			got, err := AskClientHandshake(ours, bufio.NewReader(ours), AskRoleObserver)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("handshake refused a proxy: %v", err)
				}
				if got != session {
					t.Errorf("session = %+v, want %+v", got, session)
				}
			} else {
				if err == nil {
					t.Fatal("handshake accepted a peer that is not a proxy")
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("error %q does not name the reason %q", err, tc.wantErr)
				}
			}
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Errorf("handshake took %v, must give up at the hello deadline", elapsed)
			}

			hello, ok := <-received
			if !ok {
				t.Fatal("client sent no hello")
			}
			if hello.Proto != AskProto || hello.Role != AskRoleObserver || hello.Session != nil {
				t.Errorf("client hello = %+v, want proto %q role observer and no session", hello, AskProto)
			}
		})
	}
}

func TestAskQueue_RequestApproval_UnknownActionBlocks(t *testing.T) {
	cases := []struct {
		name   string
		action FilterAction
		want   FilterAction
	}{
		{name: "empty", action: "", want: FilterActionBlock},
		{name: "yes", action: "yes", want: FilterActionBlock},
		{name: "uppercase allow", action: "ALLOW", want: FilterActionBlock},
		{name: "allow with trailing space", action: "allow ", want: FilterActionBlock},
		{name: "ask", action: FilterActionAsk, want: FilterActionBlock},
		{name: "block", action: FilterActionBlock, want: FilterActionBlock},
		{name: "allow", action: FilterActionAllow, want: FilterActionAllow},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortTempDir(t)
			var logBuf syncBuffer
			server := newTestAskServer(t, dir, log.New(&logBuf, "", 0))

			startMonitor(t, server, func(req AskRequest) AskResponse {
				return AskResponse{ID: req.ID, Action: tc.action}
			})

			queue := NewAskQueue(server, nil, 5*time.Second)
			got, err := queue.RequestApproval(&AskRequest{
				ID:     "req-1",
				Method: "GET",
				URL:    "https://example.com",
				Host:   "example.com",
			})
			if err != nil {
				t.Fatalf("RequestApproval failed: %v", err)
			}
			if got != tc.want {
				t.Fatalf("action %q: got %q, want %q", tc.action, got, tc.want)
			}

			valid := tc.action == FilterActionAllow || tc.action == FilterActionBlock
			quoted := fmt.Sprintf("%q", string(tc.action))
			if valid && logBuf.String() != "" {
				t.Errorf("valid action %q must not be logged as rejected, got %q", tc.action, logBuf.String())
			}
			if !valid && !strings.Contains(logBuf.String(), quoted) {
				t.Errorf("rejected action must be logged as %s, got %q", quoted, logBuf.String())
			}
		})
	}
}

func TestAskQueue_RequestApproval_RememberOnlyForValidAction(t *testing.T) {
	cases := []struct {
		name       string
		action     FilterAction
		wantCached FilterAction
	}{
		{name: "unknown action is not cached", action: "yes", wantCached: ""},
		{name: "empty action is not cached", action: "", wantCached: ""},
		{name: "allow is cached", action: FilterActionAllow, wantCached: FilterActionAllow},
		{name: "block is cached", action: FilterActionBlock, wantCached: FilterActionBlock},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := shortTempDir(t)
			server := newTestAskServer(t, dir, discardLogger())

			startMonitor(t, server, func(req AskRequest) AskResponse {
				return AskResponse{ID: req.ID, Action: tc.action, Remember: true}
			})

			engine, err := NewFilterEngine(&FilterConfig{DefaultAction: FilterActionAsk})
			if err != nil {
				t.Fatalf("NewFilterEngine failed: %v", err)
			}

			queue := NewAskQueue(server, engine, 5*time.Second)
			if _, err := queue.RequestApproval(&AskRequest{
				ID:     "req-1",
				Method: "GET",
				URL:    "https://example.com",
				Host:   "example.com",

				cacheKey: decisionCacheKey("https", "example.com"),
			}); err != nil {
				t.Fatalf("RequestApproval failed: %v", err)
			}

			if got := engine.getCachedDecision(decisionCacheKey("https", "example.com")); got != tc.wantCached {
				t.Errorf("cached decision after %q: got %q, want %q", tc.action, got, tc.wantCached)
			}
		})
	}
}

// The tests below pin the typed messages a proxy sends after the hello, who
// is sent what, and that no client can hold the proxy up.

// wireMsg is a message as a client reads it off the socket, declared apart
// from the types under test so a renamed JSON key fails here.
type wireMsg struct {
	Type     string    `json:"type"`
	ID       string    `json:"id"`
	Host     string    `json:"host"`
	Deadline time.Time `json:"deadline"`
	Outcome  string    `json:"outcome"`
	Remember bool      `json:"remember"`
	Self     bool      `json:"self"`
}

// testPeer is one client connection of a test.
type testPeer struct {
	conn net.Conn
	dec  *json.Decoder
	enc  *json.Encoder
}

func dialPeer(t *testing.T, server *AskServer, role AskRole) *testPeer {
	t.Helper()
	conn, dec, enc, _ := dialAskClient(t, server.SocketPath(), role)
	return &testPeer{conn: conn, dec: dec, enc: enc}
}

// read returns the next message, failing the test when none arrives.
func (p *testPeer) read(t *testing.T) wireMsg {
	t.Helper()
	_ = p.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var msg wireMsg
	if err := p.dec.Decode(&msg); err != nil {
		t.Fatalf("no message from the proxy: %v", err)
	}
	return msg
}

func (p *testPeer) expect(t *testing.T, want wireMsg) {
	t.Helper()
	got := p.read(t)
	got.Deadline, got.Host = time.Time{}, ""
	if got != want {
		t.Errorf("message = %+v, want %+v", got, want)
	}
}

func (p *testPeer) answer(t *testing.T, id string, action FilterAction, remember bool) {
	t.Helper()
	if err := p.enc.Encode(AskResponse{ID: id, Action: action, Remember: remember}); err != nil {
		t.Fatalf("send decision: %v", err)
	}
}

type askResult struct {
	resp AskResponse
	err  error
}

// askAsync sends one request with the given window and delivers its result.
func askAsync(server *AskServer, id string, window time.Duration) <-chan askResult {
	ch := make(chan askResult, 1)
	go func() {
		resp, err := server.Ask(&AskRequest{ID: id, Method: "GET", URL: "https://example.com", Host: "example.com"}, window)
		ch <- askResult{resp: resp, err: err}
	}()
	return ch
}

// waitForPending waits until n requests are pending. It does not sleep, so that
// a caller can act while other requests are still on the way.
func waitForPending(t *testing.T, server *AskServer, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; runtime.Gosched() {
		server.mu.Lock()
		pending := len(server.pending)
		server.mu.Unlock()
		if pending >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d requests are pending after 10s, want %d", pending, n)
		}
	}
}

func waitAsk(t *testing.T, ch <-chan askResult) askResult {
	t.Helper()
	select {
	case res := <-ch:
		return res
	case <-time.After(10 * time.Second):
		t.Fatal("Ask did not return")
		return askResult{}
	}
}

func TestAsk_NoPeerBlocksAtOnce(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	start := time.Now()
	res := waitAsk(t, askAsync(server, "p-1", 3*time.Second))
	if !errors.Is(res.err, ErrNoMonitor) {
		t.Errorf("err = %v, want ErrNoMonitor", res.err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Ask with no peer took %v, want it refused at once", elapsed)
	}
}

// A request is pending while any client is connected: an observer cannot
// answer it, and it still waits the full window for a monitor to arrive.
func TestAsk_WaitsWhileAPeerIsConnected(t *testing.T) {
	for _, role := range []AskRole{AskRoleObserver, AskRoleMonitor} {
		t.Run(string(role), func(t *testing.T) {
			server := newTestAskServer(t, shortTempDir(t), discardLogger())
			dialPeer(t, server, role)

			const window = 200 * time.Millisecond
			start := time.Now()
			res := waitAsk(t, askAsync(server, "p-1", window))
			if !errors.Is(res.err, ErrTimeout) {
				t.Errorf("err = %v, want ErrTimeout", res.err)
			}
			if elapsed := time.Since(start); elapsed < window {
				t.Errorf("Ask returned after %v, want it to wait the %v window", elapsed, window)
			}
		})
	}
}

func TestAsk_FirstMonitorAnswerWins(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	first := dialPeer(t, server, AskRoleMonitor)
	second := dialPeer(t, server, AskRoleMonitor)

	ch := askAsync(server, "w-1", 3*time.Second)
	first.expect(t, wireMsg{Type: "request", ID: "w-1"})
	second.expect(t, wireMsg{Type: "request", ID: "w-1"})

	first.answer(t, "w-1", FilterActionAllow, true)
	first.expect(t, wireMsg{Type: "resolved", ID: "w-1", Outcome: "allow", Remember: true, Self: true})
	second.answer(t, "w-1", FilterActionBlock, false)
	second.expect(t, wireMsg{Type: "resolved", ID: "w-1", Outcome: "allow", Remember: true})

	res := waitAsk(t, ch)
	if res.err != nil || res.resp.Action != FilterActionAllow || !res.resp.Remember {
		t.Errorf("Ask = %+v, %v, want the first monitor's remembered allow", res.resp, res.err)
	}
}

// Every client is told how a request ended, after it was told of the request,
// and only the connection whose answer won is told it was its own.
func TestAsk_ResolvedReachesEveryPeer(t *testing.T) {
	cases := []struct {
		name    string
		end     func(t *testing.T, server *AskServer, monitor *testPeer)
		outcome string
		self    bool
		wantErr error
	}{
		{
			name:    "allow",
			end:     func(t *testing.T, _ *AskServer, m *testPeer) { m.answer(t, "r-1", FilterActionAllow, false) },
			outcome: "allow",
			self:    true,
		},
		{
			name:    "block",
			end:     func(t *testing.T, _ *AskServer, m *testPeer) { m.answer(t, "r-1", FilterActionBlock, false) },
			outcome: "block",
			self:    true,
		},
		{
			name:    "timeout",
			end:     func(*testing.T, *AskServer, *testPeer) {},
			outcome: "timeout",
			wantErr: ErrTimeout,
		},
		{
			name:    "close",
			end:     func(_ *testing.T, server *AskServer, _ *testPeer) { _ = server.Close() },
			outcome: "cancelled",
			wantErr: ErrAskClosed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestAskServer(t, shortTempDir(t), discardLogger())
			monitor := dialPeer(t, server, AskRoleMonitor)
			observer := dialPeer(t, server, AskRoleObserver)

			ch := askAsync(server, "r-1", 400*time.Millisecond)
			monitor.expect(t, wireMsg{Type: "request", ID: "r-1"})
			observer.expect(t, wireMsg{Type: "request", ID: "r-1"})
			tc.end(t, server, monitor)

			monitor.expect(t, wireMsg{Type: "resolved", ID: "r-1", Outcome: tc.outcome, Self: tc.self})
			observer.expect(t, wireMsg{Type: "resolved", ID: "r-1", Outcome: tc.outcome})

			if res := waitAsk(t, ch); !errors.Is(res.err, tc.wantErr) {
				t.Errorf("Ask err = %v, want %v", res.err, tc.wantErr)
			}
		})
	}
}

// The deadline ends the request, not the goroutine that waits for it: an answer
// that is handled after the deadline loses, also when Ask has not ended the
// request yet.
func TestAsk_AnAnswerAfterTheDeadlineIsATimeout(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	engine, err := NewFilterEngine(&FilterConfig{DefaultAction: FilterActionAsk})
	if err != nil {
		t.Fatalf("NewFilterEngine failed: %v", err)
	}
	NewAskQueue(server, engine, time.Second)
	monitor := dialPeer(t, server, AskRoleMonitor)

	entry := &askPending{deadline: time.Now().Add(-time.Millisecond), cacheKey: decisionCacheKey("https", "example.com"), verdict: make(chan askVerdict, 1)}
	server.mu.Lock()
	server.pending["late"] = entry
	server.mu.Unlock()

	monitor.answer(t, "late", FilterActionAllow, true)
	monitor.expect(t, wireMsg{Type: "resolved", ID: "late", Outcome: "timeout"})
	if verdict := <-entry.verdict; !errors.Is(verdict.err, ErrTimeout) {
		t.Errorf("verdict = %+v, want ErrTimeout", verdict)
	}
	if got := engine.getCachedDecision(decisionCacheKey("https", "example.com")); got != "" {
		t.Errorf("cached decision = %q, want none", got)
	}
}

// Two requests for one host can be answered in quick succession. The answer
// given last is the one that is remembered, in whatever order the goroutines
// that wait for the answers run.
func TestAskQueue_RemembersTheLastDecision(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	engine, err := NewFilterEngine(&FilterConfig{DefaultAction: FilterActionAsk})
	if err != nil {
		t.Fatalf("NewFilterEngine failed: %v", err)
	}
	queue := NewAskQueue(server, engine, 10*time.Second)
	monitor := dialPeer(t, server, AskRoleMonitor)
	go func() { _, _ = io.Copy(io.Discard, monitor.conn) }()

	for i := range 300 {
		engine.ClearCache()
		first, second := fmt.Sprintf("a-%d", i), fmt.Sprintf("b-%d", i)
		var wg sync.WaitGroup
		for _, id := range []string{first, second} {
			wg.Go(func() {
				if _, err := queue.RequestApproval(&AskRequest{ID: id, Host: "example.com", cacheKey: decisionCacheKey("https", "example.com")}); err != nil {
					t.Errorf("request %s: %v", id, err)
				}
			})
		}
		waitForPending(t, server, 2)
		server.decide(nil, AskResponse{ID: first, Action: FilterActionAllow, Remember: true})
		server.decide(nil, AskResponse{ID: second, Action: FilterActionBlock, Remember: true})
		wg.Wait()
		if got := engine.getCachedDecision(decisionCacheKey("https", "example.com")); got != FilterActionBlock {
			t.Fatalf("round %d: cached decision = %q, want the last one, %q", i, got, FilterActionBlock)
		}
	}
}

// A client is told that a decision is remembered only when it is.
func TestAsk_ResolvedReportsWhetherTheDecisionIsRemembered(t *testing.T) {
	for _, cache := range []bool{true, false} {
		t.Run(fmt.Sprintf("cache_decisions=%v", cache), func(t *testing.T) {
			server := newTestAskServer(t, shortTempDir(t), discardLogger())
			engine, err := NewFilterEngine(&FilterConfig{DefaultAction: FilterActionAsk, CacheDecisions: &cache})
			if err != nil {
				t.Fatalf("NewFilterEngine failed: %v", err)
			}
			NewAskQueue(server, engine, 10*time.Second)
			monitor := dialPeer(t, server, AskRoleMonitor)

			ch := askAsync(server, "r-1", 10*time.Second)
			monitor.expect(t, wireMsg{Type: "request", ID: "r-1"})
			monitor.answer(t, "r-1", FilterActionAllow, true)
			monitor.expect(t, wireMsg{Type: "resolved", ID: "r-1", Outcome: "allow", Remember: cache, Self: true})
			if res := waitAsk(t, ch); res.err != nil || res.resp.Action != FilterActionAllow {
				t.Errorf("Ask = %+v, %v, want the allow", res.resp, res.err)
			}
		})
	}
}

// A client that connects while a request is pending is sent it once, with the
// deadline the first client was given, and can answer it.
func TestAsk_LatePeerGetsPendingRequestOnce(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	observer := dialPeer(t, server, AskRoleObserver)

	ch := askAsync(server, "l-1", 3*time.Second)
	first := observer.read(t)
	if first.Type != "request" || first.ID != "l-1" || first.Deadline.IsZero() {
		t.Fatalf("observer got %+v, want request l-1 with a deadline", first)
	}
	if left := time.Until(first.Deadline); left <= 0 || left > 3*time.Second {
		t.Errorf("deadline is %v away, want inside the 3s window", left)
	}

	time.Sleep(50 * time.Millisecond)
	late := dialPeer(t, server, AskRoleMonitor)
	replay := late.read(t)
	if replay.Type != "request" || replay.ID != "l-1" || !replay.Deadline.Equal(first.Deadline) {
		t.Errorf("late monitor got %+v, want request l-1 with deadline %v", replay, first.Deadline)
	}

	late.answer(t, "l-1", FilterActionAllow, false)
	// The next message is the resolution: the request was not sent twice.
	late.expect(t, wireMsg{Type: "resolved", ID: "l-1", Outcome: "allow", Self: true})
	observer.expect(t, wireMsg{Type: "resolved", ID: "l-1", Outcome: "allow"})
	if res := waitAsk(t, ch); res.err != nil || res.resp.Action != FilterActionAllow {
		t.Errorf("Ask = %+v, %v, want allow", res.resp, res.err)
	}
}

// The monitor shows requests in the order it gets them, so the one that
// expires first has to come first.
func TestAsk_LatePeerGetsPendingRequestsOldestFirst(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	observer := dialPeer(t, server, AskRoleObserver)

	const n = 8
	var want []string
	for i := range n {
		id := fmt.Sprintf("o-%d", i)
		askAsync(server, id, 10*time.Second)
		// The next request starts when this one is pending.
		if got := observer.read(t).ID; got != id {
			t.Fatalf("observer got request %q, want %q", got, id)
		}
		want = append(want, id)
	}

	late := dialPeer(t, server, AskRoleMonitor)
	var got []string
	for range n {
		got = append(got, late.read(t).ID)
	}
	if !slices.Equal(got, want) {
		t.Errorf("late monitor got %v, want %v", got, want)
	}
}

// failingListener fails a number of Accept calls and then reports itself
// closed. It records when each call came.
type failingListener struct {
	net.Listener
	failures int
	onClosed func()
	calls    []time.Time
}

func (l *failingListener) Accept() (net.Conn, error) {
	l.calls = append(l.calls, time.Now())
	if len(l.calls) <= l.failures {
		return nil, errors.New("too many open files")
	}
	l.onClosed()
	return nil, net.ErrClosed
}

// An Accept that fails for as long as the process has no free descriptor must
// be reported and must not become a busy loop.
func TestAskServer_AcceptErrorIsLoggedAndRetriedAfterAWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logBuf syncBuffer
		server := &AskServer{socketPath: "x.sock", logger: log.New(&logBuf, "", 0)}
		l := &failingListener{failures: 3, onClosed: func() {
			server.mu.Lock()
			server.closed = true
			server.mu.Unlock()
		}}
		server.listener = l

		server.acceptConnections()

		if len(l.calls) != l.failures+1 {
			t.Fatalf("Accept called %d times, want %d", len(l.calls), l.failures+1)
		}
		for i := 1; i < len(l.calls); i++ {
			if gap := l.calls[i].Sub(l.calls[i-1]); gap < askAcceptRetry {
				t.Errorf("retry %d came %v after the error, want at least %v", i, gap, askAcceptRetry)
			}
		}
		if got := strings.Count(logBuf.String(), "too many open files"); got != l.failures {
			t.Errorf("log = %q, want %d accept errors", logBuf.String(), l.failures)
		}
	})
}

// A client that has read the proxy's hello counts as connected, so the server
// must not send the hello before it registered the client. The held lock stops
// the registration, and the hello has to wait for it.
func TestAskServer_HelloFollowsRegistration(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())

	server.mu.Lock()
	conn, br := rawHello(t, server.SocketPath(), AskHello{Proto: AskProto, Role: AskRoleMonitor})
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	line, err := br.ReadBytes('\n')
	server.mu.Unlock()
	if err == nil {
		t.Fatalf("the proxy sent its hello before it registered the client: %q", line)
	}

	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := br.ReadBytes('\n'); err != nil {
		t.Fatalf("no hello after the registration: %v", err)
	}
	if !server.HasMonitor() {
		t.Error("the monitor was sent the hello and is not registered")
	}
}

// Every pending request is sent to a client that connects, however many there
// are: the sandbox chooses their number, and a monitor that cannot connect
// cannot answer any of them.
func TestAsk_LatePeerGetsMorePendingRequestsThanTheQueueHolds(t *testing.T) {
	var logBuf syncBuffer
	server := newTestAskServer(t, shortTempDir(t), log.New(&logBuf, "", 0))

	const n = askPeerQueueSize + 200
	server.mu.Lock()
	for i := range n {
		id := fmt.Sprintf("q-%d", i)
		line, err := encodeAskLine(wireMsg{Type: "request", ID: id})
		if err != nil {
			t.Fatal(err)
		}
		server.pending[id] = &askPending{line: line, verdict: make(chan askVerdict, 1)}
	}
	server.mu.Unlock()

	monitor := dialPeer(t, server, AskRoleMonitor)
	seen := map[string]bool{}
	for range n {
		seen[monitor.read(t).ID] = true
	}
	if len(seen) != n {
		t.Errorf("the monitor got %d different requests, want %d", len(seen), n)
	}
	if !server.HasMonitor() {
		t.Error("the monitor was disconnected")
	}
	if got := logBuf.String(); got != "" {
		t.Errorf("unexpected log: %q", got)
	}
}

// A decision line is the one thing a client sends after its hello. A line the
// proxy cannot read exactly is refused and logged, and decides nothing.
func TestAsk_RefusesMalformedDecisionLines(t *testing.T) {
	cases := []struct {
		name string
		line string
		// disconnected is set when the line costs the client its connection.
		disconnected bool
		wantLog      string
	}{
		{name: "unknown key", line: `{"id":"m-1","action":"allow","permanent":true}`, wantLog: "refused a decision line"},
		{name: "case-variant key", line: `{"id":"m-1","Action":"allow"}`, wantLog: "refused a decision line"},
		{name: "repeated key", line: `{"id":"m-1","action":"block","action":"allow"}`, wantLog: "refused a decision line"},
		{name: "trailing data", line: `{"id":"m-1","action":"allow"}{}`, wantLog: "refused a decision line"},
		{name: "null remember", line: `{"id":"m-1","action":"allow","remember":null}`, wantLog: "refused a decision line"},
		{name: "not an object", line: `"allow"`, wantLog: "refused a decision line"},
		{
			name:         "over 4 KiB",
			line:         `{"id":"m-1","action":"allow","remember":` + strings.Repeat(" ", 4096) + `false}`,
			disconnected: true,
			wantLog:      "over 4096 bytes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logBuf syncBuffer
			server := newTestAskServer(t, shortTempDir(t), log.New(&logBuf, "", 0))
			monitor := dialPeer(t, server, AskRoleMonitor)
			observer := dialPeer(t, server, AskRoleObserver)

			ch := askAsync(server, "m-1", 500*time.Millisecond)
			monitor.expect(t, wireMsg{Type: "request", ID: "m-1"})
			if _, err := io.WriteString(monitor.conn, tc.line+"\n"); err != nil {
				t.Fatalf("send: %v", err)
			}

			deadline := time.Now().Add(3 * time.Second)
			for !strings.Contains(logBuf.String(), tc.wantLog) {
				if time.Now().After(deadline) {
					t.Fatalf("refusal not logged: %q, want %q", logBuf.String(), tc.wantLog)
				}
				time.Sleep(5 * time.Millisecond)
			}
			server.mu.Lock()
			_, pending := server.pending["m-1"]
			server.mu.Unlock()
			if !pending {
				t.Fatal("a refused line resolved the request")
			}

			observer.expect(t, wireMsg{Type: "request", ID: "m-1"})
			if tc.disconnected {
				waitForAskPeers(t, server, 1)
				observer.expect(t, wireMsg{Type: "resolved", ID: "m-1", Outcome: "timeout"})
				if res := waitAsk(t, ch); !errors.Is(res.err, ErrTimeout) {
					t.Errorf("Ask err = %v, want ErrTimeout", res.err)
				}
				return
			}
			monitor.answer(t, "m-1", FilterActionBlock, false)
			observer.expect(t, wireMsg{Type: "resolved", ID: "m-1", Outcome: "block"})
			if res := waitAsk(t, ch); res.err != nil || res.resp.Action != FilterActionBlock {
				t.Errorf("Ask = %+v, %v, want the block sent after the refused line", res.resp, res.err)
			}
		})
	}
}

// An action outside allow and block is a block that is not remembered, and
// that is what every client is told: resolved never carries a verb the proxy
// did not act on.
func TestAsk_UnknownActionResolvesAsBlock(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	monitor := dialPeer(t, server, AskRoleMonitor)
	observer := dialPeer(t, server, AskRoleObserver)

	ch := askAsync(server, "u-1", 3*time.Second)
	monitor.expect(t, wireMsg{Type: "request", ID: "u-1"})
	monitor.answer(t, "u-1", "yes", true)
	monitor.expect(t, wireMsg{Type: "resolved", ID: "u-1", Outcome: "block", Self: true})
	observer.expect(t, wireMsg{Type: "request", ID: "u-1"})
	observer.expect(t, wireMsg{Type: "resolved", ID: "u-1", Outcome: "block"})

	res := waitAsk(t, ch)
	if res.err != nil || res.resp.Action != FilterActionBlock || res.resp.Remember {
		t.Errorf("Ask = %+v, %v, want block without remember", res.resp, res.err)
	}
}

// setAskWriteTimeout changes the write timeout of the servers a test starts.
func setAskWriteTimeout(t *testing.T, timeout time.Duration) {
	t.Helper()
	old := askWriteTimeout
	askWriteTimeout = timeout
	t.Cleanup(func() { askWriteTimeout = old })
}

// bigBody fills the socket buffer of a client that does not read.
var bigBody = strings.Repeat("x", 1<<20)

// A client that stops reading must cost nobody else anything: the other
// client is still sent each request and its answers count, and the window
// still ends an unanswered request. The write timeout is far above the limits
// here, so waiting for the stalled client even once fails the test.
func TestAsk_StalledPeerHoldsUpNobody(t *testing.T) {
	setAskWriteTimeout(t, time.Minute)
	const limit = 15 * time.Second

	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	dialPeer(t, server, AskRoleMonitor) // never reads
	_, dec, enc := dialAsMonitor(t, server.SocketPath())
	silent := make(chan struct{})
	go serveAsMonitor(dec, enc, func(req AskRequest) AskResponse {
		if req.ID == "silent" {
			<-silent
		}
		return allowAll(req)
	})
	t.Cleanup(func() { close(silent) })

	for i := range 4 {
		start := time.Now()
		resp, err := server.Ask(&AskRequest{ID: fmt.Sprintf("s-%d", i), Host: "example.com", Body: bigBody}, 2*limit)
		if err != nil || resp.Action != FilterActionAllow {
			t.Fatalf("request %d: %+v, %v, want the reading monitor's allow", i, resp, err)
		}
		if elapsed := time.Since(start); elapsed > limit {
			t.Fatalf("request %d took %v behind a stalled client", i, elapsed)
		}
	}

	const window = 200 * time.Millisecond
	start := time.Now()
	res := waitAsk(t, askAsync(server, "silent", window))
	if !errors.Is(res.err, ErrTimeout) {
		t.Errorf("err = %v, want ErrTimeout", res.err)
	}
	if elapsed := time.Since(start); elapsed < window {
		t.Errorf("unanswered request ended after %v, want the %v window", elapsed, window)
	}
}

func TestAsk_StalledPeerIsDisconnected(t *testing.T) {
	setAskWriteTimeout(t, 100*time.Millisecond)
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	dialPeer(t, server, AskRoleMonitor) // never reads

	_, _ = server.Ask(&AskRequest{ID: "s-1", Body: bigBody}, time.Millisecond)
	waitForAskPeers(t, server, 0)
}

// A full queue drops the client and not the message: one that missed a
// resolution would show its prompt for the rest of the session.
//
// The log can be slow, so the disconnect is not logged under the lock.
func TestAskServer_FullQueueDisconnectsThePeer(t *testing.T) {
	logger := &lockProbeLogger{}
	server := newTestAskServer(t, shortTempDir(t), logger)
	logger.mu = &server.mu
	ours, theirs := net.Pipe()
	defer func() { _ = theirs.Close() }()
	p := &askPeer{conn: ours, role: AskRoleObserver, queue: make(chan []byte, 1), dropped: make(chan struct{})}

	server.mu.Lock()
	server.peers[p] = struct{}{}
	server.enqueueLocked(p, []byte("first\n"))
	kept := len(server.peers)
	server.enqueueLocked(p, []byte("second\n"))
	left := len(server.peers)
	server.mu.Unlock()

	if kept != 1 || left != 0 {
		t.Errorf("peers = %d with a full queue and %d after the overflow, want 1 and 0", kept, left)
	}
	select {
	case <-p.dropped:
	default:
		t.Error("the peer's writer was not told to stop")
	}
	server.writers.Add(1)
	server.writePeer(p)
	if got := strings.Join(logger.lines, "\n"); !strings.Contains(got, "disconnected a observer that stopped reading") {
		t.Errorf("log = %q, want the disconnect", got)
	}
	if logger.underLock {
		t.Error("the server wrote to its log while it held the state lock")
	}
}

// lockProbeLogger records whether a line was logged while mu was held.
type lockProbeLogger struct {
	mu        *sync.Mutex
	lines     []string
	underLock bool
}

func (l *lockProbeLogger) Printf(format string, v ...any) {
	l.lines = append(l.lines, fmt.Sprintf(format, v...))
	if !l.mu.TryLock() {
		l.underLock = true
		return
	}
	l.mu.Unlock()
}

// The hello deadline ends with the hello: a client that is idle for longer
// than it stays connected.
func TestAskServer_IdlePeerOutlivesTheHelloDeadline(t *testing.T) {
	shortAskTimers(t)
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	startMonitor(t, server, allowAll)

	time.Sleep(askHelloTimeout + 200*time.Millisecond)
	if resp, err := askOnce(t, server, "i-1"); err != nil || resp.Action != FilterActionAllow {
		t.Errorf("Ask = %+v, %v, want the idle monitor's allow", resp, err)
	}
}

// Close waits for the writers, so what is queued for a client is sent before
// the process exits, and a client that does not read holds it for one write
// timeout at most.
func TestAskServer_CloseWaitsForTheWriters(t *testing.T) {
	setAskWriteTimeout(t, time.Second)
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	dialPeer(t, server, AskRoleObserver) // never reads
	server.mu.Lock()
	var stalled *askPeer
	for p := range server.peers {
		stalled = p
	}
	server.enqueueLocked(stalled, []byte(bigBody))
	server.mu.Unlock()

	start := time.Now()
	_ = server.Close()
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("Close took %v with a client that does not read", elapsed)
	}
	// A writer closes its connection as the last thing it does.
	if err := stalled.conn.SetDeadline(time.Now()); !errors.Is(err, net.ErrClosed) {
		t.Errorf("the writer was still at work after Close: %v", err)
	}
}

// The limit is on Close as a whole. A client that reads slowly, but fast
// enough that no single write times out, must not hold it for each message.
func TestAskServer_CloseIsBoundedBehindASlowClient(t *testing.T) {
	const timeout = 500 * time.Millisecond
	setAskWriteTimeout(t, timeout)
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	slow := dialPeer(t, server, AskRoleObserver)
	line := []byte(bigBody)
	const messages = 60
	server.mu.Lock()
	for p := range server.peers {
		for range messages {
			server.enqueueLocked(p, line)
		}
	}
	server.mu.Unlock()
	go func() {
		for {
			if _, err := io.CopyN(io.Discard, slow.conn, int64(len(line))); err != nil {
				return
			}
			time.Sleep(timeout / 5)
		}
	}()

	start := time.Now()
	_ = server.Close()
	// Sending every message would take messages * timeout / 5, 12 timeouts.
	if elapsed := time.Since(start); elapsed > 4*timeout {
		t.Errorf("Close took %v with a write timeout of %v", elapsed, timeout)
	}
}

// The sandbox chooses how many requests are open when the session ends. A
// client that reads is told of each one, also when they are more than its
// queue holds.
func TestAskServer_CloseCancelsMoreRequestsThanTheQueueHolds(t *testing.T) {
	var logBuf syncBuffer
	server := newTestAskServer(t, shortTempDir(t), log.New(&logBuf, "", 0))
	monitor := dialPeer(t, server, AskRoleMonitor)

	const n = askPeerQueueSize + 200
	server.mu.Lock()
	for i := range n {
		server.pending[fmt.Sprintf("c-%d", i)] = &askPending{verdict: make(chan askVerdict, 1)}
	}
	server.mu.Unlock()

	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = server.Close()
	}()
	seen := map[string]bool{}
	for range n {
		msg := monitor.read(t)
		if msg.Type != "resolved" || msg.Outcome != "cancelled" {
			t.Fatalf("message = %+v, want a cancellation", msg)
		}
		seen[msg.ID] = true
	}
	<-closed
	if len(seen) != n {
		t.Errorf("the monitor was told of %d cancelled requests, want %d", len(seen), n)
	}
	if got := logBuf.String(); got != "" {
		t.Errorf("unexpected log: %q", got)
	}
}

func TestAskServer_CloseRefusesAPeerInTheHandshake(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	// The first client only proves that the second one, dialed before it, has
	// been accepted.
	conn, br := rawHello(t, server.SocketPath(), nil)
	dialPeer(t, server, AskRoleMonitor)
	_ = server.Close()

	if err := json.NewEncoder(conn).Encode(AskHello{Proto: AskProto, Role: AskRoleMonitor}); err != nil {
		t.Fatalf("send: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if line, err := br.ReadBytes('\n'); len(line) != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("a client that finished its hello after Close read %q, %v, want EOF", line, err)
	}
	if server.HasMonitor() {
		t.Error("a client was registered after Close")
	}
}

// An Ask that races Close is cancelled by it or refused, and never waits for
// its window. The goroutines that poll HasMonitor contend for the server's
// lock: without them an Ask that checked closed and registered in two steps
// would nearly always get the lock back before Close.
func TestAsk_RacingCloseReturnsAtOnce(t *testing.T) {
	for range 20 {
		server := newTestAskServer(t, shortTempDir(t), discardLogger())
		dialPeer(t, server, AskRoleObserver)

		start, stop := make(chan struct{}), make(chan struct{})
		for range 4 {
			go func() {
				for {
					select {
					case <-stop:
						return
					default:
						server.HasMonitor()
					}
				}
			}()
		}
		results := make(chan error, 32)
		for i := range cap(results) {
			go func() {
				<-start
				_, err := server.Ask(&AskRequest{ID: fmt.Sprint(i)}, time.Minute)
				results <- err
			}()
		}
		close(start)
		// Close while some requests are registered and others are on the way.
		waitForPending(t, server, 1)
		_ = server.Close()
		close(stop)

		for range cap(results) {
			select {
			case err := <-results:
				if !errors.Is(err, ErrAskClosed) {
					t.Fatalf("err = %v, want ErrAskClosed", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("an Ask that raced Close waits for its window")
			}
		}
	}
}

func TestAsk_AfterCloseReturnsAtOnce(t *testing.T) {
	server := newTestAskServer(t, shortTempDir(t), discardLogger())
	dialPeer(t, server, AskRoleMonitor)
	_ = server.Close()

	start := time.Now()
	res := waitAsk(t, askAsync(server, "c-1", 3*time.Second))
	if !errors.Is(res.err, ErrAskClosed) {
		t.Errorf("err = %v, want ErrAskClosed", res.err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Ask on a closed server took %v", elapsed)
	}
}

func TestReadAskMessage(t *testing.T) {
	deadline := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	long := strings.Repeat("a", 100<<10)
	input := strings.Join([]string{
		`{"type":"request","id":"1","method":"GET","url":"https://example.com/` + long + `","host":"example.com","path":"/","deadline":"2026-12-28T10:00:00Z"}`,
		`{"type":"resolved","id":"1","outcome":"timeout","remember":false,"self":false}`,
		`{"type":"rename","id":"1"}`,
	}, "\n") + "\n"
	br := bufio.NewReader(strings.NewReader(input))

	msg, err := ReadAskMessage(br)
	if err != nil || msg.Request == nil || msg.Resolved != nil {
		t.Fatalf("first message = %+v, %v, want a request", msg, err)
	}
	if msg.Request.ID != "1" || !msg.Request.Deadline.Equal(deadline) || !strings.HasSuffix(msg.Request.URL, long) {
		t.Errorf("request lost a field: id %q, deadline %v, url of %d bytes", msg.Request.ID, msg.Request.Deadline, len(msg.Request.URL))
	}

	msg, err = ReadAskMessage(br)
	if err != nil || msg.Resolved == nil || msg.Request != nil {
		t.Fatalf("second message = %+v, %v, want a resolution", msg, err)
	}
	if want := (AskResolved{ID: "1", Outcome: AskOutcomeTimeout}); *msg.Resolved != want {
		t.Errorf("resolved = %+v, want %+v", *msg.Resolved, want)
	}

	if _, err := ReadAskMessage(br); err == nil || !strings.Contains(err.Error(), `"rename"`) {
		t.Errorf("unknown type: err = %v, want it named", err)
	}
	if _, err := ReadAskMessage(br); !errors.Is(err, io.EOF) {
		t.Errorf("end of stream: err = %v, want io.EOF", err)
	}
}
