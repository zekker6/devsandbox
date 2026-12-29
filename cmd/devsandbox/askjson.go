package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"devsandbox/internal/proxy"
)

// askJSONSchema is the version of the JSON-line contract of
// `proxy monitor --json`. Fields are added only. A removed or changed field
// increments it.
const askJSONSchema = 1

// The words of the contract. A change to one is a change to the schema.
const (
	askJSONTypeHello    = "hello"
	askJSONTypeSession  = "session"
	askJSONTypeRequest  = "request"
	askJSONTypeResolved = "resolved"
	askJSONTypeError    = "error"

	askJSONStateConnected    = "connected"
	askJSONStateDisconnected = "disconnected"

	askJSONBySelf  = "self"
	askJSONByOther = "other"
	askJSONByProxy = "proxy"
)

// monitorOptions holds the flags of `proxy monitor`.
type monitorOptions struct {
	json    bool
	observe bool
	project bool
}

func (o monitorOptions) validate(args []string) error {
	if o.observe && !o.json {
		return errors.New("--observe requires --json")
	}
	if len(args) > 0 && args[0] == "" {
		return errors.New("the socket path is empty")
	}
	if o.project && len(args) > 0 {
		return errors.New("--project cannot be used with a socket path")
	}
	return nil
}

type askJSONHelloLine struct {
	Type   string `json:"type"`
	Schema int    `json:"schema"`
}

type askJSONSession struct {
	Type    string `json:"type"`
	State   string `json:"state"`
	Session string `json:"session"`
	Name    string `json:"name"`
	Project string `json:"project"`
	PID     int    `json:"pid"`
	Pane    string `json:"pane,omitempty"`
}

type askJSONRequest struct {
	Type     string            `json:"type"`
	ID       string            `json:"id"`
	Session  string            `json:"session"`
	Method   string            `json:"method"`
	URL      string            `json:"url"`
	Host     string            `json:"host"`
	Path     string            `json:"path"`
	Headers  map[string]string `json:"headers"`
	Body     string            `json:"body"`
	Deadline time.Time         `json:"deadline"`
}

type askJSONResolved struct {
	Type     string           `json:"type"`
	ID       string           `json:"id"`
	Session  string           `json:"session"`
	Outcome  proxy.AskOutcome `json:"outcome"`
	Remember bool             `json:"remember"`
	By       string           `json:"by"`
}

type askJSONError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
	Session string `json:"session,omitempty"`
	ID      string `json:"id,omitempty"`
}

func askJSONHello() any {
	return askJSONHelloLine{Type: askJSONTypeHello, Schema: askJSONSchema}
}

// askJSONEvent returns the stdout line of a manager event.
func askJSONEvent(ev askEvent) any {
	switch ev.Kind {
	case askEventSession:
		state := askJSONStateDisconnected
		if ev.Connected {
			state = askJSONStateConnected
		}
		return askJSONSession{
			Type: askJSONTypeSession, State: state, Session: ev.Session.ID, Name: ev.Session.Name,
			Project: ev.Session.Project, PID: ev.Session.PID, Pane: ev.Session.Pane,
		}
	case askEventRequest:
		req := ev.Request
		headers := req.Headers
		if headers == nil {
			headers = map[string]string{}
		}
		return askJSONRequest{
			Type: askJSONTypeRequest, ID: req.ID, Session: ev.Session.ID, Method: req.Method, URL: req.URL,
			Host: req.Host, Path: req.Path, Headers: headers, Body: req.Body, Deadline: req.Deadline,
		}
	case askEventResolved:
		by := askJSONByOther
		switch {
		case ev.Resolved.Self:
			by = askJSONBySelf
		case ev.Resolved.Outcome == proxy.AskOutcomeTimeout || ev.Resolved.Outcome == proxy.AskOutcomeCancelled:
			by = askJSONByProxy
		}
		return askJSONResolved{
			Type: askJSONTypeResolved, ID: ev.Resolved.ID, Session: ev.Session.ID,
			Outcome: ev.Resolved.Outcome, Remember: ev.Resolved.Remember, By: by,
		}
	default:
		return askJSONError{Type: askJSONTypeError, Message: ev.Message, Session: ev.Session.ID}
	}
}

// encodeAskJSONLine returns v as one JSON line in which every Cc and Cf rune
// is a \uXXXX escape. encoding/json escapes C0 only, and a consumer can show
// the raw line on a host terminal, where DEL, a C1 control such as U+009B or
// a bidi override would act. A JSON decoder returns the same strings.
func encodeAskJSONLine(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var line bytes.Buffer
	// Marshal output is valid UTF-8 with no raw C0 rune, so every rune
	// replaced here is inside a string.
	for _, r := range string(raw) {
		switch {
		case !unicode.IsControl(r) && !unicode.Is(unicode.Cf, r):
			line.WriteRune(r)
		case r > 0xFFFF:
			hi, lo := utf16.EncodeRune(r)
			fmt.Fprintf(&line, `\u%04x\u%04x`, hi, lo)
		default:
			fmt.Fprintf(&line, `\u%04x`, r)
		}
	}
	line.WriteByte('\n')
	return line.Bytes(), nil
}

// askJSONWriter writes lines from the event loop and the stdin reader. The
// first write error is kept: a consumer that is gone ends the command.
type askJSONWriter struct {
	mu  sync.Mutex
	w   io.Writer
	err error
}

func (w *askJSONWriter) write(v any) error {
	line, err := encodeAskJSONLine(v)
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return w.err
	}
	if err == nil {
		_, err = w.w.Write(line)
	}
	if err != nil {
		w.err = fmt.Errorf("failed to write to stdout: %w", err)
	}
	return w.err
}

func (w *askJSONWriter) failure() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// serveAskJSON runs m, writes its events to out as JSON lines and sends the
// decisions read from in. A nil in is not read. It returns when m ends, when
// ctx is cancelled, or with an error when out cannot be written.
//
// The cancel does not wait for the lines in flight: a write to a consumer that
// stopped reading blocks for as long as the consumer lives, and a signal has
// to end the command anyway.
func serveAskJSON(ctx context.Context, m *askManager, in io.Reader, out io.Writer) error {
	done := make(chan error, 1)
	go func() { done <- streamAskJSON(ctx, m, in, out) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return nil
	}
}

func streamAskJSON(ctx context.Context, m *askManager, in io.Reader, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	w := &askJSONWriter{w: out}
	if err := w.write(askJSONHello()); err != nil {
		return err
	}

	done := make(chan error, 1)
	go func() { done <- m.Run(ctx) }()

	if in != nil {
		go func() {
			if readAskJSONDecisions(in, m, w) != nil {
				cancel()
			}
		}()
	}

	for ev := range m.Events() {
		if w.write(askJSONEvent(ev)) != nil {
			cancel()
			break
		}
	}
	runErr := <-done
	if err := w.failure(); err != nil {
		return err
	}
	return runErr
}

// readAskJSONDecisions sends one decision for each valid line of in until in
// ends. A line that is not a decision on an open request gets an error line
// and sends nothing. Only a failed write to stdout is returned.
func readAskJSONDecisions(in io.Reader, m *askManager, w *askJSONWriter) error {
	br := bufio.NewReader(in)
	for {
		line, readErr := br.ReadBytes('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			// What line holds is cut off, so it is not a decision.
			return w.write(askJSONError{Type: askJSONTypeError, Message: fmt.Sprintf("Failed to read stdin, no more decisions are read: %v", readErr)})
		}
		// JSON white space only: bytes.TrimSpace also takes what makes a line
		// malformed, such as a vertical tab.
		if line = bytes.Trim(line, " \t\r\n"); len(line) > 0 {
			if msg := decideAskJSONLine(line, m); msg != nil {
				if err := w.write(*msg); err != nil {
					return err
				}
			}
		}
		if readErr != nil {
			// The stream continues as a reader only.
			return nil
		}
	}
}

// decideAskJSONLine sends the decision of one stdin line, or returns the
// error line that says why it sent none.
func decideAskJSONLine(line []byte, m *askManager) *askJSONError {
	d, err := proxy.DecodeAskResponse(line)
	if err != nil {
		return &askJSONError{Type: askJSONTypeError, Message: fmt.Sprintf("Invalid decision line: %v", err)}
	}
	if d.Action != proxy.FilterActionAllow && d.Action != proxy.FilterActionBlock {
		return &askJSONError{Type: askJSONTypeError, Message: fmt.Sprintf("Unknown action %q: use %q or %q", d.Action, proxy.FilterActionAllow, proxy.FilterActionBlock), ID: d.ID}
	}
	err = m.Decide(d.ID, d.Action, d.Remember)
	switch {
	case errors.Is(err, errAskUnknownRequest):
		return &askJSONError{Type: askJSONTypeError, Message: "No open request with this id", ID: d.ID}
	case err != nil:
		return &askJSONError{Type: askJSONTypeError, Message: err.Error(), ID: d.ID}
	}
	return nil
}

// jsonAskManager returns the manager `proxy monitor --json` serves: one
// socket, the sandbox of the current project, or every sandbox under the
// sandbox base.
func jsonAskManager(args []string, opts monitorOptions, interval time.Duration) (*askManager, error) {
	role := proxy.AskRoleMonitor
	if opts.observe {
		role = proxy.AskRoleObserver
	}
	if len(args) > 0 {
		return newAskSocketManager(args[0], role), nil
	}

	if opts.project {
		root, err := projectSandboxRoot()
		if err != nil {
			return nil, err
		}
		return newAskManager(fixedAskRoots(root), role, interval), nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	base, err := configuredSandboxBase(home)
	if err != nil {
		return nil, err
	}
	return newAskManager(allAskRoots(base), role, interval), nil
}

// runProxyMonitorJSON is `proxy monitor --json`: events on out, decisions
// from in. With --observe, in is not read.
func runProxyMonitorJSON(ctx context.Context, args []string, opts monitorOptions, in io.Reader, out io.Writer) error {
	m, err := jsonAskManager(args, opts, askScanInterval)
	if err != nil {
		return err
	}
	if opts.observe {
		in = nil
	}
	return serveAskJSON(ctx, m, in, out)
}
