package hcproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"devsandbox/internal/herdrproxy"
)

// stubCore is a fake herdr-core: one reply per request line, built by respond.
type stubCore struct {
	path string

	mu       sync.Mutex
	received []request
	respond  func(req request) any
}

func newStubCore(t *testing.T, dir string) *stubCore {
	t.Helper()
	s := &stubCore{path: filepath.Join(dir, "core.sock")}
	l, err := net.Listen("unix", s.path)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return s
}

func (s *stubCore) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	for {
		line, err := herdrproxy.ReadLine(r)
		if err != nil {
			return
		}
		var req request
		if json.Unmarshal(line, &req) != nil {
			return
		}
		s.mu.Lock()
		s.received = append(s.received, req)
		respond := s.respond
		s.mu.Unlock()
		reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": respond(req)})
		if herdrproxy.WriteLine(conn, reply) != nil {
			return
		}
	}
}

func (s *stubCore) methods() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.received {
		out = append(out, r.Method)
	}
	return out
}

type proxyFixture struct {
	*filterFixture
	core       *stubCore
	listenPath string
}

func newProxyFixture(t *testing.T) *proxyFixture {
	t.Helper()
	// Socket paths must stay inside sun_path, which the sandbox TMPDIR exceeds.
	dir, err := os.MkdirTemp("/tmp", "hc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	ff := newFilterFixture(t)
	core := newStubCore(t, dir)
	cfg := ff.filter.cfg
	cfg.Lookup = nil // the proxy's own lookup, through the stub core

	f := &proxyFixture{filterFixture: ff, core: core, listenPath: filepath.Join(dir, "proxy.sock")}
	p := New(core.path, f.listenPath, cfg)
	if err := p.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = p.Stop() })
	return f
}

func (f *proxyFixture) dial(t *testing.T) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.Dial("unix", f.listenPath)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	return c, bufio.NewReader(c)
}

func roundTrip(t *testing.T, c net.Conn, r *bufio.Reader, line string) string {
	t.Helper()
	if err := herdrproxy.WriteLine(c, []byte(line)); err != nil {
		t.Fatalf("write: %v", err)
	}
	reply, err := herdrproxy.ReadLine(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(reply)
}

// TestProxyLaunchThenFollow drives the launcher's sequence on one connection:
// run, then wait and rm against the terminal the core reports.
func TestProxyLaunchThenFollow(t *testing.T) {
	f := newProxyFixture(t)
	parent := testTerminal
	var launched Terminal
	f.core.respond = func(req request) any {
		if req.Method == methodRun {
			var p runForward
			_ = json.Unmarshal(req.Params, &p)
			launched = Terminal{Address: "t8", Argv: p.Argv, Parent: &parent}
		}
		return launched
	}

	c, r := f.dial(t)
	if reply := roundTrip(t, c, r, f.runLine(t, nil)); !strings.Contains(reply, `"address":"t8"`) {
		t.Fatalf("run reply = %s", reply)
	}
	for _, method := range []string{methodWait, methodRm} {
		params := map[string]any{"caller": testTerminal, "terminal": "t8"}
		if reply := roundTrip(t, c, r, requestLine(t, method, params)); strings.Contains(reply, "hc-proxy") {
			t.Fatalf("%s on the launched terminal was denied: %s", method, reply)
		}
	}
	// Each follow-up is preceded by the proxy's own ownership lookup.
	want := []string{methodRun, methodGet, methodWait, methodGet, methodRm}
	if got := f.core.methods(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("upstream saw %v, want %v", got, want)
	}
}

func TestProxyDeniedRequestNeverReachesUpstream(t *testing.T) {
	f := newProxyFixture(t)
	f.core.respond = func(request) any { return Terminal{Address: "t3", Argv: []string{"claude"}} }

	c, r := f.dial(t)
	reply := roundTrip(t, c, r, requestLine(t, "terminal.read", map[string]any{"terminal": "t3"}))
	if !strings.Contains(reply, `"kind":"forbidden"`) || !strings.Contains(reply, `"id":1`) {
		t.Errorf("denial = %s, want a forbidden error for id 1", reply)
	}
	if got := f.core.methods(); len(got) != 0 {
		t.Errorf("upstream saw %v for a denied request", got)
	}

	// A kill of the user's own terminal reaches upstream only as the lookup.
	reply = roundTrip(t, c, r, requestLine(t, methodKill, map[string]any{"caller": testTerminal, "terminal": "t3"}))
	if !strings.Contains(reply, "not launched by this session") {
		t.Errorf("kill reply = %s", reply)
	}
	if got := f.core.methods(); len(got) != 1 || got[0] != methodGet {
		t.Errorf("upstream saw %v, want only the ownership lookup", got)
	}
}

func TestProxyUpstreamUnreachable(t *testing.T) {
	f := newProxyFixture(t)
	if err := os.Remove(f.core.path); err != nil {
		t.Fatal(err)
	}
	c, r := f.dial(t)
	if reply := roundTrip(t, c, r, f.runLine(t, nil)); !strings.Contains(reply, "upstream unreachable") {
		t.Errorf("reply = %s", reply)
	}
}

// TestProxyStopInterruptsWait pins that a terminal.wait blocked on the core
// does not hold Stop up.
func TestProxyStopInterruptsWait(t *testing.T) {
	f := newProxyFixture(t)
	parent := testTerminal
	block := make(chan struct{})
	t.Cleanup(func() { close(block) })
	f.launch(t, "t8")
	f.core.respond = func(req request) any {
		if req.Method == methodWait {
			<-block
		}
		return Terminal{Address: "t8", Argv: f.terminals["t8"].Argv, Parent: &parent}
	}
	p := New(f.core.path, f.listenPath+"2", f.filter.cfg)
	p.filter.cfg.Lookup = p.lookup
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("unix", f.listenPath+"2")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	line := requestLine(t, methodWait, map[string]any{"caller": testTerminal, "terminal": "t8"})
	if err := herdrproxy.WriteLine(c, []byte(line)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)

	done := make(chan error, 1)
	go func() { done <- p.Stop() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Stop: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return while a wait was in flight")
	}
}
