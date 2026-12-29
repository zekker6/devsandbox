package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"devsandbox/internal/proxy"
	"devsandbox/internal/sandbox"
	"devsandbox/internal/termsafe"
)

// askKeyGuard is how long a prompt takes no key after it is drawn. A key that
// arrives in that time was pressed for the prompt before it, or for none, and
// starts the time again. It is longer than the usual delay before a keyboard
// repeats a held key, 500 to 660 ms, so each repeat arrives inside it and a
// held key is never a decision.
const askKeyGuard = 750 * time.Millisecond

// askEscapeTimeout is the longest gap between two bytes of one escape
// sequence. After it, an ESC was the key itself and the next byte is a key of
// its own.
const askEscapeTimeout = 500 * time.Millisecond

// errAskKeysEnded ends the terminal monitor when its keyboard is gone. One that
// stayed connected would count as a monitor for requests nobody can answer.
var errAskKeysEnded = errors.New("the monitor stopped because it cannot read the terminal")

// errAskScreenGone ends the terminal monitor when it cannot draw. A key would
// answer a request the user never saw.
var errAskScreenGone = errors.New("the monitor stopped because it cannot write to the terminal")

// askKey is a key and the time it was read from the terminal.
type askKey struct {
	b  byte
	at time.Time
}

func newProxyCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "proxy",
		Short: "Proxy-related commands",
		Long:  `Commands for managing the HTTP proxy, including the ask mode monitor and filter configuration.`,
	}

	cmd.AddCommand(newProxyMonitorCmd())
	cmd.AddCommand(newFilterCmd())

	return cmd
}

func newProxyMonitorCmd() *cobra.Command {
	var opts monitorOptions
	cmd := &cobra.Command{
		Use:   "monitor [socket-path]",
		Short: "Monitor and approve HTTP requests in ask mode",
		Long: `Interactive terminal for approving/denying HTTP requests when proxy is running in ask mode.

The monitor and the sandbox sessions can start in any order. The monitor serves
all sessions of this project at once, one prompt at a time, and finds a session
that starts later. Each prompt names its session. Monitor and sandbox must be
the same devsandbox version.

If no socket path is provided, the sessions are found from the current directory's sandbox.
With a socket path, the monitor serves that one session and ends when it disconnects.

Keys (instant response, no Enter needed):
  a - Allow this request
  b - Block this request
  s - Allow and remember for session
  n - Block and remember for session

A request with no answer within the session's ask_timeout is blocked. A prompt
leaves the screen when its request ends in another way. Each prompt ignores keys
for the first 0.75 seconds. A key pressed in that time starts it again, so a key
pressed or held down for one prompt does not answer the next one.

With --json the monitor is a machine interface in place of the terminal UI. It
writes one JSON object for each line to stdout (hello, session, request,
resolved, error) and reads decisions from stdin, one for each line:
  {"id":"<request id>","action":"allow"|"block","remember":true|false}
It serves the sessions of all projects; --project limits it to the current
project. With --observe it connects as an observer: it gets every event, does
not read stdin and cannot answer. A request that only observers see waits for
its ask_timeout and is then blocked.`,
		Example: `  # All sessions of the current project
  devsandbox proxy monitor

  # One session, by its socket path
  devsandbox proxy monitor /path/to/logs/proxy/.ask/<pid>.sock

  # Events of all sessions of all projects as JSON lines, no decisions
  devsandbox proxy monitor --json --observe`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.validate(args); err != nil {
				return err
			}
			if opts.json {
				ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
				defer stop()
				return runProxyMonitorJSON(ctx, args, opts, cmd.InOrStdin(), cmd.OutOrStdout())
			}
			if len(args) > 0 {
				return runMonitorTerminal(newAskSocketManager(args[0], proxy.AskRoleMonitor))
			}

			root, err := projectSandboxRoot()
			if err != nil {
				return err
			}

			return runMonitorTerminal(newAskManager(fixedAskRoots(root), proxy.AskRoleMonitor, askScanInterval))
		},
	}

	cmd.Flags().BoolVar(&opts.json, "json", false, "Write events to stdout as JSON lines and read decisions from stdin")
	cmd.Flags().BoolVar(&opts.observe, "observe", false, "With --json: get events only, do not read stdin and answer nothing")
	cmd.Flags().BoolVar(&opts.project, "project", false, "With --json: serve only the sessions of the current project")

	return cmd
}

// projectSandboxRoot returns the sandbox root of the current directory's
// project.
//
// The project .devsandbox.toml is not read: the sandbox can write it, so it
// could stop this host command with a file that does not parse, or open a
// trust prompt that reads the stdin that carries decisions.
func projectSandboxRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	base, err := configuredSandboxBase(home)
	if err != nil {
		return "", err
	}
	projectDir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get current directory: %w", err)
	}
	return sandbox.ResolveSandboxRoot(base, projectDir)
}

// askPrompter shows the requests of an event stream on the terminal, one at a
// time, and sends a decision for the one on screen when a key answers it.
//
// It never waits on the keyboard alone: the event stream is read while a
// prompt is up, so a request that ended elsewhere takes its prompt down
// before a key can answer it. Only a keypress is a decision. A prompt that
// expires here sends nothing, because the proxy ends the request at the same
// deadline by itself.
type askPrompter struct {
	w      io.Writer
	keys   <-chan askKey
	decide func(id string, action proxy.FilterAction, remember bool) error
	guard  time.Duration

	// queue holds the requests that wait for the screen.
	queue   []askEvent
	current *askEvent
	// answered holds each request that got a key here until the proxy says how
	// it ended.
	answered map[string]askAnswer
	// expired maps each request whose window closed here to its host until the
	// proxy says how it ended.
	expired     map[string]string
	ignoreUntil time.Time
}

// askAnswer is a key's answer to a request.
type askAnswer struct {
	host     string
	remember bool
}

// askScreen is the terminal the prompts are drawn on. It keeps the first write
// error and writes nothing after it.
type askScreen struct {
	w   io.Writer
	err error
}

func (s *askScreen) Write(b []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	n, err := s.w.Write(b)
	s.err = err
	return n, err
}

// run serves events until the stream is closed. It returns an error when the
// terminal takes no output.
func (p *askPrompter) run(events <-chan askEvent) error {
	screen := &askScreen{w: p.w}
	p.w = screen
	for {
		if p.current == nil {
			p.showNext()
		}
		// Before a key is read: the prompt may not be on the screen.
		if screen.err != nil {
			return fmt.Errorf("%w: %w", errAskScreenGone, screen.err)
		}

		// The window ends at the deadline the proxy put in the request, not
		// some time after the prompt is drawn.
		var expired <-chan time.Time
		var timer *time.Timer
		if p.current != nil {
			timer = time.NewTimer(time.Until(p.current.Request.Deadline))
			expired = timer.C
		}

		ended := false
		select {
		case ev, ok := <-events:
			if ok {
				p.handle(ev)
			}
			ended = !ok
		case key, ok := <-p.keys:
			if ok {
				p.press(key)
			} else {
				p.keys = nil
			}
		case <-expired:
			emit(p.w, "\r\n  Request timed out (auto-rejected)\r\n\r\n")
			p.expire(p.current.Request)
			p.current = nil
		}
		if timer != nil {
			timer.Stop()
		}
		if ended {
			return nil
		}
	}
}

func (p *askPrompter) handle(ev askEvent) {
	switch ev.Kind {
	case askEventRequest:
		p.queue = append(p.queue, ev)
	case askEventResolved:
		id := ev.Resolved.ID
		if p.current != nil && p.current.Request.ID == id {
			ended := outcomeText(ev.Resolved.Outcome)
			if ev.Lost {
				ended = "left the screen: the connection to its session was lost"
			}
			emitf(p.w, "\r\n  Request to %s %s\r\n\r\n", termsafe.Escape(p.current.Request.Host), ended)
			p.current = nil
			return
		}
		if answer, ok := p.answered[id]; ok {
			delete(p.answered, id)
			host := termsafe.Escape(answer.host)
			switch {
			case ev.Lost:
				emitf(p.w, "\r\n  The connection was lost before the session confirmed your answer for %s. It may or may not have been used\r\n\r\n", host)
			case !ev.Resolved.Self:
				emitf(p.w, "\r\n  Your answer was not used: the request to %s %s\r\n\r\n", host, outcomeText(ev.Resolved.Outcome))
			case answer.remember && !ev.Resolved.Remember:
				emitf(p.w, "\r\n  Your answer for %s applies to this request only: its session does not remember decisions (cache_decisions = false)\r\n\r\n", host)
			}
			return
		}
		if host, ok := p.expired[id]; ok {
			delete(p.expired, id)
			// Another monitor can answer just before the window closes. The
			// user was told of a timeout, so only another outcome is news.
			if ev.Lost {
				emitf(p.w, "\r\n  The connection was lost before the session confirmed that the request to %s timed out. Another monitor may have answered it\r\n\r\n", termsafe.Escape(host))
			} else if ev.Resolved.Outcome == proxy.AskOutcomeAllow || ev.Resolved.Outcome == proxy.AskOutcomeBlock {
				emitf(p.w, "\r\n  Request to %s %s\r\n\r\n", termsafe.Escape(host), outcomeText(ev.Resolved.Outcome))
			}
			return
		}
		p.queue = slices.DeleteFunc(p.queue, func(q askEvent) bool { return q.Request.ID == id })
	default:
		showMonitorEvent(p.w, ev)
	}
}

// expire records a request the user was told has timed out.
func (p *askPrompter) expire(req *proxy.AskRequest) {
	if p.expired == nil {
		p.expired = make(map[string]string)
	}
	p.expired[req.ID] = req.Host
}

// outcomeText says how a request ended that this monitor did not answer.
func outcomeText(outcome proxy.AskOutcome) string {
	switch outcome {
	case proxy.AskOutcomeAllow:
		return "was allowed by another monitor"
	case proxy.AskOutcomeBlock:
		return "was blocked by another monitor"
	case proxy.AskOutcomeTimeout:
		return "timed out (the sandbox blocked it)"
	case proxy.AskOutcomeCancelled:
		return "was cancelled (its session ended)"
	default:
		return "ended"
	}
}

// showNext draws the next queued request that is still inside its window.
func (p *askPrompter) showNext() {
	for p.current == nil && len(p.queue) > 0 {
		ev := p.queue[0]
		p.queue = p.queue[1:]
		if !time.Now().Before(ev.Request.Deadline) {
			emitf(p.w, "Request from %s expired before it could be shown (the sandbox already blocked it)\r\n", termsafe.Escape(ev.Request.Host))
			p.expire(ev.Request)
			continue
		}

		p.discardKeys()
		displayRequest(p.w, ev.Session, ev.Request)
		emit(p.w, "Decision: ")
		p.ignoreUntil = time.Now().Add(p.guard)
		p.current = &ev
	}
}

// discardKeys drops the keys pressed before the prompt about to be drawn.
func (p *askPrompter) discardKeys() {
	for {
		select {
		case _, ok := <-p.keys:
			if !ok {
				p.keys = nil
				return
			}
		default:
			return
		}
	}
}

// press takes one key. It answers the prompt on screen or nothing.
//
// The guard goes by the time the key was read, not by the time it is handled: a
// terminal that stops taking output holds up this loop, and the key would wait
// out the guard. It starts again from now, because the keys that are still
// unread at the end of such a stall are read, and stamped, only then.
func (p *askPrompter) press(key askKey) {
	if p.current == nil {
		return
	}
	if key.at.Before(p.ignoreUntil) {
		p.ignoreUntil = time.Now().Add(p.guard)
		return
	}

	var action proxy.FilterAction
	var remember bool
	var echo string
	switch key.b {
	case 'a', 'A', 'y', 'Y':
		action, echo = proxy.FilterActionAllow, "✓ Allowed"
	case 'b', 'B':
		action, echo = proxy.FilterActionBlock, "✗ Blocked"
	case 's', 'S':
		action, remember, echo = proxy.FilterActionAllow, true, "✓ Allowed for session"
	case 'n', 'N':
		action, remember, echo = proxy.FilterActionBlock, true, "✗ Blocked for session"
	default:
		return
	}

	req := p.current.Request
	p.current = nil
	host := termsafe.Escape(req.Host)
	err := p.decide(req.ID, action, remember)
	ended := errors.Is(err, errAskUnknownRequest)
	if err != nil && !ended {
		emitf(p.w, "%c\r\nYour answer was not sent for %s: %s\r\n\r\n", key.b, host, errText(err))
		return
	}

	if p.answered == nil {
		p.answered = make(map[string]askAnswer)
	}
	p.answered[req.ID] = askAnswer{host: req.Host, remember: remember}
	if ended {
		// The request ended while its key was on the way. The event that says
		// how is the next one of its session, and reports the unused answer.
		emitf(p.w, "%c\r\n", key.b)
		return
	}
	emitf(p.w, "%c\r\n%s: %s\r\n\r\n", key.b, echo, host)
}

// sessionLabel names a session on the terminal.
func sessionLabel(session proxy.AskSession) string {
	return termsafe.Escape(session.Name) + " (" + termsafe.Escape(session.Project) + ")"
}

// showMonitorEvent prints a session or error event.
func showMonitorEvent(w io.Writer, ev askEvent) {
	switch ev.Kind {
	case askEventSession:
		if ev.Connected {
			emitf(w, "Session connected: %s\r\n\r\n", sessionLabel(ev.Session))
		} else {
			emitf(w, "\r\nSession disconnected: %s\r\n\r\n", sessionLabel(ev.Session))
		}
	case askEventError:
		emitf(w, "\r\n%s\r\n\r\n", termsafe.Escape(ev.Message))
	}
}

// serveMonitor runs m and answers the requests of its sessions on the
// terminal, with the keys of keys, until m ends or w takes no output.
func serveMonitor(ctx context.Context, w io.Writer, m *askManager, keys <-chan askKey) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()

	p := &askPrompter{w: w, keys: keys, decide: m.Decide, guard: askKeyGuard}
	if err := p.run(m.Events()); err != nil {
		cancel()
		return errors.Join(err, <-done)
	}
	return <-done
}

// escapeFilter finds the bytes of escape sequences in terminal input. A
// special key arrives as one, and its last byte is often a decision key: the
// up arrow is ESC [ A and F4 is ESC O S.
type escapeFilter struct {
	state escapeState
	// last is when the previous byte arrived.
	last time.Time
}

type escapeState int

const (
	escapeNone escapeState = iota
	// escapeStarted is the state after an ESC.
	escapeStarted
	// escapeBody is the state after ESC [ or ESC O, until the final byte.
	escapeBody
)

// isKey reports whether b, which arrived at now, is a key of its own and not
// part of an escape sequence.
func (f *escapeFilter) isKey(b byte, now time.Time) bool {
	if now.Sub(f.last) > askEscapeTimeout {
		f.state = escapeNone
	}
	f.last = now

	switch {
	case b == 0x1b:
		f.state = escapeStarted
	case f.state == escapeNone:
		return true
	case f.state == escapeStarted && (b == '[' || b == 'O'):
		f.state = escapeBody
	case f.state == escapeStarted:
		// ESC and one byte is that key with Alt.
		f.state = escapeNone
	case b >= 0x40 && b <= 0x7e && b != '[':
		// "[" is in the range of the final bytes, but the Linux console sends
		// F1 to F5 as ESC [ [ and a letter.
		f.state = escapeNone
	}
	return false
}

// readKeys sends the keys read from r to keys, without the bytes of escape
// sequences. It returns nil on Ctrl+C and an error when r ends. A key that finds
// keys full is dropped: a wait for room would leave a later Ctrl+C unread.
func readKeys(r io.Reader, keys chan<- askKey) error {
	var filter escapeFilter
	buf := make([]byte, 64)
	for {
		n, err := r.Read(buf)
		now := time.Now()
		for _, b := range buf[:n] {
			if b == 3 { // Ctrl+C
				return nil
			}
			if filter.isKey(b, now) {
				select {
				case keys <- askKey{b: b, at: now}:
				default:
				}
			}
		}
		if err != nil {
			return fmt.Errorf("%w: %w", errAskKeysEnded, err)
		}
	}
}

// runMonitorTerminal serves the sessions of m on the terminal in raw mode until
// m ends or the user quits.
func runMonitorTerminal(m *askManager) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		return fmt.Errorf("proxy monitor requires an interactive terminal (stdin is not a TTY)")
	}

	// Before raw mode, so that its deferred stop runs after the terminal is
	// restored: a signal kills the process from then on.
	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// A write to a closed pipe on stdout otherwise kills the process with the
	// terminal in raw mode. Ignored, the write fails and ends the monitor.
	signal.Ignore(syscall.SIGPIPE)

	// Set terminal to raw mode for single-key input
	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		return fmt.Errorf("failed to set raw terminal mode: %w", err)
	}
	defer func() { _ = term.Restore(int(os.Stdin.Fd()), oldState) }()

	// Shutdown coordination - cancel context instead of os.Exit so defers run
	ctx, cancel := context.WithCancelCause(sigCtx)
	defer cancel(nil)

	// A write to a pipe that nobody reads holds up this function and its
	// defers. The first Ctrl+C or signal still restores the terminal, and the
	// next one kills the process.
	context.AfterFunc(ctx, func() {
		_ = term.Restore(int(os.Stdin.Fd()), oldState)
		stop()
	})

	// Keyboard input channel
	keyChan := make(chan askKey, 10)
	go func() { cancel(readKeys(os.Stdin, keyChan)) }()

	out := &askScreen{w: os.Stdout}
	printHeader(out)
	// With no session, nothing more is written that could show the failure.
	if out.err != nil {
		return fmt.Errorf("%w: %w", errAskScreenGone, out.err)
	}

	err = serveMonitor(ctx, out, m, keyChan)
	if cause := context.Cause(ctx); errors.Is(cause, errAskKeysEnded) {
		return cause
	}
	if ctx.Err() != nil {
		emit(out, "\r\nExiting monitor...\r\n")
		return nil
	}
	return err
}

func printHeader(w io.Writer) {
	emit(w, "╔════════════════════════════════════════════════════════════════╗\r\n")
	emit(w, "║            devsandbox HTTP Request Monitor                     ║\r\n")
	emit(w, "╠════════════════════════════════════════════════════════════════╣\r\n")
	emit(w, "║  Waiting for requests...                                       ║\r\n")
	emit(w, "║  Keys: [a]llow  [b]lock  [s]ession-allow  [n]ever-allow        ║\r\n")
	emit(w, "║  Unanswered requests are blocked at the ask_timeout            ║\r\n")
	emit(w, "╚════════════════════════════════════════════════════════════════╝\r\n")
	emit(w, "\r\n")
}

// Every string in a request is the sandbox's to choose, and the monitor draws
// it on a raw-mode terminal that acts on whatever control sequence it is
// handed: an ESC in a path could clear the screen and repaint the prompt over
// a different host than the one being approved. Nothing the peer sent reaches
// the terminal except through cell or errText.

// cell renders a sandbox-supplied string into a box column: escaped so the
// terminal shows it, then cut to the column width in runes. Escaping goes
// first because it can lengthen the text, and cutting escaped text cannot
// expose a control character - only printable ASCII is left around the cut.
func cell(s string, width int) string {
	return termsafe.Truncate(termsafe.Escape(s), width)
}

// errText renders an error for the terminal. Its text can carry bytes the
// peer chose - a decode error quotes what it choked on, a refused hello the
// role it claimed - so it is escaped like a request field.
func errText(err error) string {
	return termsafe.Escape(err.Error())
}

// emit and emitf write monitor output. The error is dropped here instead of
// being threaded through every prompt: askScreen keeps it, and the prompt loop
// stops on it.
func emit(w io.Writer, s string) { _, _ = io.WriteString(w, s) }

func emitf(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func displayRequest(w io.Writer, session proxy.AskSession, req *proxy.AskRequest) {
	emit(w, "┌──────────────────────────────────────────────────────────────────┐\r\n")
	emitf(w, "│  %-64s│\r\n", cell("Request #"+req.ID, 64))
	emit(w, "├──────────────────────────────────────────────────────────────────┤\r\n")
	emitf(w, "│  Session: %-55s│\r\n", cell(session.Name+" ("+session.Project+")", 55))
	emitf(w, "│  Method: %-56s│\r\n", cell(req.Method, 56))
	emitf(w, "│  Host:   %-56s│\r\n", cell(req.Host, 56))
	emitf(w, "│  Path:   %-56s│\r\n", cell(req.Path, 56))

	if len(req.Headers) > 0 {
		emit(w, "├──────────────────────────────────────────────────────────────────┤\r\n")
		for k, v := range req.Headers {
			emitf(w, "│  %-64s│\r\n", cell(k+": "+v, 64))
		}
	}

	if req.Body != "" {
		emit(w, "├──────────────────────────────────────────────────────────────────┤\r\n")
		emit(w, "│  Body preview:                                                   │\r\n")
		emitf(w, "│  %-64s│\r\n", cell(req.Body, 64))
	}

	emit(w, "├──────────────────────────────────────────────────────────────────┤\r\n")
	emit(w, "│  [a]llow    [b]lock    [s]ession-allow    [n]ever-allow          │\r\n")
	emit(w, "└──────────────────────────────────────────────────────────────────┘\r\n")
}
