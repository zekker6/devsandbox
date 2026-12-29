package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"devsandbox/internal/proxy"
	"devsandbox/internal/termsafe"
)

// A proxy listens on its own per-session socket and the monitor dials it. The
// monitor must establish that whatever answered is a proxy of this build
// before it shows a single prompt, and must leave every socket file alone.

// startAskSession starts the ask server of a launch whose devsandbox pid is
// pid. A server removes sibling sockets of dead pids at start, so the pid has
// to be one of a live process.
func startAskSession(t *testing.T, root, name string, pid int) *proxy.AskServer {
	t.Helper()
	server, err := proxy.NewAskServer(root, proxy.AskSession{
		ID:      fmt.Sprintf("%s:%d", filepath.Base(root), pid),
		Name:    name,
		Project: "/work/" + name,
		PID:     pid,
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatalf("NewAskServer(%s): %v", name, err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return server
}

// startDirMonitor runs the monitor over root and presses key at every prompt
// it draws, once the prompt takes keys. It stops with the test.
func startDirMonitor(t *testing.T, root string, key byte) *syncBuffer {
	t.Helper()
	out := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	keys := make(chan askKey, 10)
	go func() {
		for ctx.Err() == nil {
			text := out.String()
			if strings.Count(text, "Decision: ") == strings.Count(text, "✓ ")+strings.Count(text, "✗ ") {
				time.Sleep(time.Millisecond)
				continue
			}
			time.Sleep(askKeyGuard + 50*time.Millisecond)
			select {
			case keys <- pressed(key):
			case <-ctx.Done():
			}
		}
	}()
	done := make(chan error, 1)
	m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
	go func() { done <- serveMonitor(ctx, out, m, keys) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serveMonitor returned %v on shutdown", err)
			}
		case <-time.After(3 * time.Second):
			t.Error("serveMonitor did not return after shutdown")
		}
	})
	return out
}

// askThroughMonitor waits until the monitor has dialed server, then sends one
// request and returns the monitor's answer.
func askThroughMonitor(t *testing.T, server *proxy.AskServer, id string) proxy.FilterAction {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !server.HasMonitor() {
		if time.Now().After(deadline) {
			t.Fatalf("the monitor did not dial %s within 5s", server.SocketPath())
		}
		time.Sleep(5 * time.Millisecond)
	}
	resp, err := server.Ask(&proxy.AskRequest{ID: id, Method: "GET", Host: "example.com"}, 5*time.Second)
	if err != nil {
		t.Fatalf("request %s: %v", id, err)
	}
	return resp.Action
}

// The monitor serves every session of the project, and neither the sessions
// nor the monitor have to start in an order.
func TestServeMonitor_ServesEverySessionOfTheProject(t *testing.T) {
	root := shortTempDir(t)
	first := startAskSession(t, root, "first", os.Getpid())
	second := startAskSession(t, root, "second", os.Getppid())

	out := startDirMonitor(t, root, 'a')

	if got := askThroughMonitor(t, first, "first-1"); got != proxy.FilterActionAllow {
		t.Errorf("first session got %q, want allow", got)
	}
	if got := askThroughMonitor(t, second, "second-1"); got != proxy.FilterActionAllow {
		t.Errorf("second session got %q, want allow", got)
	}
	for _, want := range []string{"Session connected: first (/work/first)", "Session connected: second (/work/second)"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
	}
}

func TestServeMonitor_ServesASessionThatStartsLater(t *testing.T) {
	root := shortTempDir(t)
	startDirMonitor(t, root, 'b')

	// Several scans pass with no ask socket directory at all.
	time.Sleep(50 * time.Millisecond)

	first := startAskSession(t, root, "late", os.Getpid())
	if got := askThroughMonitor(t, first, "late-1"); got != proxy.FilterActionBlock {
		t.Errorf("late session got %q, want block", got)
	}

	// A session that ends and one that replaces it are both followed.
	_ = first.Close()
	second := startAskSession(t, root, "later", os.Getppid())
	if got := askThroughMonitor(t, second, "later-1"); got != proxy.FilterActionBlock {
		t.Errorf("later session got %q, want block", got)
	}
}

// The monitor draws sandbox-supplied bytes on a raw-mode terminal. An escape
// sequence in any request field, or in an error that quotes what the peer
// sent, could clear the screen and repaint the prompt over a different host -
// so nothing the peer chose may reach the terminal as a control character.

// terminalLines splits monitor output into lines and fails on any control or
// format rune inside one. The CRLF terminators are the monitor's own.
func terminalLines(t *testing.T, out string) []string {
	t.Helper()
	lines := strings.Split(out, "\r\n")
	for i, line := range lines {
		if termsafe.HasControlRune(line) {
			t.Errorf("line %d reaches the terminal with a control rune: %q", i, line)
		}
	}
	return lines
}

func TestDisplayRequest_EscapesEveryField(t *testing.T) {
	req := &proxy.AskRequest{
		ID:      "7\x1b[2J",
		Method:  "GET\x1b[H",
		Host:    "api.example.com\x1b[2J\x1b[Hevil.example.com",
		Path:    "/v1/\xc2\x9b2J\xe2\x80\xaetxt.exe",
		Headers: map[string]string{"X-Trick\x1b[1A": "\x1b]0;pwned\a"},
		Body:    "\x1b[31mpayload\x1b[0m\r\n",
	}

	var buf bytes.Buffer
	displayRequest(&buf, proxy.AskSession{Name: "proj", Project: "/work/proj"}, req)
	lines := terminalLines(t, buf.String())

	for _, want := range []string{`7\x1b[2J`, `GET\x1b[H`, `\x1b[2J\x1b[Hevil`, `\u009b2J\u202etxt`, `X-Trick\x1b[1A: \x1b]0;pwned\a`, `\x1b[31mpayload`} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("output lacks the escaped form %q:\n%s", want, buf.String())
		}
	}

	width := utf8.RuneCountInString(lines[0])
	for i, line := range lines {
		if line == "" {
			continue
		}
		if got := utf8.RuneCountInString(line); got != width {
			t.Errorf("line %d is %d runes wide, want %d: %q", i, got, width, line)
		}
	}
}

func TestDisplayRequest_TruncatesByRune(t *testing.T) {
	req := &proxy.AskRequest{
		ID:     "1",
		Method: "POST",
		Host:   strings.Repeat("日", 80),
		Path:   "/" + strings.Repeat("\x1b", 80),
		Body:   strings.Repeat("é", 200),
	}

	var buf bytes.Buffer
	displayRequest(&buf, proxy.AskSession{Name: "proj", Project: "/work/proj"}, req)
	lines := terminalLines(t, buf.String())

	if !utf8.ValidString(buf.String()) {
		t.Error("output is not valid UTF-8: a field was cut inside a sequence")
	}
	width := utf8.RuneCountInString(lines[0])
	for i, line := range lines {
		if line == "" {
			continue
		}
		if got := utf8.RuneCountInString(line); got != width {
			t.Errorf("line %d is %d runes wide, want %d: %q", i, got, width, line)
		}
	}
	if !strings.Contains(buf.String(), "...") {
		t.Error("an over-long field was not marked as truncated")
	}
}

// The session a request belongs to is shown with it. The name is a label the
// launch chose and the project is a path, so both are escaped like a request
// field.
func TestDisplayRequest_ShowsTheSessionEscaped(t *testing.T) {
	session := proxy.AskSession{ID: "proj-0a1b2c3d:42", Name: "proj\x1b[2J", Project: "/work/\xc2\x9bproj\xe2\x80\xae", PID: 42}
	req := &proxy.AskRequest{ID: "1", Method: "GET", Host: "example.com", Path: "/"}

	var buf bytes.Buffer
	displayRequest(&buf, session, req)
	lines := terminalLines(t, buf.String())

	if want := `Session: proj\x1b[2J (/work/\u009bproj\u202e)`; !strings.Contains(buf.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, buf.String())
	}
	width := utf8.RuneCountInString(lines[0])
	for i, line := range lines {
		if line == "" {
			continue
		}
		if got := utf8.RuneCountInString(line); got != width {
			t.Errorf("line %d is %d runes wide, want %d: %q", i, got, width, line)
		}
	}
}

// promptHarness runs the prompt loop over an event stream the test writes,
// and records the decisions the loop sends.
type promptHarness struct {
	out       *syncBuffer
	keys      chan askKey
	events    chan askEvent
	decisions chan proxy.AskResponse
}

var promptSession = proxy.AskSession{ID: "proj-0a1b2c3d:42", Name: "proj", Project: "/work/proj", PID: 42}

func startPrompter(t *testing.T, guard time.Duration) *promptHarness {
	t.Helper()
	h := &promptHarness{
		out:       &syncBuffer{},
		keys:      make(chan askKey, 10),
		events:    make(chan askEvent),
		decisions: make(chan proxy.AskResponse, 16),
	}
	p := &askPrompter{
		w:     h.out,
		keys:  h.keys,
		guard: guard,
		decide: func(id string, action proxy.FilterAction, remember bool) error {
			h.decisions <- proxy.AskResponse{ID: id, Action: action, Remember: remember}
			return nil
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := p.run(h.events); err != nil {
			t.Errorf("run = %v", err)
		}
	}()
	t.Cleanup(func() {
		close(h.events)
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("the prompt loop did not end with its event stream")
		}
	})
	return h
}

// pressed is the key b, read from the terminal now.
func pressed(b byte) askKey { return askKey{b: b, at: time.Now()} }

// request opens a request whose deadline is window from now.
func (h *promptHarness) request(id, host string, window time.Duration) {
	h.events <- askEvent{
		Kind:    askEventRequest,
		Session: promptSession,
		Request: &proxy.AskRequest{ID: id, Method: "GET", Host: host, Path: "/", Deadline: time.Now().Add(window)},
	}
}

func (h *promptHarness) resolve(id string, outcome proxy.AskOutcome) {
	h.events <- askEvent{Kind: askEventResolved, Session: promptSession, Resolved: &proxy.AskResolved{ID: id, Outcome: outcome}}
}

// lostRequest is what the manager sends for an open request when its
// connection ends.
func lostRequest(id string) askEvent {
	return askEvent{Kind: askEventResolved, Session: promptSession, Lost: true, Resolved: &proxy.AskResolved{ID: id, Outcome: proxy.AskOutcomeCancelled}}
}

// awaitPrompts waits until n prompts were drawn.
func (h *promptHarness) awaitPrompts(t *testing.T, n int) {
	t.Helper()
	waitForOutput(t, h.out, fmt.Sprintf("prompt %d", n), func(s string) bool { return strings.Count(s, "Decision: ") == n })
}

func (h *promptHarness) wantDecision(t *testing.T, want proxy.AskResponse) {
	t.Helper()
	select {
	case got := <-h.decisions:
		if got != want {
			t.Errorf("decision = %+v, want %+v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no decision within 5s, want %+v:\n%s", want, h.out.String())
	}
}

func (h *promptHarness) wantNoDecision(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case got := <-h.decisions:
		t.Fatalf("decision %+v was sent, want none:\n%s", got, h.out.String())
	case <-time.After(wait):
	}
}

func TestPrompter_EchoesTheDecisionEscaped(t *testing.T) {
	cases := []struct {
		key  byte
		want string
		resp proxy.AskResponse
	}{
		{key: 'a', want: "Allowed: ", resp: proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow}},
		{key: 'b', want: "Blocked: ", resp: proxy.AskResponse{ID: "1", Action: proxy.FilterActionBlock}},
		{key: 's', want: "Allowed for session: ", resp: proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow, Remember: true}},
		{key: 'n', want: "Blocked for session: ", resp: proxy.AskResponse{ID: "1", Action: proxy.FilterActionBlock, Remember: true}},
	}
	for _, tc := range cases {
		t.Run(string(tc.key), func(t *testing.T) {
			h := startPrompter(t, 0)
			h.request("1", "ok.example.com\x1b[2J\x1b[H✓ Allowed: evil.example.com", time.Minute)
			h.awaitPrompts(t, 1)
			// A key that names no decision is ignored.
			h.keys <- pressed('x')
			h.keys <- pressed(tc.key)
			h.wantDecision(t, tc.resp)

			waitForOutput(t, h.out, "the echo", func(s string) bool { return strings.Contains(s, tc.want+`ok.example.com\x1b[2J\x1b[H`) })
			terminalLines(t, h.out.String())
		})
	}
}

// An error of the decision path can quote bytes the peer chose.
func TestPrompter_EscapesADecisionError(t *testing.T) {
	out := &syncBuffer{}
	keys := make(chan askKey, 1)
	events := make(chan askEvent)
	p := &askPrompter{w: out, keys: keys, decide: func(string, proxy.FilterAction, bool) error {
		return errors.New("failed to send the decision: \x1b[2J\xc2\x9bpeer")
	}}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := p.run(events); err != nil {
			t.Errorf("run = %v", err)
		}
	}()
	events <- askEvent{Kind: askEventRequest, Session: promptSession, Request: &proxy.AskRequest{ID: "1", Host: "example.com", Deadline: time.Now().Add(time.Minute)}}
	waitForOutput(t, out, "the prompt", func(s string) bool { return strings.Contains(s, "Decision: ") })
	keys <- pressed('a')
	waitForOutput(t, out, "the error", func(s string) bool { return strings.Contains(s, `failed to send the decision: \x1b[2J\u009bpeer`) })
	close(events)
	<-done
	terminalLines(t, out.String())
}

// The user is told what the proxy did, not what the key asked for: an answer
// that came too late or lost to another monitor is not shown as applied.
func TestPrompter_AnAnswerThatWasNotUsedIsNotShownAsApplied(t *testing.T) {
	// The manager drops a request before it hands on how it ended.
	t.Run("the request had ended", func(t *testing.T) {
		var out bytes.Buffer
		p := &askPrompter{w: &out, decide: func(id string, _ proxy.FilterAction, _ bool) error {
			return fmt.Errorf("%w: %q", errAskUnknownRequest, id)
		}}
		p.current = &askEvent{Kind: askEventRequest, Request: &proxy.AskRequest{ID: "1", Host: "one.example.com\x1b[2J"}}
		p.press(pressed('s'))
		p.handle(askEvent{Kind: askEventResolved, Resolved: &proxy.AskResolved{ID: "1", Outcome: proxy.AskOutcomeBlock}})

		terminalLines(t, out.String())
		if want := `Your answer was not used: the request to one.example.com\x1b[2J was blocked by another monitor`; !strings.Contains(out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, out.String())
		}
		for _, unwanted := range []string{"Allowed", errAskUnknownRequest.Error()} {
			if strings.Contains(out.String(), unwanted) {
				t.Errorf("output has %q:\n%s", unwanted, out.String())
			}
		}
	})

	t.Run("another monitor was first", func(t *testing.T) {
		h := startPrompter(t, 0)
		h.request("1", "one.example.com\x1b[2J", time.Minute)
		h.awaitPrompts(t, 1)
		h.keys <- pressed('s')
		h.wantDecision(t, proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow, Remember: true})
		h.resolve("1", proxy.AskOutcomeBlock)
		waitForOutput(t, h.out, "the correction", func(s string) bool {
			return strings.Contains(s, `Your answer was not used: the request to one.example.com\x1b[2J was blocked by another monitor`)
		})
		terminalLines(t, h.out.String())
	})

	// The proxy can have used the answer: the connection ended before it said so.
	t.Run("the connection was lost", func(t *testing.T) {
		h := startPrompter(t, 0)
		h.request("1", "one.example.com\x1b[2J", time.Minute)
		h.awaitPrompts(t, 1)
		h.keys <- pressed('s')
		h.wantDecision(t, proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow, Remember: true})
		h.events <- lostRequest("1")
		waitForOutput(t, h.out, "the lost connection", func(s string) bool {
			return strings.Contains(s, `The connection was lost before the session confirmed your answer for one.example.com\x1b[2J. It may or may not have been used`)
		})
		if text := h.out.String(); strings.Contains(text, "was not used") || strings.Contains(text, "session ended") {
			t.Errorf("output claims an outcome that is not known:\n%s", text)
		}
		terminalLines(t, h.out.String())
	})

	t.Run("the session does not remember", func(t *testing.T) {
		h := startPrompter(t, 0)
		h.request("1", "one.example.com\x1b[2J", time.Minute)
		h.awaitPrompts(t, 1)
		h.keys <- pressed('s')
		h.wantDecision(t, proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow, Remember: true})
		h.events <- askEvent{Kind: askEventResolved, Session: promptSession, Resolved: &proxy.AskResolved{ID: "1", Outcome: proxy.AskOutcomeAllow, Self: true}}
		waitForOutput(t, h.out, "the correction", func(s string) bool {
			return strings.Contains(s, `Your answer for one.example.com\x1b[2J applies to this request only`)
		})
		terminalLines(t, h.out.String())
	})

	t.Run("the answer was used", func(t *testing.T) {
		h := startPrompter(t, 0)
		h.request("1", "one.example.com", time.Minute)
		h.awaitPrompts(t, 1)
		h.keys <- pressed('a')
		h.wantDecision(t, proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow})
		h.events <- askEvent{Kind: askEventResolved, Session: promptSession, Resolved: &proxy.AskResolved{ID: "1", Outcome: proxy.AskOutcomeAllow, Self: true}}
		// The next prompt shows that the resolution was handled.
		h.request("2", "two.example.com", time.Minute)
		h.awaitPrompts(t, 2)
		if text := h.out.String(); !strings.Contains(text, "✓ Allowed: one.example.com") || strings.Contains(text, "not used") {
			t.Errorf("output does not show the answer as applied:\n%s", text)
		}
	})
}

// A prompt whose request ended elsewhere leaves the screen: a key pressed
// after that answers nothing.
func TestPrompter_CancelsThePromptOnScreen(t *testing.T) {
	cases := []struct {
		name       string
		outcome    proxy.AskOutcome
		disconnect bool
		want       string
	}{
		{name: "allowed by another monitor", outcome: proxy.AskOutcomeAllow, want: "Request to one.example.com\\x1b[2J was allowed by another monitor"},
		{name: "blocked by another monitor", outcome: proxy.AskOutcomeBlock, want: "Request to one.example.com\\x1b[2J was blocked by another monitor"},
		{name: "proxy deadline", outcome: proxy.AskOutcomeTimeout, want: "Request to one.example.com\\x1b[2J timed out"},
		{name: "session end", outcome: proxy.AskOutcomeCancelled, want: "Request to one.example.com\\x1b[2J was cancelled (its session ended)"},
		{name: "connection lost", disconnect: true, want: "Request to one.example.com\\x1b[2J left the screen: the connection to its session was lost"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startPrompter(t, 0)
			h.request("1", "one.example.com\x1b[2J", time.Minute)
			h.awaitPrompts(t, 1)

			// The manager reports a lost session as the end of each of its
			// open requests, then the disconnect.
			if !tc.disconnect {
				h.resolve("1", tc.outcome)
			} else {
				h.events <- lostRequest("1")
				h.events <- askEvent{Kind: askEventSession, Session: promptSession}
			}
			waitForOutput(t, h.out, "the cancellation line", func(s string) bool { return strings.Contains(s, tc.want) })
			if got := strings.Count(h.out.String(), "Request to one.example.com"); got != 1 {
				t.Errorf("cancellation shown %d times, want 1:\n%s", got, h.out.String())
			}

			h.keys <- pressed('s')
			h.wantNoDecision(t, 100*time.Millisecond)
			terminalLines(t, h.out.String())
		})
	}
}

func TestPrompter_DropsAQueuedPromptOnResolved(t *testing.T) {
	h := startPrompter(t, 0)
	h.request("1", "one.example.com", time.Minute)
	h.request("2", "two.example.com", time.Minute)
	h.awaitPrompts(t, 1)

	h.resolve("2", proxy.AskOutcomeBlock)
	h.keys <- pressed('a')
	h.wantDecision(t, proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow})

	h.request("3", "three.example.com", time.Minute)
	h.awaitPrompts(t, 2)
	h.keys <- pressed('b')
	h.wantDecision(t, proxy.AskResponse{ID: "3", Action: proxy.FilterActionBlock})

	if strings.Contains(h.out.String(), "two.example.com") {
		t.Errorf("a request that ended while it was queued was shown:\n%s", h.out.String())
	}
}

// One prompt is on screen at a time and the key pressed answers that prompt:
// the second box is drawn only after the first is decided.
func TestPrompter_SerializesPrompts(t *testing.T) {
	h := startPrompter(t, 0)
	h.request("1", "one.example.com", time.Minute)
	h.request("2", "two.example.com", time.Minute)

	h.awaitPrompts(t, 1)
	h.keys <- pressed('a')
	h.wantDecision(t, proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow})
	h.awaitPrompts(t, 2)
	h.keys <- pressed('b')
	h.wantDecision(t, proxy.AskResponse{ID: "2", Action: proxy.FilterActionBlock})

	waitForOutput(t, h.out, "the second echo", func(s string) bool { return strings.Contains(s, "✗ Blocked: two.example.com") })
	text := h.out.String()
	firstBox := strings.Index(text, "Request #1")
	firstEcho := strings.Index(text, "✓ Allowed: one.example.com")
	secondBox := strings.Index(text, "Request #2")
	secondEcho := strings.Index(text, "✗ Blocked: two.example.com")
	if firstBox < 0 || firstEcho < 0 || secondBox < 0 || secondEcho < 0 ||
		firstBox > firstEcho || firstEcho > secondBox || secondBox > secondEcho {
		t.Errorf("prompts interleaved (box %d, echo %d, box %d, echo %d):\n%s", firstBox, firstEcho, secondBox, secondEcho, text)
	}
	if !strings.Contains(text, "Session: proj (/work/proj)") {
		t.Errorf("the prompt does not name its session:\n%s", text)
	}
}

// A key pressed before a prompt is on screen was not pressed for it.
func TestPrompter_DrawingAPromptDiscardsTheKeysBeforeIt(t *testing.T) {
	keys := make(chan askKey, 10)
	keys <- pressed('s')
	keys <- pressed('n')
	p := &askPrompter{w: io.Discard, keys: keys, queue: []askEvent{{
		Kind:    askEventRequest,
		Request: &proxy.AskRequest{ID: "1", Host: "one.example.com", Deadline: time.Now().Add(time.Minute)},
	}}}
	p.showNext()
	if p.current == nil {
		t.Fatal("no prompt was drawn")
	}
	if got := len(keys); got != 0 {
		t.Errorf("%d keys pressed before the prompt are left to answer it", got)
	}
}

// A key pressed for a prompt that has just left the screen arrives after the
// next prompt is drawn. It must not answer that one, whether the prompt before
// it was cancelled or answered: the second tap of a double tap is no decision.
func TestPrompter_AKeyInsideTheGuardIntervalDoesNotAnswerTheNextPrompt(t *testing.T) {
	ends := map[string]func(t *testing.T, h *promptHarness){
		"cancelled": func(_ *testing.T, h *promptHarness) { h.resolve("1", proxy.AskOutcomeAllow) },
		"answered": func(t *testing.T, h *promptHarness) {
			h.keys <- pressed('a')
			h.wantDecision(t, proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow})
		},
	}
	for name, end := range ends {
		for _, key := range []byte{'a', 's', 'n'} {
			t.Run(name+" "+string(key), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := startPrompter(t, askKeyGuard)
					h.request("1", "one.example.com", time.Minute)
					h.request("2", "two.example.com", time.Minute)
					h.awaitPrompts(t, 1)
					time.Sleep(askKeyGuard)

					end(t, h)
					h.awaitPrompts(t, 2)
					time.Sleep(5 * time.Millisecond)
					h.keys <- pressed(key)
					h.wantNoDecision(t, askKeyGuard)

					h.keys <- pressed('b')
					h.wantDecision(t, proxy.AskResponse{ID: "2", Action: proxy.FilterActionBlock})
				})
			})
		}
	}
}

// A keyboard repeats a held key after a delay of about half a second, and then
// for as long as it is down. None of the repeats is a decision.
func TestPrompter_AHeldKeyAnswersOnePrompt(t *testing.T) {
	for _, delay := range []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, 660 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := startPrompter(t, askKeyGuard)
				h.request("1", "one.example.com", time.Minute)
				h.request("2", "two.example.com", time.Minute)
				h.awaitPrompts(t, 1)
				time.Sleep(askKeyGuard)

				h.keys <- pressed('s')
				h.wantDecision(t, proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow, Remember: true})
				time.Sleep(delay)
				for range 100 {
					h.keys <- pressed('s')
					time.Sleep(40 * time.Millisecond)
				}
				h.wantNoDecision(t, askKeyGuard)

				h.keys <- pressed('b')
				h.wantDecision(t, proxy.AskResponse{ID: "2", Action: proxy.FilterActionBlock})
			})
		})
	}
}

// The first repeat of a held key comes a full keyboard delay after the press, so
// a key that goes down inside the guard outlives what is left of it.
func TestPrompter_AKeyHeldFromInsideTheGuardDecidesNothing(t *testing.T) {
	for _, delay := range []time.Duration{500 * time.Millisecond, 660 * time.Millisecond} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := startPrompter(t, askKeyGuard)
				h.request("1", "one.example.com", time.Minute)
				h.awaitPrompts(t, 1)

				time.Sleep(400 * time.Millisecond)
				h.keys <- pressed('s')
				time.Sleep(delay)
				for range 100 {
					h.keys <- pressed('s')
					time.Sleep(40 * time.Millisecond)
				}
				h.wantNoDecision(t, askKeyGuard)

				h.keys <- pressed('b')
				h.wantDecision(t, proxy.AskResponse{ID: "1", Action: proxy.FilterActionBlock})
			})
		})
	}
}

// A terminal sends a special key as several bytes, and the last one is often a
// letter that is a decision key too: the up arrow ends in "A", F4 in "S".
func TestReadKeys_AnEscapeSequenceIsNotADecision(t *testing.T) {
	type read struct {
		after time.Duration
		bytes string
	}
	blockRemember := proxy.AskResponse{ID: "1", Action: proxy.FilterActionBlock, Remember: true}
	cases := []struct {
		name  string
		reads []read
		want  proxy.AskResponse
	}{
		// The key right behind each sequence is a decision again.
		{name: "up arrow", reads: []read{{bytes: "\x1b[An"}}, want: blockRemember},
		{name: "up arrow in application mode", reads: []read{{bytes: "\x1bOAn"}}, want: blockRemember},
		{name: "up arrow twice", reads: []read{{bytes: "\x1b[A\x1b[An"}}, want: blockRemember},
		{name: "shift and up arrow", reads: []read{{bytes: "\x1b[1;2An"}}, want: blockRemember},
		{name: "F4", reads: []read{{bytes: "\x1bOSn"}}, want: blockRemember},
		{name: "F1 on the Linux console", reads: []read{{bytes: "\x1b[[An"}}, want: blockRemember},
		{name: "alt and a", reads: []read{{bytes: "\x1ban"}}, want: blockRemember},
		{name: "alt and up arrow", reads: []read{{bytes: "\x1b\x1b[An"}}, want: blockRemember},
		{
			name:  "split between reads",
			reads: []read{{bytes: "\x1b"}, {after: 100 * time.Millisecond, bytes: "["}, {after: 100 * time.Millisecond, bytes: "A"}, {bytes: "n"}},
			want:  blockRemember,
		},
		{
			name:  "a key pressed after a lone ESC",
			reads: []read{{bytes: "\x1b"}, {after: 2 * time.Second, bytes: "a"}},
			want:  proxy.AskResponse{ID: "1", Action: proxy.FilterActionAllow},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := startPrompter(t, 0)
				h.request("1", "one.example.com", time.Minute)
				h.awaitPrompts(t, 1)

				r, w := io.Pipe()
				defer func() { _ = w.Close() }()
				go func() {
					if err := readKeys(r, h.keys); !errors.Is(err, errAskKeysEnded) {
						t.Errorf("readKeys = %v, want the end of the input", err)
					}
				}()
				for _, rd := range tc.reads {
					time.Sleep(rd.after)
					if _, err := io.WriteString(w, rd.bytes); err != nil {
						t.Fatal(err)
					}
				}
				h.wantDecision(t, tc.want)
			})
		})
	}
}

func TestReadKeys_CtrlCEndsIt(t *testing.T) {
	for _, input := range []string{"\x03", "\x1b\x03", "\x1b[\x03"} {
		if err := readKeys(strings.NewReader(input), make(chan askKey, 10)); err != nil {
			t.Errorf("readKeys(%q) = %v, want nil", input, err)
		}
	}
}

// Nobody takes the keys while a terminal that takes no output holds up the
// prompter. Ctrl+C still has to be read then.
func TestReadKeys_CtrlCBehindKeysNobodyTakes(t *testing.T) {
	keys := make(chan askKey, 10)
	done := make(chan error, 1)
	go func() { done <- readKeys(strings.NewReader(strings.Repeat("x", 30)+"\x03"), keys) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("readKeys = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Ctrl+C was not read")
	}
}

// A monitor that cannot read its terminal cannot answer. The error ends it, so
// that the proxy does not count it as a monitor.
func TestReadKeys_AFailedReadIsAnError(t *testing.T) {
	keys := make(chan askKey, 10)
	err := readKeys(io.MultiReader(strings.NewReader("a"), iotest.ErrReader(syscall.EIO)), keys)
	if !errors.Is(err, errAskKeysEnded) || !errors.Is(err, syscall.EIO) {
		t.Errorf("readKeys = %v, want errAskKeysEnded with the read error", err)
	}
	if len(keys) != 1 {
		t.Errorf("%d keys were sent, want the one before the error", len(keys))
	}
}

// stallingWriter blocks on the first output that contains on until release is
// closed, like a terminal that stops taking output.
type stallingWriter struct {
	syncBuffer
	on      string
	release chan struct{}
}

func (w *stallingWriter) Write(b []byte) (int, error) {
	if strings.Contains(string(b), w.on) {
		<-w.release
	}
	return w.syncBuffer.Write(b)
}

// A key pressed inside the guard is handled after it when the terminal stops
// taking output in between. It was still pressed for the prompt before.
func TestPrompter_AStalledTerminalDoesNotAgeAKeyOutOfTheGuard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := &stallingWriter{on: "Session connected", release: make(chan struct{})}
		// One key in the channel, so that the rest stays with the reader and in
		// the terminal until the stall ends.
		keys := make(chan askKey, 1)
		events := make(chan askEvent)
		var decisions []proxy.AskResponse
		p := &askPrompter{w: out, keys: keys, guard: askKeyGuard, decide: func(id string, action proxy.FilterAction, remember bool) error {
			decisions = append(decisions, proxy.AskResponse{ID: id, Action: action, Remember: remember})
			return nil
		}}
		go func() { _ = p.run(events) }()
		defer close(events)
		r, w := io.Pipe()
		defer func() { _ = w.Close() }()
		go func() { _ = readKeys(r, keys) }()

		events <- askEvent{Kind: askEventRequest, Session: promptSession, Request: &proxy.AskRequest{ID: "1", Host: "one.example.com", Deadline: time.Now().Add(time.Minute)}}
		synctest.Wait()
		events <- askEvent{Kind: askEventSession, Session: promptSession, Connected: true}
		go func() {
			for range 5 {
				_, _ = io.WriteString(w, "s")
			}
		}()
		time.Sleep(askKeyGuard + time.Second)
		close(out.release)
		synctest.Wait()
		if len(decisions) != 0 {
			t.Fatalf("keys pressed inside the guard decided %+v", decisions)
		}

		time.Sleep(askKeyGuard)
		if _, err := io.WriteString(w, "b"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if want := (proxy.AskResponse{ID: "1", Action: proxy.FilterActionBlock}); len(decisions) != 1 || decisions[0] != want {
			t.Errorf("decisions = %+v, want %+v", decisions, want)
		}
	})
}

// Only a keypress is a decision. When the window closes on the monitor's
// side, the proxy's own deadline ends the request.
func TestPrompter_LocalExpirySendsNoDecision(t *testing.T) {
	h := startPrompter(t, 10*time.Millisecond)
	h.request("1", "one.example.com", 100*time.Millisecond)
	h.awaitPrompts(t, 1)
	waitForOutput(t, h.out, "the timeout line", func(s string) bool { return strings.Contains(s, "Request timed out") })
	h.wantNoDecision(t, 100*time.Millisecond)

	// The proxy's resolution of a prompt that already left the screen says
	// nothing more.
	h.resolve("1", proxy.AskOutcomeTimeout)
	h.request("2", "two.example.com", time.Minute)
	h.awaitPrompts(t, 2)
	if strings.Contains(h.out.String(), "Request to one.example.com") {
		t.Errorf("an expired prompt was cancelled a second time:\n%s", h.out.String())
	}
}

// The window can close here just after another monitor answered. The user was
// told that the request timed out, so the answer that counted is shown.
func TestPrompter_CorrectsALocalExpiry(t *testing.T) {
	for name, window := range map[string]time.Duration{"on screen": 50 * time.Millisecond, "still queued": -time.Millisecond} {
		t.Run(name, func(t *testing.T) {
			h := startPrompter(t, 0)
			h.request("1", "one.example.com\x1b[2J", window)
			waitForOutput(t, h.out, "the expiry", func(s string) bool {
				return strings.Contains(s, "Request timed out") || strings.Contains(s, "expired before it could be shown")
			})
			h.resolve("1", proxy.AskOutcomeAllow)
			waitForOutput(t, h.out, "the outcome", func(s string) bool {
				return strings.Contains(s, `Request to one.example.com\x1b[2J was allowed by another monitor`)
			})
			terminalLines(t, h.out.String())
		})
	}
}

// The resolution that would correct the timeout line can be lost with its
// connection.
func TestPrompter_ALocalExpiryWhoseOutcomeIsLost(t *testing.T) {
	h := startPrompter(t, 0)
	h.request("1", "one.example.com\x1b[2J", 50*time.Millisecond)
	waitForOutput(t, h.out, "the expiry", func(s string) bool { return strings.Contains(s, "Request timed out") })
	h.events <- lostRequest("1")
	waitForOutput(t, h.out, "the lost connection", func(s string) bool {
		return strings.Contains(s, `The connection was lost before the session confirmed that the request to one.example.com\x1b[2J timed out. Another monitor may have answered it`)
	})
	terminalLines(t, h.out.String())
}

// A key pressed for a prompt that expires as the finger comes down arrives
// after the next prompt is drawn.
func TestPrompter_AKeyAfterALocalExpiryDoesNotAnswerTheNextPrompt(t *testing.T) {
	h := startPrompter(t, time.Minute)
	h.request("1", "one.example.com", 200*time.Millisecond)
	h.request("2", "two.example.com", time.Minute)
	h.awaitPrompts(t, 2)
	h.keys <- pressed('s')
	h.wantNoDecision(t, 150*time.Millisecond)
}

func TestPrompter_AClosedKeyChannelSendsNoDecision(t *testing.T) {
	h := startPrompter(t, 0)
	close(h.keys)
	h.request("1", "one.example.com", time.Minute)
	h.awaitPrompts(t, 1)
	h.wantNoDecision(t, 150*time.Millisecond)

	// The loop still follows the event stream.
	h.resolve("1", proxy.AskOutcomeTimeout)
	waitForOutput(t, h.out, "the cancellation line", func(s string) bool { return strings.Contains(s, "Request to one.example.com timed out") })
	h.wantNoDecision(t, 50*time.Millisecond)
}

// A request whose window closed while it waited for the terminal is not
// drawn: the proxy has already blocked it, and a key pressed for it would
// answer nothing - or worse, the next prompt.
func TestPrompter_SkipsARequestPastItsDeadline(t *testing.T) {
	h := startPrompter(t, 0)
	h.request("1", "late.example.com\x1b[2J", -time.Millisecond)
	waitForOutput(t, h.out, "the expired line", func(s string) bool {
		return strings.Contains(s, `Request from late.example.com\x1b[2J expired before it could be shown`)
	})
	h.keys <- pressed('a')
	h.wantNoDecision(t, 100*time.Millisecond)

	terminalLines(t, h.out.String())
	if strings.Contains(h.out.String(), "Request #") {
		t.Errorf("an expired request was drawn:\n%s", h.out.String())
	}
}

// Against a real connection: a resolution is not shown as a request, a
// request that ended on screen is not answered, and the key pressed for the
// next prompt reaches the proxy as its decision.
func TestServeMonitor_AnswersOnlyTheRequestOnScreen(t *testing.T) {
	root := shortTempDir(t)
	session := proxy.AskSession{ID: "proj:7", Name: "proj", Project: "/work/proj", PID: 7}
	socketPath := proxy.AskSessionSocketPath(root, 7)
	deadline := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
	lines := strings.Join([]string{
		`{"type":"resolved","id":"0","outcome":"timeout","remember":false,"self":false}`,
		`{"type":"request","id":"1","method":"GET","host":"one.example.com","deadline":"` + deadline + `"}`,
		`{"type":"resolved","id":"1","outcome":"timeout","remember":false,"self":false}`,
		`{"type":"request","id":"2","method":"GET","host":"two.example.com","deadline":"` + deadline + `"}`,
	}, "\n") + "\n"
	sent := make(chan string, 1)
	fakeAskProxy(t, socketPath, &session, func(conn net.Conn) {
		_, _ = conn.Write([]byte(lines))
		line, _ := bufio.NewReader(conn).ReadString('\n')
		sent <- line
	})

	out := &syncBuffer{}
	// No buffer: a send returns once the monitor has taken the key.
	keys := make(chan askKey)
	m := newAskSocketManager(socketPath, proxy.AskRoleMonitor)
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- serveMonitor(context.Background(), out, m, keys) }()

	// The second prompt was just drawn, so it takes no key yet. On a host too
	// slow to press inside the interval, the key is not pressed.
	waitForOutput(t, out, "the second prompt", func(s string) bool { return strings.Count(s, "Decision: ") == 2 })
	select {
	case keys <- pressed('s'):
		if elapsed := time.Since(start); elapsed >= askKeyGuard {
			t.Skipf("the key arrived after %v, too late to test the guard", elapsed)
		}
	case <-time.After(time.Until(start.Add(askKeyGuard))):
	}
	time.Sleep(askKeyGuard + 50*time.Millisecond)
	select {
	case keys <- pressed('a'):
	case line := <-sent:
		t.Fatalf("a key pressed inside the guard interval was sent as %q", line)
	}

	select {
	case line := <-sent:
		if want := `{"id":"2","action":"allow","remember":false}` + "\n"; line != want {
			t.Errorf("sent %q, want %q", line, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no decision reached the proxy")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("serveMonitor = %v, want nil after the session disconnected", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveMonitor did not return after the session disconnected")
	}

	text := out.String()
	if !strings.Contains(text, "Request to one.example.com timed out") {
		t.Errorf("output lacks the cancellation of request 1:\n%s", text)
	}
}

// goneTerminal fails every write from the first one that contains on.
type goneTerminal struct {
	on     string
	failed bool
}

func (w *goneTerminal) Write(b []byte) (int, error) {
	if w.failed = w.failed || strings.Contains(string(b), w.on); w.failed {
		return 0, syscall.EIO
	}
	return len(b), nil
}

// A prompt that could not be drawn takes no key: nobody saw the request.
func TestServeMonitor_AFailedWriteEndsIt(t *testing.T) {
	for _, on := range []string{"Session connected", "Host:", "Decision: "} {
		t.Run(on, func(t *testing.T) {
			t.Parallel()
			root := shortTempDir(t)
			session := proxy.AskSession{ID: "proj:7", Name: "proj", Project: "/work/proj", PID: 7}
			sent := make(chan string, 1)
			fakeAskProxy(t, proxy.AskSessionSocketPath(root, 7), &session, func(conn net.Conn) {
				deadline := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
				_, _ = conn.Write([]byte(`{"type":"request","id":"1","method":"GET","host":"one.example.com","deadline":"` + deadline + `"}` + "\n"))
				line, _ := bufio.NewReader(conn).ReadString('\n')
				sent <- line
			})

			keys := make(chan askKey, 1)
			time.AfterFunc(2*askKeyGuard, func() { keys <- pressed('s') })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			m := newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, 10*time.Millisecond)
			go func() { done <- serveMonitor(ctx, &goneTerminal{on: on}, m, keys) }()

			select {
			case err := <-done:
				if !errors.Is(err, syscall.EIO) {
					t.Errorf("serveMonitor = %v, want the write error", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("the monitor did not end")
				cancel()
			}
			// The proxy's read ends with an empty line when the monitor is gone.
			select {
			case line := <-sent:
				if line != "" {
					t.Errorf("a request nobody saw was answered with %q", line)
				}
			case <-time.After(5 * time.Second):
				t.Error("the monitor did not connect to the proxy and leave it again")
			}
		})
	}
}

// syncBuffer collects monitor output that several deciders write at once.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// waitForOutput polls out until cond holds on it.
func waitForOutput(t *testing.T, out *syncBuffer, what string, cond func(string) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond(out.String()) {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not appear within 5s:\n%s", what, out.String())
		}
		time.Sleep(time.Millisecond)
	}
}

// shortTempDir returns a directory whose ask socket path fits the 108-byte
// Unix socket cap, which t.TempDir() exceeds under the shared $TMPDIR.
func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "ds-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestShowMonitorEvent_EscapesSessionAndErrorText(t *testing.T) {
	session := proxy.AskSession{ID: "proj-0a1b2c3d:42", Name: "proj\x1b[2J", Project: "/work/\xc2\x9bproj", PID: 42}
	const label = `proj\x1b[2J (/work/\u009bproj)`

	cases := []struct {
		name string
		ev   askEvent
		want string
	}{
		{name: "connected", ev: askEvent{Kind: askEventSession, Session: session, Connected: true}, want: "Session connected: " + label},
		{name: "disconnected", ev: askEvent{Kind: askEventSession, Session: session}, want: "Session disconnected: " + label},
		{
			name: "error",
			ev:   askEvent{Kind: askEventError, Session: session, Message: "Connection error: read: \x1b[2J\x1b[H\xc2\x9b31mnone\x1b[0m"},
			want: `Connection error: read: \x1b[2J\x1b[H\u009b31mnone`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			showMonitorEvent(&buf, tc.ev)
			terminalLines(t, buf.String())
			if !strings.Contains(buf.String(), tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, buf.String())
			}
		})
	}
}
