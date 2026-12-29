package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"devsandbox/internal/proxy"
)

// runAskManager runs m until the test ends and returns its event stream.
func runAskManager(t *testing.T, m *askManager) <-chan askEvent {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run returned %v on shutdown", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("Run did not return after shutdown")
		}
	})
	return m.Events()
}

// nextAskEvent returns the next event of the stream.
func nextAskEvent(t *testing.T, events <-chan askEvent) askEvent {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("the event stream closed")
		}
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("no event within 5s")
	}
	return askEvent{}
}

// awaitAskEvent skips events until match accepts one.
func awaitAskEvent(t *testing.T, events <-chan askEvent, what string, match func(askEvent) bool) askEvent {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("the event stream closed before %s", what)
			}
			if match(ev) {
				return ev
			}
		case <-timeout:
			t.Fatalf("no %s within 5s", what)
		}
	}
}

func sessionEvent(name string, connected bool) func(askEvent) bool {
	return func(ev askEvent) bool {
		return ev.Kind == askEventSession && ev.Session.Name == name && ev.Connected == connected
	}
}

func requestEvent(id string) func(askEvent) bool {
	return func(ev askEvent) bool { return ev.Kind == askEventRequest && ev.Request.ID == id }
}

// askInBackground sends one request to server and delivers its outcome.
func askInBackground(server *proxy.AskServer, id string, timeout time.Duration) <-chan askResult {
	result := make(chan askResult, 1)
	go func() {
		resp, err := server.Ask(&proxy.AskRequest{ID: id, Method: "GET", Host: "example.com"}, timeout)
		result <- askResult{resp: resp, err: err}
	}()
	return result
}

type askResult struct {
	resp proxy.AskResponse
	err  error
}

func awaitAskResult(t *testing.T, result <-chan askResult) askResult {
	t.Helper()
	select {
	case r := <-result:
		return r
	case <-time.After(5 * time.Second):
		t.Fatal("the request did not end within 5s")
	}
	return askResult{}
}

// fakeAskProxy listens on socketPath, completes the proxy side of the hello
// on each connection and hands it to serve. It returns the number of
// connections accepted so far.
func fakeAskProxy(t *testing.T, socketPath string, session *proxy.AskSession, serve func(conn net.Conn)) *atomic.Int32 {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(socketPath), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	var accepted atomic.Int32
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				defer func() { _ = conn.Close() }()
				if session == nil {
					return
				}
				if _, err := bufio.NewReader(conn).ReadBytes('\n'); err != nil {
					return
				}
				if err := json.NewEncoder(conn).Encode(proxy.AskHello{Proto: proxy.AskProto, Role: proxy.AskRoleProxy, Session: session}); err != nil {
					return
				}
				serve(conn)
			}()
		}
	}()
	return &accepted
}

func TestAskManager_FindsTheSessionsOfOneSandboxAndRoutesDecisions(t *testing.T) {
	root := shortTempDir(t)
	first := startAskSession(t, root, "first", os.Getpid())
	second := startAskSession(t, root, "second", os.Getppid())

	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	events := runAskManager(t, m)

	connected := map[string]proxy.AskSession{}
	for len(connected) < 2 {
		ev := awaitAskEvent(t, events, "session event", func(ev askEvent) bool { return ev.Kind == askEventSession && ev.Connected })
		connected[ev.Session.Name] = ev.Session
	}
	if got, want := connected["first"].PID, os.Getpid(); got != want {
		t.Errorf("first session pid = %d, want %d", got, want)
	}
	if got, want := connected["second"].PID, os.Getppid(); got != want {
		t.Errorf("second session pid = %d, want %d", got, want)
	}

	firstResult := askInBackground(first, "first-1", 5*time.Second)
	secondResult := askInBackground(second, "second-1", 5*time.Second)

	// Both requests are open before either is answered, so a decision that
	// went to the wrong session would be seen.
	for seen := 0; seen < 2; seen++ {
		ev := awaitAskEvent(t, events, "request event", func(ev askEvent) bool { return ev.Kind == askEventRequest })
		wantSession := strings.TrimSuffix(ev.Request.ID, "-1")
		if ev.Session.Name != wantSession {
			t.Errorf("request %s came with session %q", ev.Request.ID, ev.Session.Name)
		}
	}
	if err := m.Decide("second-1", proxy.FilterActionBlock, true); err != nil {
		t.Fatalf("Decide(second-1): %v", err)
	}
	if err := m.Decide("first-1", proxy.FilterActionAllow, false); err != nil {
		t.Fatalf("Decide(first-1): %v", err)
	}

	if r := awaitAskResult(t, firstResult); r.err != nil || r.resp.Action != proxy.FilterActionAllow || r.resp.Remember {
		t.Errorf("first session got %+v, %v, want allow", r.resp, r.err)
	}
	if r := awaitAskResult(t, secondResult); r.err != nil || r.resp.Action != proxy.FilterActionBlock || !r.resp.Remember {
		t.Errorf("second session got %+v, %v, want block and remember", r.resp, r.err)
	}

	resolved := map[string]bool{}
	for len(resolved) < 2 {
		ev := awaitAskEvent(t, events, "resolution", func(ev askEvent) bool { return ev.Kind == askEventResolved })
		if !ev.Resolved.Self {
			t.Errorf("resolution of %s does not name this monitor as the one that answered", ev.Resolved.ID)
		}
		resolved[ev.Resolved.ID] = true
	}
}

func TestAskManager_FindsASessionThatStartsLater(t *testing.T) {
	root := shortTempDir(t)
	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	events := runAskManager(t, m)

	// Several scans pass with no ask socket directory at all.
	time.Sleep(50 * time.Millisecond)

	late := startAskSession(t, root, "late", os.Getpid())
	awaitAskEvent(t, events, "connection of the late session", sessionEvent("late", true))

	_ = late.Close()
	awaitAskEvent(t, events, "disconnection of the late session", sessionEvent("late", false))

	// A session that replaces it is followed too.
	startAskSession(t, root, "later", os.Getppid())
	awaitAskEvent(t, events, "connection of the later session", sessionEvent("later", true))
}

func TestAskManager_AllAskRootsFindsASandboxCreatedLater(t *testing.T) {
	base := shortTempDir(t)
	m := newAskManager(allAskRoots(base), proxy.AskRoleMonitor, 10*time.Millisecond)
	events := runAskManager(t, m)

	for i, name := range []string{"one", "two"} {
		root := filepath.Join(base, name)
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		// Different pids only because both servers live in this process.
		startAskSession(t, root, name, []int{os.Getpid(), os.Getppid()}[i])
		awaitAskEvent(t, events, "connection of "+name, sessionEvent(name, true))
	}
}

func TestAskManager_UnknownIDSendsNothing(t *testing.T) {
	root := shortTempDir(t)
	server := startAskSession(t, root, "only", os.Getpid())

	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	events := runAskManager(t, m)
	awaitAskEvent(t, events, "connection", sessionEvent("only", true))

	result := askInBackground(server, "real", 300*time.Millisecond)
	awaitAskEvent(t, events, "the request", requestEvent("real"))

	err := m.Decide("other", proxy.FilterActionAllow, true)
	if !errors.Is(err, errAskUnknownRequest) {
		t.Fatalf("Decide(other) = %v, want errAskUnknownRequest", err)
	}

	// The open request got no answer: it ends by its own deadline.
	if r := awaitAskResult(t, result); r.err == nil {
		t.Errorf("the request was answered with %+v after a decision on another id", r.resp)
	}

	// Once resolved, its id is unknown too.
	awaitAskEvent(t, events, "the resolution", func(ev askEvent) bool { return ev.Kind == askEventResolved && ev.Resolved.ID == "real" })
	if err := m.Decide("real", proxy.FilterActionAllow, false); !errors.Is(err, errAskUnknownRequest) {
		t.Errorf("Decide on a resolved request = %v, want errAskUnknownRequest", err)
	}
}

// A killed proxy sends no resolution. The manager ends each open request
// itself before it reports the session gone, so no consumer keeps one.
func TestAskManager_CancelsOpenRequestsOfADisconnectedSession(t *testing.T) {
	root := shortTempDir(t)
	session := proxy.AskSession{ID: "proj:7", Name: "killed", Project: "/work/proj", PID: 7}
	lines := strings.Join([]string{
		`{"type":"request","id":"b","method":"GET","host":"b.example.com","deadline":"2026-12-28T10:00:00Z"}`,
		`{"type":"request","id":"a","method":"GET","host":"a.example.com","deadline":"2026-12-28T10:00:00Z"}`,
		`{"type":"request","id":"c","method":"GET","host":"c.example.com","deadline":"2026-12-28T10:00:00Z"}`,
		`{"type":"resolved","id":"c","outcome":"allow","remember":false,"self":false}`,
	}, "\n") + "\n"
	fakeAskProxy(t, proxy.AskSessionSocketPath(root, 7), &session, func(conn net.Conn) {
		_, _ = conn.Write([]byte(lines))
	})

	m := newAskSocketManager(proxy.AskSessionSocketPath(root, 7), proxy.AskRoleMonitor)
	done := make(chan error, 1)
	go func() { done <- m.Run(context.Background()) }()

	type seen struct {
		kind      askEventKind
		id        string
		outcome   proxy.AskOutcome
		connected bool
		lost      bool
	}
	var got []seen
	for ev := range m.Events() {
		s := seen{kind: ev.Kind, connected: ev.Connected}
		if ev.Session != session {
			t.Errorf("event %+v does not name the session", ev)
		}
		switch ev.Kind {
		case askEventRequest:
			s.id = ev.Request.ID
		case askEventResolved:
			s.id, s.outcome, s.lost = ev.Resolved.ID, ev.Resolved.Outcome, ev.Lost
			if ev.Resolved.Self {
				t.Errorf("resolution of %s claims this monitor answered", s.id)
			}
		}
		got = append(got, s)
	}
	want := []seen{
		{kind: askEventSession, connected: true},
		{kind: askEventRequest, id: "b"},
		{kind: askEventRequest, id: "a"},
		{kind: askEventRequest, id: "c"},
		{kind: askEventResolved, id: "c", outcome: proxy.AskOutcomeAllow},
		{kind: askEventResolved, id: "a", outcome: proxy.AskOutcomeCancelled, lost: true},
		{kind: askEventResolved, id: "b", outcome: proxy.AskOutcomeCancelled, lost: true},
		{kind: askEventSession},
	}
	if len(got) != len(want) {
		t.Fatalf("events = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d = %+v, want %+v", i, got[i], want[i])
		}
	}

	// A manager of one socket ends with its session.
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v, want nil after the session disconnected", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after its one session disconnected")
	}
	if err := m.Decide("a", proxy.FilterActionAllow, false); !errors.Is(err, errAskUnknownRequest) {
		t.Errorf("Decide on a cancelled request = %v, want errAskUnknownRequest", err)
	}
}

func TestAskManager_SocketPathErrors(t *testing.T) {
	root := shortTempDir(t)

	t.Run("nothing listens", func(t *testing.T) {
		m := newAskSocketManager(filepath.Join(root, "absent.sock"), proxy.AskRoleMonitor)
		done := make(chan error, 1)
		go func() { done <- m.Run(context.Background()) }()
		for ev := range m.Events() {
			t.Errorf("unexpected event %+v", ev)
		}
		if err := <-done; err == nil || !strings.Contains(err.Error(), "failed to connect to ask server") {
			t.Errorf("Run = %v, want a connect error", err)
		}
	})

	t.Run("peer is not a proxy", func(t *testing.T) {
		socketPath := filepath.Join(root, "1.sock")
		fakeAskProxy(t, socketPath, nil, nil)
		m := newAskSocketManager(socketPath, proxy.AskRoleMonitor)
		done := make(chan error, 1)
		go func() { done <- m.Run(context.Background()) }()
		for ev := range m.Events() {
			t.Errorf("unexpected event %+v", ev)
		}
		if err := <-done; err == nil || !strings.Contains(err.Error(), socketPath+": no hello from a devsandbox proxy of this version") {
			t.Errorf("Run = %v, want the refused hello", err)
		}
	})
}

// A file named like a session socket that no proxy of this build answers on
// is reported once, not dialed for ever, and left in place. One failed hello
// is not enough: a session that shuts down as it is dialed looks the same.
func TestAskManager_RemembersAPeerThatFailsTheHello(t *testing.T) {
	root := shortTempDir(t)
	socketPath := proxy.AskSessionSocketPath(root, os.Getppid())
	accepted := fakeAskProxy(t, socketPath, nil, nil)

	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	events := runAskManager(t, m)

	ev := nextAskEvent(t, events)
	if ev.Kind != askEventError || !strings.HasPrefix(ev.Message, "Refused a connection to "+socketPath+": ") {
		t.Fatalf("first event = %+v, want the refusal", ev)
	}

	// The scan goes on past the refused socket to a session it can serve.
	startAskSession(t, root, "good", os.Getpid())
	if ev := nextAskEvent(t, events); !sessionEvent("good", true)(ev) {
		t.Fatalf("second event = %+v, want the good session", ev)
	}

	time.Sleep(100 * time.Millisecond)
	if got := accepted.Load(); got != askMaxHelloFailures {
		t.Errorf("refused socket dialed %d times, want %d", got, askMaxHelloFailures)
	}
	select {
	case ev := <-events:
		t.Errorf("unexpected event %+v after the refusal was reported", ev)
	default:
	}
	if _, err := os.Lstat(socketPath); err != nil {
		t.Errorf("the manager unlinked a socket it does not own: %v", err)
	}
}

// A session of an older build still listens on ask.sock. The manager cannot
// serve it: it says so once and leaves the socket to its owner.
func TestAskManager_ReportsALiveLegacySocketOnce(t *testing.T) {
	root := shortTempDir(t)
	legacyPath := proxy.LegacyAskSocketPath(root)
	accepted := fakeAskProxy(t, legacyPath, nil, nil)

	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	events := runAskManager(t, m)

	ev := nextAskEvent(t, events)
	if ev.Kind != askEventError || !strings.Contains(ev.Message, "older devsandbox build listens on "+legacyPath) {
		t.Fatalf("first event = %+v, want the older-build message naming %s", ev, legacyPath)
	}

	// Many rescans later the socket has been dialed once and reported once.
	time.Sleep(150 * time.Millisecond)
	select {
	case ev := <-events:
		t.Errorf("unexpected event %+v after the legacy socket was reported", ev)
	default:
	}
	if got := accepted.Load(); got != 1 {
		t.Errorf("legacy socket dialed %d times, want 1", got)
	}
	if _, err := os.Lstat(legacyPath); err != nil {
		t.Errorf("the manager unlinked a socket it does not own: %v", err)
	}
}

// A request carries a URL of any length. A reader with a line cap would lose
// the connection, and with it every later request of that session.
func TestAskManager_ReadsARequestLineOver64KiB(t *testing.T) {
	root := shortTempDir(t)
	session := proxy.AskSession{ID: "proj:7", Name: "long", Project: "/work/proj", PID: 7}
	longURL := "https://example.com/" + strings.Repeat("a", 100*1024)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	fakeAskProxy(t, proxy.AskSessionSocketPath(root, 7), &session, func(conn net.Conn) {
		enc := json.NewEncoder(conn)
		for _, req := range []proxy.AskRequest{{ID: "long", URL: longURL}, {ID: "after"}} {
			line := struct {
				Type string `json:"type"`
				proxy.AskRequest
			}{Type: "request", AskRequest: req}
			if err := enc.Encode(line); err != nil {
				return
			}
		}
		<-hold
	})

	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	events := runAskManager(t, m)

	ev := awaitAskEvent(t, events, "the long request", requestEvent("long"))
	if ev.Request.URL != longURL {
		t.Errorf("url has %d bytes, want %d", len(ev.Request.URL), len(longURL))
	}
	if ev := nextAskEvent(t, events); !requestEvent("after")(ev) {
		t.Errorf("event after the long request = %+v, want request after", ev)
	}
}

// deadSocket leaves a socket file at path that nothing listens on.
func deadSocket(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = listener.Close()
}

// The manager dials a path again after its connection ended, after nothing
// answered on it, and after a refused socket there was replaced: a session can
// drop a monitor and live on, and pids are used again.
func TestAskManager_DialsTheSamePathAgain(t *testing.T) {
	t.Run("after a disconnect", func(t *testing.T) {
		root := shortTempDir(t)
		first := startAskSession(t, root, "first", os.Getpid())
		m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
		events := runAskManager(t, m)
		awaitAskEvent(t, events, "the first connection", sessionEvent("first", true))
		_ = first.Close()
		startAskSession(t, root, "second", os.Getpid())
		awaitAskEvent(t, events, "the second connection", sessionEvent("second", true))
	})

	t.Run("after a dead socket", func(t *testing.T) {
		root := shortTempDir(t)
		deadSocket(t, proxy.AskSessionSocketPath(root, os.Getpid()))
		m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
		events := runAskManager(t, m)
		time.Sleep(50 * time.Millisecond)
		startAskSession(t, root, "only", os.Getpid())
		if ev := nextAskEvent(t, events); !sessionEvent("only", true)(ev) {
			t.Errorf("first event = %+v, want the session", ev)
		}
	})

	t.Run("after a refused socket is gone", func(t *testing.T) {
		root := shortTempDir(t)
		path := proxy.AskSessionSocketPath(root, os.Getpid())
		fakeAskProxy(t, path, nil, nil)
		m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
		events := runAskManager(t, m)
		awaitAskEvent(t, events, "the refusal", func(ev askEvent) bool { return ev.Kind == askEventError })
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		startAskSession(t, root, "only", os.Getpid())
		awaitAskEvent(t, events, "the session at the same path", sessionEvent("only", true))
	})

	// No scan sees the path missing when the socket is replaced between two.
	t.Run("after a refused socket is replaced between scans", func(t *testing.T) {
		root := shortTempDir(t)
		fakeAskProxy(t, proxy.AskSessionSocketPath(root, os.Getpid()), nil, nil)
		ctx, cancel := context.WithCancel(context.Background())
		m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, time.Hour)
		defer m.conns.Wait()
		defer cancel()
		scan := func() {
			if err := m.scan(ctx); err != nil {
				t.Fatal(err)
			}
		}

		refused := false
		for deadline := time.Now().Add(5 * time.Second); !refused; {
			if time.Now().After(deadline) {
				t.Fatal("the socket was not refused within 5s")
			}
			scan()
			select {
			case ev := <-m.Events():
				refused = ev.Kind == askEventError
			case <-time.After(20 * time.Millisecond):
			}
		}

		startAskSession(t, root, "only", os.Getpid())
		scan()
		awaitAskEvent(t, m.Events(), "the session at the same path", sessionEvent("only", true))
	})

	t.Run("after the sandbox of a refused socket is gone", func(t *testing.T) {
		root := shortTempDir(t)
		var removed atomic.Bool
		roots := func() ([]string, error) {
			if removed.Load() {
				return nil, nil
			}
			return []string{root}, nil
		}
		fakeAskProxy(t, proxy.AskSessionSocketPath(root, os.Getpid()), nil, nil)
		events := runAskManager(t, newAskManager(roots, proxy.AskRoleMonitor, 10*time.Millisecond))
		awaitAskEvent(t, events, "the refusal", func(ev askEvent) bool { return ev.Kind == askEventError })
		removed.Store(true)
		if err := os.RemoveAll(filepath.Join(root, "logs")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		startAskSession(t, root, "only", os.Getpid())
		removed.Store(false)
		awaitAskEvent(t, events, "the session of the sandbox created again", sessionEvent("only", true))
	})
}

// A stopped session accepts the connection and says nothing. It is served
// once it runs again, however long it was silent.
func TestAskManager_RetriesASessionThatDoesNotAnswer(t *testing.T) {
	t.Parallel() // waits out the 5s hello deadline
	root := shortTempDir(t)
	session := proxy.AskSession{ID: "proj:7", Name: "slow", Project: "/work/proj", PID: 7}
	path := proxy.AskSessionSocketPath(root, 7)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for i := 0; ; i++ {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			if i > 0 {
				_ = json.NewEncoder(conn).Encode(proxy.AskHello{Proto: proxy.AskProto, Role: proxy.AskRoleProxy, Session: &session})
			}
		}
	}()

	events := runAskManager(t, newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond))
	timeout := time.After(20 * time.Second)
	for i, want := range []func(askEvent) bool{
		func(ev askEvent) bool {
			return ev.Kind == askEventError && strings.Contains(ev.Message, path+" does not answer, trying again")
		},
		sessionEvent("slow", true),
	} {
		select {
		case ev := <-events:
			if !want(ev) {
				t.Fatalf("event %d = %+v, want the report and then the session", i, ev)
			}
		case <-timeout:
			t.Fatalf("no event %d within 20s", i)
		}
	}
}

// A socket that cannot be dialed is not a dead one: the session behind it is
// alive and gets no monitor, so the user is told, once.
func TestAskManager_ReportsASocketItCannotDial(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can dial a socket of any mode")
	}
	root := shortTempDir(t)
	path := startAskSession(t, root, "only", os.Getpid()).SocketPath()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}

	events := runAskManager(t, newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond))
	if ev := nextAskEvent(t, events); ev.Kind != askEventError || !strings.Contains(ev.Message, path) {
		t.Fatalf("first event = %+v, want the failed dial of %s", ev, path)
	}
	select {
	case ev := <-events:
		t.Errorf("unexpected event %+v while the dial still fails", ev)
	case <-time.After(100 * time.Millisecond):
	}

	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if ev := nextAskEvent(t, events); !sessionEvent("only", true)(ev) {
		t.Errorf("event = %+v, want the session", ev)
	}
}

func TestAskManager_ReportsALegacySocketItCannotDial(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can dial a socket of any mode")
	}
	root := shortTempDir(t)
	legacyPath := proxy.LegacyAskSocketPath(root)
	fakeAskProxy(t, legacyPath, nil, nil)
	if err := os.Chmod(legacyPath, 0); err != nil {
		t.Fatal(err)
	}

	events := runAskManager(t, newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond))
	if ev := nextAskEvent(t, events); ev.Kind != askEventError || !strings.Contains(ev.Message, legacyPath+", trying again") {
		t.Fatalf("first event = %+v, want the failed dial of %s", ev, legacyPath)
	}
	select {
	case ev := <-events:
		t.Errorf("unexpected event %+v while the dial still fails", ev)
	case <-time.After(100 * time.Millisecond):
	}

	if err := os.Chmod(legacyPath, 0o600); err != nil {
		t.Fatal(err)
	}
	if ev := nextAskEvent(t, events); ev.Kind != askEventError || !strings.Contains(ev.Message, "older devsandbox build listens on "+legacyPath) {
		t.Errorf("event = %+v, want the older-build message", ev)
	}
}

// A path that is too long for a socket fails a dial with EINVAL and not with
// "no such file". A sandbox with such a name has no legacy socket to report.
func TestAskManager_ReportsNoLegacySocketForALongSandboxName(t *testing.T) {
	root := filepath.Join(shortTempDir(t), strings.Repeat("x", 150))
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	events := runAskManager(t, newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond))
	select {
	case ev := <-events:
		t.Errorf("unexpected event %+v for a sandbox with no socket", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

// One sandbox whose socket directory cannot be read costs the others nothing.
func TestAskManager_ReportsAnUnreadableDirectoryOnce(t *testing.T) {
	bad, good := shortTempDir(t), shortTempDir(t)
	dir := proxy.AskSocketDir(bad)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	startAskSession(t, good, "good", os.Getpid())

	roots := func() ([]string, error) { return []string{bad, good}, nil }
	events := runAskManager(t, newAskManager(roots, proxy.AskRoleMonitor, 10*time.Millisecond))
	if ev := nextAskEvent(t, events); ev.Kind != askEventError || !strings.Contains(ev.Message, dir) {
		t.Errorf("first event = %+v, want the unreadable directory", ev)
	}
	if ev := nextAskEvent(t, events); !sessionEvent("good", true)(ev) {
		t.Errorf("second event = %+v, want the session of the other sandbox", ev)
	}
	select {
	case ev := <-events:
		t.Errorf("unexpected event %+v", ev)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestAskManager_RootsErrors(t *testing.T) {
	boom := errors.New("cannot list the sandboxes")

	t.Run("on the first scan it ends Run", func(t *testing.T) {
		m := newAskManager(func() ([]string, error) { return nil, boom }, proxy.AskRoleMonitor, 10*time.Millisecond)
		done := make(chan error, 1)
		go func() { done <- m.Run(context.Background()) }()
		for ev := range m.Events() {
			t.Errorf("unexpected event %+v", ev)
		}
		if err := <-done; !errors.Is(err, boom) {
			t.Errorf("Run = %v, want the error of the source", err)
		}
	})

	t.Run("on a later scan it is reported and the scan goes on", func(t *testing.T) {
		root := shortTempDir(t)
		startAskSession(t, root, "first", os.Getpid())
		var failing atomic.Bool
		roots := func() ([]string, error) {
			if failing.Load() {
				return nil, boom
			}
			return []string{root}, nil
		}
		events := runAskManager(t, newAskManager(roots, proxy.AskRoleMonitor, 10*time.Millisecond))
		awaitAskEvent(t, events, "the first session", sessionEvent("first", true))

		failing.Store(true)
		if ev := nextAskEvent(t, events); ev.Kind != askEventError || !strings.Contains(ev.Message, boom.Error()) {
			t.Fatalf("event = %+v, want the failed scan", ev)
		}
		select {
		case ev := <-events:
			t.Errorf("unexpected event %+v while the scan still fails", ev)
		case <-time.After(100 * time.Millisecond):
		}

		startAskSession(t, root, "second", os.Getppid())
		failing.Store(false)
		if ev := nextAskEvent(t, events); !sessionEvent("second", true)(ev) {
			t.Errorf("event = %+v, want the session that started meanwhile", ev)
		}
	})
}

func TestAskManager_ReportsAMalformedMessage(t *testing.T) {
	root := shortTempDir(t)
	session := proxy.AskSession{ID: "proj:7", Name: "bad", Project: "/work/proj", PID: 7}
	path := proxy.AskSessionSocketPath(root, 7)
	fakeAskProxy(t, path, &session, func(conn net.Conn) { _, _ = conn.Write([]byte("not json\n")) })

	events := runAskManager(t, newAskSocketManager(path, proxy.AskRoleMonitor))
	awaitAskEvent(t, events, "the connection", sessionEvent("bad", true))
	if ev := nextAskEvent(t, events); ev.Kind != askEventError || ev.Session != session || !strings.HasPrefix(ev.Message, "Connection error: ") {
		t.Errorf("event = %+v, want the connection error of the session", ev)
	}
	awaitAskEvent(t, events, "the disconnect", sessionEvent("bad", false))
}

// Run ends on a cancel although nobody takes its events.
func TestAskManager_CancelEndsRunWithAStalledConsumer(t *testing.T) {
	root := shortTempDir(t)
	server := startAskSession(t, root, "only", os.Getpid())
	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()

	for limit := time.Now().Add(5 * time.Second); !server.HasMonitor(); time.Sleep(time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal("the manager did not connect")
		}
	}
	askInBackground(server, "r1", time.Minute)
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("Run = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not end")
	}
}

// A consumer that stops reading is one nobody can count on. The manager then
// stops reading its socket, so the proxy disconnects it and blocks requests at
// once. Decide still works in the meantime, and a consumer that reads again
// gets the end of what it was shown, the session, and the open requests again.
func TestAskManager_AStalledConsumerIsDisconnectedAndServedAgain(t *testing.T) {
	t.Parallel() // waits out the proxy's 5s write timeout
	root := shortTempDir(t)
	server := startAskSession(t, root, "only", os.Getpid())
	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	events := runAskManager(t, m)
	awaitAskEvent(t, events, "the connection", sessionEvent("only", true))

	shown := askInBackground(server, "shown", time.Minute)
	awaitAskEvent(t, events, "the request", requestEvent("shown"))
	open := askInBackground(server, "open", time.Minute)
	awaitAskEvent(t, events, "the request", requestEvent("open"))

	// From here on nobody reads events. The body fills the socket buffer.
	go func() {
		_, _ = server.Ask(&proxy.AskRequest{ID: "big", Body: strings.Repeat("x", 4<<20)}, time.Minute)
	}()
	go func() {
		_, _ = server.Ask(&proxy.AskRequest{ID: "big2", Body: strings.Repeat("x", 4<<20)}, time.Minute)
	}()
	if err := m.Decide("shown", proxy.FilterActionAllow, false); err != nil {
		t.Errorf("Decide with a stalled consumer: %v", err)
	}
	if r := awaitAskResult(t, shown); r.err != nil || r.resp.Action != proxy.FilterActionAllow {
		t.Errorf("the proxy got %+v, %v, want allow", r.resp, r.err)
	}
	for limit := time.Now().Add(30 * time.Second); server.HasMonitor(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(limit) {
			t.Fatal("the proxy still counts the stalled monitor")
		}
	}
	if _, err := server.Ask(&proxy.AskRequest{ID: "late"}, time.Minute); !errors.Is(err, proxy.ErrNoMonitor) {
		t.Errorf("Ask with a stalled monitor = %v, want ErrNoMonitor", err)
	}

	awaitAskEvent(t, events, "the end of the open request", func(ev askEvent) bool {
		return ev.Kind == askEventResolved && ev.Resolved.ID == "open" && ev.Resolved.Outcome == proxy.AskOutcomeCancelled
	})
	awaitAskEvent(t, events, "the disconnect", sessionEvent("only", false))
	awaitAskEvent(t, events, "the new connection", sessionEvent("only", true))
	awaitAskEvent(t, events, "the open request again", requestEvent("open"))
	if err := m.Decide("open", proxy.FilterActionBlock, false); err != nil {
		t.Errorf("Decide after the new connection: %v", err)
	}
	// The manager blocks on the other replayed requests, not on this answer.
	if r := awaitAskResult(t, open); r.err != nil || r.resp.Action != proxy.FilterActionBlock {
		t.Errorf("the proxy got %+v, %v, want block", r.resp, r.err)
	}
}
