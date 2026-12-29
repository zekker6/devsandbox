package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
	"unicode"

	"devsandbox/internal/proxy"
	"devsandbox/internal/sandbox"
)

func TestAskJSONLine_Golden(t *testing.T) {
	session := proxy.AskSession{ID: "proj-0a1b2c3d:42", Name: "proj", Project: "/work/proj", PID: 42}
	withPane := session
	withPane.Pane = "w1:p2"
	deadline := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resolved := func(outcome proxy.AskOutcome, remember, self bool) askEvent {
		return askEvent{Kind: askEventResolved, Session: session, Resolved: &proxy.AskResolved{ID: "r1", Outcome: outcome, Remember: remember, Self: self}}
	}

	cases := []struct {
		name string
		line any
		want string
	}{
		{"hello", askJSONHello(), `{"type":"hello","schema":1}`},
		{
			"session connected", askJSONEvent(askEvent{Kind: askEventSession, Session: withPane, Connected: true}),
			`{"type":"session","state":"connected","session":"proj-0a1b2c3d:42","name":"proj","project":"/work/proj","pid":42,"pane":"w1:p2"}`,
		},
		{
			"session disconnected, no pane", askJSONEvent(askEvent{Kind: askEventSession, Session: session}),
			`{"type":"session","state":"disconnected","session":"proj-0a1b2c3d:42","name":"proj","project":"/work/proj","pid":42}`,
		},
		{
			"request", askJSONEvent(askEvent{Kind: askEventRequest, Session: session, Request: &proxy.AskRequest{
				ID: "r1", Method: "POST", URL: "https://example.com/a", Host: "example.com", Path: "/a",
				Headers: map[string]string{"Content-Type": "text/plain", "Accept": "*/*"}, Body: "hi", Deadline: deadline,
			}}),
			`{"type":"request","id":"r1","session":"proj-0a1b2c3d:42","method":"POST","url":"https://example.com/a","host":"example.com","path":"/a","headers":{"Accept":"*/*","Content-Type":"text/plain"},"body":"hi","deadline":"2026-12-28T12:00:00Z"}`,
		},
		{
			"request with no headers and no body", askJSONEvent(askEvent{Kind: askEventRequest, Session: session, Request: &proxy.AskRequest{
				ID: "r2", Method: "CONNECT", URL: "example.com:443", Host: "example.com", Deadline: deadline,
			}}),
			`{"type":"request","id":"r2","session":"proj-0a1b2c3d:42","method":"CONNECT","url":"example.com:443","host":"example.com","path":"","headers":{},"body":"","deadline":"2026-12-28T12:00:00Z"}`,
		},
		{
			"resolved by self", askJSONEvent(resolved(proxy.AskOutcomeAllow, true, true)),
			`{"type":"resolved","id":"r1","session":"proj-0a1b2c3d:42","outcome":"allow","remember":true,"by":"self"}`,
		},
		{
			"resolved by other", askJSONEvent(resolved(proxy.AskOutcomeBlock, false, false)),
			`{"type":"resolved","id":"r1","session":"proj-0a1b2c3d:42","outcome":"block","remember":false,"by":"other"}`,
		},
		{
			"timeout is by proxy", askJSONEvent(resolved(proxy.AskOutcomeTimeout, false, false)),
			`{"type":"resolved","id":"r1","session":"proj-0a1b2c3d:42","outcome":"timeout","remember":false,"by":"proxy"}`,
		},
		{
			"cancelled is by proxy", askJSONEvent(resolved(proxy.AskOutcomeCancelled, false, false)),
			`{"type":"resolved","id":"r1","session":"proj-0a1b2c3d:42","outcome":"cancelled","remember":false,"by":"proxy"}`,
		},
		{
			"error with no session", askJSONEvent(askEvent{Kind: askEventError, Message: "boom"}),
			`{"type":"error","message":"boom"}`,
		},
		{
			"error of a session", askJSONEvent(askEvent{Kind: askEventError, Session: session, Message: "boom"}),
			`{"type":"error","message":"boom","session":"proj-0a1b2c3d:42"}`,
		},
		{
			"error of a decision", askJSONError{Type: "error", Message: "boom", ID: "r1"},
			`{"type":"error","message":"boom","id":"r1"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := encodeAskJSONLine(tc.line)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want+"\n" {
				t.Errorf("line =\n%s\nwant\n%s", got, tc.want)
			}
		})
	}
}

// The raw line can be shown on a host terminal, so it holds no rune a
// terminal acts on, and a JSON decoder still returns what the sandbox sent.
func TestEncodeAskJSONLine_EscapesControlAndFormatRunes(t *testing.T) {
	const hostile = "a\x1b[2Jb\x7fc\u009bd\u202ee\U000e0001f"
	req := &proxy.AskRequest{
		ID: "r1", Method: "GET", Host: "example.com",
		URL: "https://example.com/" + hostile, Path: "/" + hostile,
		Headers: map[string]string{"X-Test": hostile}, Body: hostile,
		Deadline: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC),
	}
	line, err := encodeAskJSONLine(askJSONEvent(askEvent{Kind: askEventRequest, Request: req}))
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range strings.TrimSuffix(string(line), "\n") {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			t.Errorf("raw %U at byte %d of %q", r, i, line)
		}
	}

	var got askJSONRequest
	if err := json.Unmarshal(line, &got); err != nil {
		t.Fatalf("the line does not decode: %v", err)
	}
	if got.URL != req.URL || got.Path != req.Path || got.Headers["X-Test"] != hostile || got.Body != hostile {
		t.Errorf("decoded %+v, want the original strings", got)
	}
}

// jsonHarness runs the JSON front end over one real ask session.
type jsonHarness struct {
	server *proxy.AskServer
	out    *syncBuffer
	stdin  *io.PipeWriter
	done   chan error
}

func startJSONMonitor(t *testing.T) *jsonHarness {
	t.Helper()
	root := shortTempDir(t)
	h := &jsonHarness{
		server: startAskSession(t, root, "only", os.Getpid()),
		out:    &syncBuffer{},
		done:   make(chan error, 1),
	}
	stdin, stdinWriter := io.Pipe()
	h.stdin = stdinWriter

	ctx, cancel := context.WithCancel(context.Background())
	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	go func() { h.done <- serveAskJSON(ctx, m, stdin, h.out) }()
	t.Cleanup(func() {
		cancel()
		_ = stdinWriter.Close()
		select {
		case err := <-h.done:
			if err != nil {
				t.Errorf("serveAskJSON returned %v on shutdown", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("serveAskJSON did not return after shutdown")
		}
	})
	h.awaitLines(t, `"state":"connected"`, 1)
	return h
}

func (h *jsonHarness) send(t *testing.T, line string) {
	t.Helper()
	if _, err := io.WriteString(h.stdin, line+"\n"); err != nil {
		t.Fatal(err)
	}
}

// awaitLines waits until the output holds n lines with fragment.
func (h *jsonHarness) awaitLines(t *testing.T, fragment string, n int) {
	t.Helper()
	waitForOutput(t, h.out, fragment, func(s string) bool { return strings.Count(s, fragment) >= n })
}

func TestServeAskJSON_HelloIsTheFirstLine(t *testing.T) {
	h := startJSONMonitor(t)
	if first, _, _ := strings.Cut(h.out.String(), "\n"); first != `{"type":"hello","schema":1}` {
		t.Errorf("first line = %s", first)
	}
}

func TestServeAskJSON_ValidDecisions(t *testing.T) {
	cases := []struct {
		name, line   string
		wantAction   proxy.FilterAction
		wantRemember bool
		wantResolved string
	}{
		{"allow", `{"id":"r1","action":"allow","remember":false}`, proxy.FilterActionAllow, false, `"outcome":"allow","remember":false,"by":"self"`},
		{"allow with no remember key", `{"id":"r1","action":"allow"}`, proxy.FilterActionAllow, false, `"outcome":"allow","remember":false,"by":"self"`},
		{"JSON white space around", " \t" + `{"id":"r1","action":"allow"}` + " \r", proxy.FilterActionAllow, false, `"outcome":"allow","remember":false,"by":"self"`},
		{"block and remember", `{"id":"r1","action":"block","remember":true}`, proxy.FilterActionBlock, true, `"outcome":"block","remember":true,"by":"self"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startJSONMonitor(t)
			result := askInBackground(h.server, "r1", 5*time.Second)
			h.awaitLines(t, `"type":"request","id":"r1"`, 1)
			h.send(t, tc.line)

			r := awaitAskResult(t, result)
			if r.err != nil || r.resp.Action != tc.wantAction || r.resp.Remember != tc.wantRemember {
				t.Errorf("the proxy got %+v, %v", r.resp, r.err)
			}
			h.awaitLines(t, tc.wantResolved, 1)
			if out := h.out.String(); strings.Contains(out, `"type":"error"`) {
				t.Errorf("unexpected error line:\n%s", out)
			}
		})
	}
}

func TestServeAskJSON_RefusedDecisionLines(t *testing.T) {
	cases := []struct{ name, line string }{
		{"unknown key", `{"id":"r1","action":"allow","permanent":true}`},
		{"case-variant key", `{"id":"r1","Action":"allow"}`},
		{"repeated key", `{"id":"r1","action":"block","action":"allow"}`},
		{"trailing data", `{"id":"r1","action":"allow"} {}`},
		{"unknown action", `{"id":"r1","action":"ask"}`},
		{"empty action", `{"id":"r1"}`},
		{"null remember", `{"id":"r1","action":"allow","remember":null}`},
		{"unknown id", `{"id":"r2","action":"allow"}`},
		{"array", `["r1","allow"]`},
		{"null", `null`},
		{"not json", `allow r1`},
		{"vertical tab before", "\v" + `{"id":"r1","action":"allow"}`},
		{"vertical tab after", `{"id":"r1","action":"allow"}` + "\v"},
		{"no-break space before", "\u00a0" + `{"id":"r1","action":"allow"}`},
		{"no-break space after", `{"id":"r1","action":"allow"}` + "\u00a0"},
		{"only a vertical tab", "\v"},
	}

	h := startJSONMonitor(t)
	result := askInBackground(h.server, "r1", 500*time.Millisecond)
	h.awaitLines(t, `"type":"request","id":"r1"`, 1)

	for i, tc := range cases {
		h.send(t, tc.line)
		waitForOutput(t, h.out, "error line for "+tc.name, func(s string) bool { return strings.Count(s, `"type":"error"`) == i+1 })
	}
	if out := h.out.String(); !strings.Contains(out, `"type":"error","message":"No open request with this id","id":"r2"`) {
		t.Errorf("no error line names the unknown id:\n%s", out)
	}

	// No line was a decision: the request ends by its own deadline.
	if r := awaitAskResult(t, result); r.err == nil {
		t.Errorf("a refused line answered the request: %+v", r.resp)
	}
	h.awaitLines(t, `"outcome":"timeout","remember":false,"by":"proxy"`, 1)
}

func TestServeAskJSON_StdinEOFKeepsTheStream(t *testing.T) {
	h := startJSONMonitor(t)
	if err := h.stdin.Close(); err != nil {
		t.Fatal(err)
	}

	result := askInBackground(h.server, "r1", 200*time.Millisecond)
	h.awaitLines(t, `"type":"request","id":"r1"`, 1)
	if r := awaitAskResult(t, result); r.err == nil {
		t.Errorf("the request was answered with %+v", r.resp)
	}
	h.awaitLines(t, `"by":"proxy"`, 1)
	select {
	case err := <-h.done:
		t.Fatalf("the stream ended on stdin EOF: %v", err)
	default:
	}
}

// failAfterWriter accepts ok writes and fails the ones after.
type failAfterWriter struct{ ok int }

func (w *failAfterWriter) Write(p []byte) (int, error) {
	if w.ok == 0 {
		return 0, errors.New("broken pipe")
	}
	w.ok--
	return len(p), nil
}

func TestServeAskJSON_StdoutWriteErrorEndsTheStream(t *testing.T) {
	for _, ok := range []int{0, 1} {
		root := shortTempDir(t)
		startAskSession(t, root, "only", os.Getpid())
		m := newAskManager(fixedAskRoots(root), proxy.AskRoleObserver, 10*time.Millisecond)

		done := make(chan error, 1)
		go func() { done <- serveAskJSON(context.Background(), m, nil, &failAfterWriter{ok: ok}) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "broken pipe") {
				t.Errorf("after %d good writes: err = %v, want the write error", ok, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("after %d good writes: the stream did not end", ok)
		}
	}
}

// A consumer that stops reading and keeps the pipe open blocks the write. A
// shutdown must not wait for it.
func TestServeAskJSON_CancelEndsABlockedStream(t *testing.T) {
	root := shortTempDir(t)
	startAskSession(t, root, "only", os.Getpid())
	m := newAskManager(fixedAskRoots(root), proxy.AskRoleObserver, 10*time.Millisecond)
	stdout, stdoutWriter := io.Pipe()
	defer func() { _ = stdout.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveAskJSON(ctx, m, nil, stdoutWriter) }()
	if _, err := stdout.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	// The rest of the hello line is not read, so the write stays blocked.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serveAskJSON = %v, want nil after a cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveAskJSON did not end while its stdout was blocked")
	}
}

// failOnWriter fails the write of a line that holds fragment.
type failOnWriter struct{ fragment string }

func (w failOnWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.fragment) {
		return 0, errors.New("broken pipe")
	}
	return len(p), nil
}

func TestServeAskJSON_StdinEdges(t *testing.T) {
	const decision = `{"id":"r1","action":"allow"}`

	t.Run("a last line with no newline is a decision", func(t *testing.T) {
		h := startJSONMonitor(t)
		result := askInBackground(h.server, "r1", 5*time.Second)
		h.awaitLines(t, `"type":"request","id":"r1"`, 1)
		if _, err := io.WriteString(h.stdin, decision); err != nil {
			t.Fatal(err)
		}
		_ = h.stdin.Close()
		if r := awaitAskResult(t, result); r.err != nil || r.resp.Action != proxy.FilterActionAllow {
			t.Errorf("the proxy got %+v, %v, want allow", r.resp, r.err)
		}
	})

	t.Run("a blank line is skipped", func(t *testing.T) {
		h := startJSONMonitor(t)
		h.send(t, "")
		h.send(t, "  ")
		h.send(t, "not json")
		h.awaitLines(t, `"type":"error"`, 1)
		if out := h.out.String(); strings.Count(out, `"type":"error"`) != 1 {
			t.Errorf("a blank line got an error line:\n%s", out)
		}
	})

	t.Run("a read error is reported", func(t *testing.T) {
		m := newAskManager(fixedAskRoots(shortTempDir(t)), proxy.AskRoleMonitor, 10*time.Millisecond)
		out := &syncBuffer{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { _ = serveAskJSON(ctx, m, iotest.ErrReader(errors.New("stdin is gone")), out) }()
		waitForOutput(t, out, "the read error", func(s string) bool {
			return strings.Contains(s, `"type":"error","message":"Failed to read stdin`) && strings.Contains(s, "stdin is gone")
		})
	})

	// The rest of the line is not known, so the part that came is no decision.
	t.Run("a line that a read error cuts off decides nothing", func(t *testing.T) {
		server := startAskSession(t, shortTempDir(t), "only", os.Getpid())
		m := newAskSocketManager(server.SocketPath(), proxy.AskRoleMonitor)
		out := &syncBuffer{}
		in, stdin := io.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() { _ = serveAskJSON(ctx, m, in, out) }()
		waitForOutput(t, out, "session line", func(s string) bool { return strings.Contains(s, `"state":"connected"`) })

		result := askInBackground(server, "r1", 500*time.Millisecond)
		waitForOutput(t, out, "request", func(s string) bool { return strings.Contains(s, `"type":"request","id":"r1"`) })
		if _, err := io.WriteString(stdin, decision); err != nil {
			t.Fatal(err)
		}
		_ = stdin.CloseWithError(errors.New("stdin is gone"))
		waitForOutput(t, out, "the read error", func(s string) bool { return strings.Contains(s, "stdin is gone") })
		if r := awaitAskResult(t, result); !errors.Is(r.err, proxy.ErrTimeout) {
			t.Errorf("the proxy got %+v, %v, want no decision", r.resp, r.err)
		}
	})

	t.Run("a failed error line ends the command", func(t *testing.T) {
		m := newAskManager(fixedAskRoots(shortTempDir(t)), proxy.AskRoleMonitor, 10*time.Millisecond)
		done := make(chan error, 1)
		go func() {
			done <- serveAskJSON(context.Background(), m, strings.NewReader("not json\n"), failOnWriter{`"type":"error"`})
		}()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "broken pipe") {
				t.Errorf("err = %v, want the write error", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("the command did not end after a failed write")
		}
	})
}

// unreadableStdin fails the test when something reads it.
type unreadableStdin struct{ t *testing.T }

func (r unreadableStdin) Read([]byte) (int, error) {
	r.t.Error("stdin was read with --observe")
	return 0, io.EOF
}

func TestProxyMonitorCmd_ObserveIsAnObserverAndDoesNotReadStdin(t *testing.T) {
	root := shortTempDir(t)
	server := startAskSession(t, root, "only", os.Getpid())
	out := &syncBuffer{}

	cmd := newProxyMonitorCmd()
	cmd.SetArgs([]string{"--json", "--observe", server.SocketPath()})
	cmd.SetIn(unreadableStdin{t})
	cmd.SetOut(out)
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()
	waitForOutput(t, out, "session line", func(s string) bool { return strings.Contains(s, `"state":"connected"`) })

	if _, err := server.Ask(&proxy.AskRequest{ID: "r1", Method: "GET", Host: "example.com"}, 200*time.Millisecond); !errors.Is(err, proxy.ErrTimeout) {
		t.Errorf("Ask = %v, want a request that waited for its deadline", err)
	}
	if server.HasMonitor() {
		t.Error("the --observe connection counts as a monitor")
	}
	waitForOutput(t, out, "request and resolution", func(s string) bool {
		return strings.Contains(s, `"type":"request","id":"r1"`) && strings.Contains(s, `"by":"proxy"`)
	})

	// With a socket path the command ends when that session does.
	_ = server.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("proxy monitor --json --observe = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the command did not end with its session")
	}
}

// SIGTERM ends the command with status 0 even when its consumer has stopped
// reading.
func TestProxyMonitorCmd_SIGTERMEndsABlockedJSONStream(t *testing.T) {
	server := startAskSession(t, shortTempDir(t), "only", os.Getpid())
	stdout, stdoutWriter := io.Pipe()
	defer func() { _ = stdout.Close() }()

	cmd := newProxyMonitorCmd()
	cmd.SetArgs([]string{"--json", "--observe", server.SocketPath()})
	cmd.SetOut(stdoutWriter)
	done := make(chan error, 1)
	go func() { done <- cmd.Execute() }()

	// The signal handler is installed before the first line is written.
	if _, err := stdout.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("err = %v, want nil after SIGTERM", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SIGTERM did not end the command while its stdout was blocked")
	}
}

func TestProxyMonitorCmd_FlagUsageErrors(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"observe without json", []string{"--observe"}, "--observe requires --json"},
		{"project with a socket path", []string{"--json", "--project", "/x/1.sock"}, "--project cannot be used with a socket path"},
		{"empty socket path", []string{""}, "the socket path is empty"},
		{"empty socket path with json", []string{"--json", ""}, "the socket path is empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newProxyMonitorCmd()
			cmd.SetArgs(tc.args)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

// jsonMonitorHost points the host configuration at an empty home and makes a
// project directory the working directory. It returns the sandbox base and
// the project's sandbox root.
func jsonMonitorHost(t *testing.T) (base, projectRoot string) {
	t.Helper()
	home := shortTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, ".local", "state"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local", "share"))

	project := filepath.Join(home, "p")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(project)
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	base = sandbox.SandboxBasePath(home)
	projectRoot, err = sandbox.ResolveSandboxRoot(base, cwd)
	if err != nil {
		t.Fatal(err)
	}
	return base, projectRoot
}

// connectedSessions runs m for a while and returns the names of the sessions
// it connected to.
func connectedSessions(t *testing.T, m *askManager, want int) map[string]bool {
	t.Helper()
	events := runAskManager(t, m)
	names := map[string]bool{}
	for len(names) < want {
		names[awaitAskEvent(t, events, "session", func(ev askEvent) bool { return ev.Kind == askEventSession && ev.Connected }).Session.Name] = true
	}
	// Several more scans, so a session outside the scope would be seen.
	for timeout := time.After(100 * time.Millisecond); ; {
		select {
		case ev := <-events:
			if ev.Kind == askEventSession && ev.Connected {
				names[ev.Session.Name] = true
			}
			continue
		case <-timeout:
		}
		return names
	}
}

func TestJSONAskManager_ProjectLimitsDiscovery(t *testing.T) {
	base, projectRoot := jsonMonitorHost(t)
	otherRoot := filepath.Join(base, "other-00000000")
	for _, root := range []string{projectRoot, otherRoot} {
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	startAskSession(t, projectRoot, "mine", os.Getpid())
	startAskSession(t, otherRoot, "other", os.Getppid())

	all, err := jsonAskManager(nil, monitorOptions{json: true}, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if got := connectedSessions(t, all, 2); !got["mine"] || !got["other"] {
		t.Errorf("without --project: sessions = %v, want both", got)
	}

	scoped, err := jsonAskManager(nil, monitorOptions{json: true, project: true}, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if got := connectedSessions(t, scoped, 1); !got["mine"] || got["other"] {
		t.Errorf("with --project: sessions = %v, want only the project's", got)
	}
}

// The terminal UI reads no project file either: one that does not parse would
// stop it. Without a terminal it fails after it found the sandbox root.
func TestProxyMonitorCmd_TerminalUIIgnoresTheProjectConfig(t *testing.T) {
	jsonMonitorHost(t)
	if err := os.WriteFile(".devsandbox.toml", []byte("[[[ not toml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = stdin
	t.Cleanup(func() {
		os.Stdin = old
		_ = stdin.Close()
	})

	cmd := newProxyMonitorCmd()
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "requires an interactive terminal") {
		t.Errorf("Execute = %v, want the missing-terminal error", err)
	}
}

// The project file is sandbox-writable. It must not decide whether the host
// monitor starts, or where it looks for sessions.
func TestJSONAskManager_IgnoresTheProjectConfig(t *testing.T) {
	_, projectRoot := jsonMonitorHost(t)
	if err := os.MkdirAll(projectRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	startAskSession(t, projectRoot, "mine", os.Getpid())

	for name, content := range map[string]string{
		"unparsable":        "[[[ not toml\n",
		"another base_path": "[sandbox]\nbase_path = \"/nonexistent\"\n",
	} {
		if err := os.WriteFile(".devsandbox.toml", []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, project := range []bool{false, true} {
			m, err := jsonAskManager(nil, monitorOptions{json: true, project: project}, 10*time.Millisecond)
			if err != nil {
				t.Fatalf("%s, project=%v: %v", name, project, err)
			}
			if got := connectedSessions(t, m, 1); !got["mine"] {
				t.Errorf("%s, project=%v: sessions = %v", name, project, got)
			}
		}
	}
}
