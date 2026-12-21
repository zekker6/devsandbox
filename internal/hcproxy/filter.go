package hcproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"unicode/utf8"

	"devsandbox/internal/herdrproxy"
	"devsandbox/internal/socketproxy"
	"devsandbox/internal/termsafe"
)

// herdr-core method names, as verified against 0.1.23.
const (
	methodRun  = "terminal.run"
	methodGet  = "terminal.get"
	methodWait = "terminal.wait"
	methodKill = "terminal.kill"
	methodRm   = "terminal.rm"
)

// maxWaitSeconds bounds how long one request may hold an upstream connection.
const maxWaitSeconds = 3600

// Bounds on the arguments a launch may carry.
const (
	maxArgs     = 64
	maxArgBytes = 4096
)

// nameRe is herdr-core's own rule for a terminal name. It also bounds what a
// request may pass as a terminal reference: an address such as `t7` fits it,
// and `machine/t7`, which names a terminal on another machine, does not.
var nameRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// Terminal is what the filter reads from herdr-core's own record of a terminal.
type Terminal struct {
	Address string   `json:"address"`
	Argv    []string `json:"argv"`
	Parent  *string  `json:"parent"`
}

// Decision is the filter's verdict on one request line.
type Decision struct {
	Allow  bool
	ID     json.RawMessage
	Method string
	Reason string

	// Forward is the line to send upstream when Allow is set.
	Forward []byte
}

// FilterConfig configures a Filter.
type FilterConfig struct {
	// TerminalID is the terminal herdr-core created for this process, read
	// from the host environment. Every request must name it as the caller, and
	// an empty value denies everything.
	TerminalID string

	// Commands lists the programs a launch may run, as absolute host paths the
	// caller has vetted. A launch must name one of them byte for byte as its
	// argv[0]. Empty denies every launch and every request that names a
	// launched terminal.
	Commands []string

	// ProjectDir bounds where a new terminal may start.
	ProjectDir string

	// Lookup returns herdr-core's record of a terminal. Ownership is decided
	// from its answer and never from what the client says.
	Lookup func(ctx context.Context, terminal string) (Terminal, error)
}

// Filter decides whether a request may reach herdr-core.
type Filter struct {
	cfg FilterConfig
}

func NewFilter(cfg FilterConfig) *Filter {
	return &Filter{cfg: cfg}
}

// Decide evaluates one request line. Anything not explicitly permitted is
// denied, including every method without a validator here.
func (f *Filter) Decide(ctx context.Context, raw []byte) Decision {
	req, err := parseRequest(raw)
	if err != nil {
		return Decision{ID: req.ID, Reason: err.Error()}
	}
	d := Decision{ID: req.ID, Method: req.Method}

	if f.cfg.TerminalID == "" {
		d.Reason = "no host terminal id anchors this session"
		return d
	}

	var params any
	var reason string
	switch req.Method {
	case methodRun:
		params, reason = f.decideRun(req.Params)
	case methodGet:
		params, reason = f.decideGet(ctx, req.Params)
	case methodWait:
		params, reason = f.decideWait(ctx, req.Params)
	case methodKill, methodRm:
		params, reason = f.decideEnd(ctx, req.Method, req.Params)
	default:
		reason = fmt.Sprintf("method %q is not permitted", req.Method)
	}
	if reason != "" {
		d.Reason = reason
		return d
	}

	line, err := forward(req.ID, req.Method, params)
	if err != nil {
		d.Reason = err.Error()
		return d
	}
	d.Allow = true
	d.Forward = line
	return d
}

// runParams enumerates every option herdr-core PayloadVersion accepts for
// terminal.run. See PayloadVersion for why the list has to be complete.
type runParams struct {
	Argv          []string          `json:"argv"`
	Caller        *string           `json:"caller"`
	Cwd           *string           `json:"cwd"`
	DieWithParent bool              `json:"die_with_parent"`
	Display       json.RawMessage   `json:"display"`
	Env           map[string]string `json:"env"`
	Keep          bool              `json:"keep"`
	Labels        map[string]string `json:"labels"`
	Line          *string           `json:"line"`
	Name          *string           `json:"name"`
	NoNotify      bool              `json:"no_notify"`
	NoParent      bool              `json:"no_parent"`
	On            *string           `json:"on"`
	OutliveParent bool              `json:"outlive_parent"`
	Parent        *string           `json:"parent"`
	Rm            bool              `json:"rm"`
	Size          json.RawMessage   `json:"size"`
	Timeout       *float64          `json:"timeout"`
	Wait          bool              `json:"wait"`
}

// runForward is the terminal.run request the proxy sends. Options the filter
// pins are constants here, so they cannot follow the client's value.
type runForward struct {
	Argv          []string          `json:"argv"`
	Caller        string            `json:"caller"`
	Cwd           string            `json:"cwd"`
	DieWithParent bool              `json:"die_with_parent"`
	Env           map[string]string `json:"env"`
	Keep          bool              `json:"keep"`
	Labels        map[string]string `json:"labels"`
	Name          *string           `json:"name"`
	NoNotify      bool              `json:"no_notify"`
	NoParent      bool              `json:"no_parent"`
	OutliveParent bool              `json:"outlive_parent"`
	Parent        *string           `json:"parent"`
	Rm            bool              `json:"rm"`
	Timeout       *float64          `json:"timeout"`
	Wait          bool              `json:"wait"`
}

func (f *Filter) decideRun(raw json.RawMessage) (any, string) {
	var p runParams
	if err := strictUnmarshal(raw, &p); err != nil {
		return nil, "terminal.run: " + err.Error()
	}
	if reason := f.callerReason(p.Caller, false); reason != "" {
		return nil, "terminal.run: " + reason
	}

	// Each of these widens what the launch reaches beyond one listed program in
	// one terminal that ends with this session's own.
	switch {
	case p.Line != nil:
		return nil, "terminal.run: a shell line is not permitted, only a listed command"
	case p.On != nil:
		return nil, "terminal.run: another machine is not permitted"
	case len(p.Env) > 0:
		return nil, "terminal.run: an environment override is not permitted"
	case len(p.Labels) > 0:
		// A label places the terminal in the user's window.
		return nil, "terminal.run: labels are not permitted"
	case !isNull(p.Display) || !isNull(p.Size):
		return nil, "terminal.run: display and size are not permitted"
	case p.Keep:
		return nil, "terminal.run: keep is not permitted"
	case p.NoParent || p.OutliveParent:
		return nil, "terminal.run: the terminal must stay a child of the caller"
	case p.Parent != nil && *p.Parent != f.cfg.TerminalID:
		return nil, "terminal.run: parent is not the sandbox's terminal"
	case p.Wait:
		return nil, "terminal.run: wait is not permitted; use terminal.wait"
	case p.Name != nil && !nameRe.MatchString(*p.Name):
		return nil, "terminal.run: name is not a valid terminal name"
	case !validTimeout(p.Timeout):
		return nil, "terminal.run: timeout is out of range"
	}

	// A new terminal must start inside the project. PathWithin resolves
	// symlinks first: the project directory is sandbox-writable, so a plain
	// prefix check could be satisfied by a link pointing anywhere on the host.
	if p.Cwd == nil || f.cfg.ProjectDir == "" || !herdrproxy.PathWithin(*p.Cwd, f.cfg.ProjectDir) {
		return nil, "terminal.run: cwd is not inside the project directory"
	}

	// The program is matched as an exact absolute path, never by name: a bare
	// name is resolved against herdr-core's PATH, which can hold a directory
	// the sandbox writes, and herdr-core reads a bare first word as a template
	// name before that.
	if len(p.Argv) == 0 || !slices.Contains(f.cfg.Commands, p.Argv[0]) {
		return nil, "terminal.run: argv[0] is not a command listed in [tools.hc] commands"
	}
	// herdr-core executes the argv as given, with no shell, so an argument
	// cannot become a command; the listed program has to treat its arguments as
	// untrusted all the same. What is refused here is what would act on the
	// terminal the user looks at.
	if len(p.Argv)-1 > maxArgs {
		return nil, "terminal.run: too many arguments"
	}
	for _, arg := range p.Argv[1:] {
		if len(arg) > maxArgBytes || !utf8.ValidString(arg) || termsafe.HasControlRune(arg) {
			return nil, "terminal.run: an argument is too long or carries control characters"
		}
	}

	return runForward{
		Argv:          p.Argv,
		Caller:        f.cfg.TerminalID,
		Cwd:           *p.Cwd,
		DieWithParent: p.DieWithParent,
		Env:           map[string]string{},
		Labels:        map[string]string{},
		Name:          p.Name,
		NoNotify:      p.NoNotify,
		Rm:            p.Rm,
		Timeout:       p.Timeout,
	}, ""
}

type terminalParams struct {
	Caller   *string `json:"caller"`
	Terminal string  `json:"terminal"`
}

type terminalForward struct {
	Caller   string `json:"caller"`
	Terminal string `json:"terminal"`
}

// decideGet permits reading the sandbox's own terminal record and the record
// of a terminal it launched.
func (f *Filter) decideGet(ctx context.Context, raw json.RawMessage) (any, string) {
	var p terminalParams
	if err := strictUnmarshal(raw, &p); err != nil {
		return nil, "terminal.get: " + err.Error()
	}
	if reason := f.callerReason(p.Caller, true); reason != "" {
		return nil, "terminal.get: " + reason
	}
	if p.Terminal == f.cfg.TerminalID {
		return terminalForward{Caller: f.cfg.TerminalID, Terminal: f.cfg.TerminalID}, ""
	}
	address, reason := f.launched(ctx, p.Terminal)
	if reason != "" {
		return nil, "terminal.get: " + reason
	}
	return terminalForward{Caller: f.cfg.TerminalID, Terminal: address}, ""
}

// decideEnd covers terminal.kill and terminal.rm, which take the same params
// and are permitted only against a terminal this session launched.
func (f *Filter) decideEnd(ctx context.Context, method string, raw json.RawMessage) (any, string) {
	var p terminalParams
	if err := strictUnmarshal(raw, &p); err != nil {
		return nil, method + ": " + err.Error()
	}
	if reason := f.callerReason(p.Caller, true); reason != "" {
		return nil, method + ": " + reason
	}
	address, reason := f.launched(ctx, p.Terminal)
	if reason != "" {
		return nil, method + ": " + reason
	}
	return terminalForward{Caller: f.cfg.TerminalID, Terminal: address}, ""
}

// waitParams enumerates every option herdr-core PayloadVersion accepts for
// terminal.wait.
type waitParams struct {
	Caller   *string         `json:"caller"`
	Children json.RawMessage `json:"children"`
	Output   *string         `json:"output"`
	Terminal *string         `json:"terminal"`
	Timeout  *float64        `json:"timeout"`
}

type waitForward struct {
	Caller   string   `json:"caller"`
	Terminal string   `json:"terminal"`
	Timeout  *float64 `json:"timeout"`
}

func (f *Filter) decideWait(ctx context.Context, raw json.RawMessage) (any, string) {
	var p waitParams
	if err := strictUnmarshal(raw, &p); err != nil {
		return nil, "terminal.wait: " + err.Error()
	}
	if reason := f.callerReason(p.Caller, true); reason != "" {
		return nil, "terminal.wait: " + reason
	}
	switch {
	case !isNull(p.Children):
		// Children of the caller include terminals the user started from it.
		return nil, "terminal.wait: waiting on children is not permitted"
	case p.Output != nil:
		// An output match reads the terminal's screen.
		return nil, "terminal.wait: waiting on output is not permitted"
	case p.Terminal == nil:
		return nil, "terminal.wait: no terminal named"
	case !validTimeout(p.Timeout):
		return nil, "terminal.wait: timeout is out of range"
	}
	address, reason := f.launched(ctx, *p.Terminal)
	if reason != "" {
		return nil, "terminal.wait: " + reason
	}
	return waitForward{Caller: f.cfg.TerminalID, Terminal: address, Timeout: p.Timeout}, ""
}

// callerReason checks the caller a request claims. The hc CLI sends
// HC_TERMINAL_ID, and sends null for the calls that need no caller.
func (f *Filter) callerReason(caller *string, nullOK bool) string {
	if caller == nil {
		if nullOK {
			return ""
		}
		return "no caller named"
	}
	if *caller != f.cfg.TerminalID {
		return "caller is not the sandbox's terminal"
	}
	return ""
}

// launched resolves ref to the address of a terminal this session launched.
//
// Ownership comes from herdr-core's own record, read at the moment of use: the
// terminal must be a child of the sandbox's terminal and must be running a
// listed command. An address remembered from an earlier reply would prove
// less - herdr-core can hand the same address to another terminal after a
// restart - and a name is the client's to choose. The request goes upstream
// with the address the record carries, not the reference given.
func (f *Filter) launched(ctx context.Context, ref string) (string, string) {
	if !nameRe.MatchString(ref) {
		return "", "terminal reference is not a local address or name"
	}
	if f.cfg.Lookup == nil {
		return "", "no terminal was launched by this session"
	}
	t, err := f.cfg.Lookup(ctx, ref)
	if err != nil {
		return "", "cannot read the terminal's record: " + err.Error()
	}
	owned := t.Parent != nil && *t.Parent == f.cfg.TerminalID &&
		len(t.Argv) > 0 && slices.Contains(f.cfg.Commands, t.Argv[0])
	if !owned || !nameRe.MatchString(t.Address) {
		return "", "terminal was not launched by this session"
	}
	return t.Address, ""
}

func validTimeout(t *float64) bool {
	return t == nil || (*t > 0 && *t <= maxWaitSeconds)
}

func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(raw) == "null"
}

// strictUnmarshal decodes params and rejects any field the struct does not
// declare, so an option this filter does not understand is a denial.
func strictUnmarshal(raw json.RawMessage, dst any) error {
	if err := socketproxy.StrictUnmarshal(raw, dst); err != nil {
		return fmt.Errorf("invalid params: %w", err)
	}
	return nil
}
