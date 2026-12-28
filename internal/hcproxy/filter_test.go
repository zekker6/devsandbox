package hcproxy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	testTerminal = "t7"
	testCommand  = "/usr/local/bin/review-overlay"
)

type filterFixture struct {
	filter     *Filter
	projectDir string

	// terminals is herdr-core's record as the stub Lookup reports it.
	terminals map[string]Terminal
}

func newFilterFixture(t *testing.T) *filterFixture {
	t.Helper()
	projectDir := t.TempDir()
	f := &filterFixture{projectDir: projectDir, terminals: map[string]Terminal{}}
	f.filter = NewFilter(FilterConfig{
		TerminalID: testTerminal,
		Commands:   []Command{mustParse(t, testCommand+" --only <file> <output>")},
		ProjectDir: projectDir,
		Lookup: func(_ context.Context, ref string) (Terminal, error) {
			term, ok := f.terminals[ref]
			if !ok {
				return Terminal{}, errors.New("not_found")
			}
			return term, nil
		},
	})
	return f
}

func mustParse(t *testing.T, entry string) Command {
	t.Helper()
	cmd, err := ParseCommand(entry)
	if err != nil {
		t.Fatalf("ParseCommand(%q): %v", entry, err)
	}
	return cmd
}

// runLine builds a terminal.run request as hc PayloadVersion sends it, with
// overrides applied to the params. A nil override value removes the key.
func (f *filterFixture) runLine(t *testing.T, overrides map[string]any) string {
	t.Helper()
	params := map[string]any{
		"argv": []string{testCommand, "--only", "/p/plan.md", "/t/out"}, "caller": testTerminal, "cwd": f.projectDir,
		"die_with_parent": true, "env": map[string]string{}, "keep": false, "labels": map[string]string{},
		"name": "plan-review", "no_notify": true, "no_parent": false, "outlive_parent": false,
		"parent": nil, "rm": true, "timeout": nil, "wait": false,
	}
	for k, v := range overrides {
		if v == nil {
			delete(params, k)
		} else {
			params[k] = v
		}
	}
	return requestLine(t, methodRun, params)
}

func requestLine(t *testing.T, method string, params any) string {
	t.Helper()
	line, err := json.Marshal(map[string]any{"id": 1, "jsonrpc": "2.0", "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	return string(line)
}

// launch runs an allowed terminal.run and records the terminal herdr-core
// would then report under address.
func (f *filterFixture) launch(t *testing.T, address string) {
	t.Helper()
	d := f.filter.Decide(context.Background(), []byte(f.runLine(t, nil)))
	if !d.Allow {
		t.Fatalf("launch denied: %s", d.Reason)
	}
	parent := testTerminal
	f.terminals[address] = Terminal{Address: address, Argv: forwardedParams[runForward](t, d).Argv, Parent: &parent}
}

func forwardedParams[T any](t *testing.T, d Decision) T {
	t.Helper()
	var req request
	if err := json.Unmarshal(d.Forward, &req); err != nil {
		t.Fatalf("forwarded line is not a request: %v", err)
	}
	var p T
	if err := json.Unmarshal(req.Params, &p); err != nil {
		t.Fatalf("forwarded params: %v", err)
	}
	return p
}

func TestDecideRunForwardsListedCommandAndPinsOptions(t *testing.T) {
	f := newFilterFixture(t)
	d := f.filter.Decide(context.Background(), []byte(f.runLine(t, nil)))
	if !d.Allow {
		t.Fatalf("captured hc request denied: %s", d.Reason)
	}
	p := forwardedParams[runForward](t, d)
	if want := []string{testCommand, "--only", "/p/plan.md", "/t/out"}; !slices.Equal(p.Argv, want) {
		t.Errorf("argv = %q, want %q", p.Argv, want)
	}
	if p.Caller != testTerminal || p.Cwd != resolvedPath(t, f.projectDir) || p.Keep || p.NoParent || p.OutliveParent || p.Wait || len(p.Env) != 0 || len(p.Labels) != 0 {
		t.Errorf("pinned options drifted: %+v", p)
	}
}

func TestDecideRunRejections(t *testing.T) {
	f := newFilterFixture(t)
	outside := t.TempDir()
	other := "t9"
	tests := []struct {
		name      string
		overrides map[string]any
	}{
		{"unlisted program", map[string]any{"argv": []string{"/bin/sh", "-c", "id"}}},
		{"listed program by name", map[string]any{"argv": []string{"review-overlay"}}},
		{"listed program by another spelling", map[string]any{"argv": []string{"/usr/local/bin/../bin/review-overlay"}}},
		{"listed program as an argument", map[string]any{"argv": []string{"/usr/bin/env", testCommand}}},
		{"empty argv", map[string]any{"argv": []string{}}},
		{"no arguments", map[string]any{"argv": []string{testCommand}}},
		{"missing argument", map[string]any{"argv": []string{testCommand, "--only", "a"}}},
		{"extra argument", map[string]any{"argv": []string{testCommand, "--only", "a", "b", "c"}}},
		{"fixed word replaced", map[string]any{"argv": []string{testCommand, "--exec", "a", "b"}}},
		{"control character in placeholder", map[string]any{"argv": []string{testCommand, "--only", "a\x1b[2Jb", "b"}}},
		{"oversized placeholder", map[string]any{"argv": []string{testCommand, "--only", strings.Repeat("a", maxArgBytes+1), "b"}}},
		{"shell line", map[string]any{"line": "id"}},
		{"no caller", map[string]any{"caller": nil}},
		{"foreign caller", map[string]any{"caller": other}},
		{"foreign parent", map[string]any{"parent": other}},
		{"no parent", map[string]any{"no_parent": true}},
		{"outlives parent", map[string]any{"outlive_parent": true}},
		{"keep", map[string]any{"keep": true}},
		{"env override", map[string]any{"env": map[string]string{"PATH": "/x"}}},
		{"other machine", map[string]any{"on": "vps"}},
		{"display", map[string]any{"display": map[string]any{"fg": "#fff"}}},
		{"size", map[string]any{"size": map[string]int{"cols": 1, "rows": 1}}},
		{"wait", map[string]any{"wait": true}},
		{"bad name", map[string]any{"name": "Plan Review"}},
		{"timeout out of range", map[string]any{"timeout": 1e9}},
		{"cwd outside project", map[string]any{"cwd": outside}},
		{"no cwd", map[string]any{"cwd": nil}},
		{"label", map[string]any{"labels": map[string]string{"herdr.space": "s1"}}},
		{"unknown option", map[string]any{"new_option": true}},
		{"case-variant option", map[string]any{"ARGV": []string{"id"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := f.filter.Decide(context.Background(), []byte(f.runLine(t, tt.overrides)))
			if d.Allow {
				t.Fatalf("allowed, forwarding %s", d.Forward)
			}
		})
	}
}

func TestDecideRunWithoutCommandsDeniesEverything(t *testing.T) {
	f := newFilterFixture(t)
	f.filter.cfg.Commands = nil
	if d := f.filter.Decide(context.Background(), []byte(f.runLine(t, nil))); d.Allow {
		t.Fatal("a filter with no listed command allowed a launch")
	}
}

func resolvedPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// TestDecideRunForwardsTheCheckedCwd: the filter resolved cwd, compared it and
// forwarded the spelling it was sent, so a link the sandbox repointed after
// the check started the command at the new target.
func TestDecideRunForwardsTheCheckedCwd(t *testing.T) {
	f := newFilterFixture(t)
	nested := filepath.Join(resolvedPath(t, f.projectDir), "sub")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(f.projectDir, "link")
	if err := os.Symlink(nested, link); err != nil {
		t.Fatal(err)
	}
	d := f.filter.Decide(context.Background(), []byte(f.runLine(t, map[string]any{"cwd": link})))
	if !d.Allow {
		t.Fatalf("a cwd that stays in the project through a link was denied: %s", d.Reason)
	}
	if p := forwardedParams[runForward](t, d); p.Cwd != nested {
		t.Errorf("forwarded cwd = %q, want the resolved %q", p.Cwd, nested)
	}
}

func TestDecideRunSymlinkedCwdOutsideProjectIsDenied(t *testing.T) {
	f := newFilterFixture(t)
	link := filepath.Join(f.projectDir, "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatal(err)
	}
	if d := f.filter.Decide(context.Background(), []byte(f.runLine(t, map[string]any{"cwd": link}))); d.Allow {
		t.Fatal("a cwd that leaves the project through a symlink was allowed")
	}
}

func TestDecideTerminalMethodsFollowLaunchedTerminalOnly(t *testing.T) {
	f := newFilterFixture(t)
	f.launch(t, "t8")
	// The user's own terminal, a sibling child that this session did not
	// launch, and a terminal named like the launched one's address.
	parent := testTerminal
	f.terminals["t3"] = Terminal{Address: "t3", Argv: []string{"claude"}}
	f.terminals["t5"] = Terminal{Address: "t5", Argv: []string{"/bin/sh", testCommand}, Parent: &parent}
	// The listed command, started by a terminal other than the sandbox's.
	other := "t3"
	f.terminals["t6"] = Terminal{Address: "t6", Argv: []string{testCommand, "--only", "a", "b"}, Parent: &other}
	// The listed program in a shape no entry permits.
	f.terminals["t4"] = Terminal{Address: "t4", Argv: []string{testCommand, "--exec", "a", "b"}, Parent: &parent}
	f.terminals["review"] = f.terminals["t8"]

	for _, method := range []string{methodGet, methodWait, methodKill, methodRm} {
		for ref, want := range map[string]bool{"t8": true, "review": true, "t3": false, "t5": false, "t6": false, "t4": false, "t99": false, "vps/t8": false} {
			params := map[string]any{"caller": testTerminal, "terminal": ref}
			d := f.filter.Decide(context.Background(), []byte(requestLine(t, method, params)))
			if d.Allow != want {
				t.Errorf("%s %s: allow = %v, want %v (%s)", method, ref, d.Allow, want, d.Reason)
			}
			if d.Allow && !strings.Contains(string(d.Forward), `"terminal":"t8"`) {
				t.Errorf("%s %s: forwarded %s, want the address from herdr-core's record", method, ref, d.Forward)
			}
		}
	}
}

func TestDecideGetAllowsOwnTerminal(t *testing.T) {
	f := newFilterFixture(t)
	d := f.filter.Decide(context.Background(), []byte(requestLine(t, methodGet, map[string]any{"caller": testTerminal, "terminal": testTerminal})))
	if !d.Allow {
		t.Fatalf("own terminal record denied: %s", d.Reason)
	}
}

func TestDecideWaitRejectsScreenAndChildren(t *testing.T) {
	f := newFilterFixture(t)
	f.launch(t, "t8")
	for name, extra := range map[string]map[string]any{
		"children": {"children": "all"},
		"output":   {"output": "ready"},
		"timeout":  {"timeout": -1},
		"caller":   {"caller": "t9"},
	} {
		params := map[string]any{"caller": testTerminal, "children": nil, "output": nil, "terminal": "t8", "timeout": nil}
		for k, v := range extra {
			params[k] = v
		}
		if d := f.filter.Decide(context.Background(), []byte(requestLine(t, methodWait, params))); d.Allow {
			t.Errorf("%s: allowed, forwarding %s", name, d.Forward)
		}
	}
}

func TestDecideDeniesEveryOtherMethod(t *testing.T) {
	f := newFilterFixture(t)
	for _, method := range []string{
		"hello", "server.stop", "terminal.list", "terminal.read", "terminal.send", "terminal.keys",
		"terminal.attach", "terminal.put", "terminal.label", "terminal.keep", "machine.exec",
		"file.read", "file.write", "file.edit", "doc.get", "doc.set", "events.subscribe", "machine.add",
	} {
		if d := f.filter.Decide(context.Background(), []byte(requestLine(t, method, map[string]any{}))); d.Allow {
			t.Errorf("%s was allowed", method)
		}
	}
}

func TestDecideDeniesMalformedEnvelopes(t *testing.T) {
	f := newFilterFixture(t)
	for name, line := range map[string]string{
		"not json":        `{`,
		"notification":    `{"jsonrpc":"2.0","method":"terminal.get","params":{"terminal":"t7"}}`,
		"null id":         `{"jsonrpc":"2.0","id":null,"method":"terminal.get","params":{"terminal":"t7"}}`,
		"object id":       `{"jsonrpc":"2.0","id":{},"method":"terminal.get","params":{"terminal":"t7"}}`,
		"wrong version":   `{"jsonrpc":"1.0","id":1,"method":"terminal.get","params":{"terminal":"t7"}}`,
		"case-variant":    `{"jsonrpc":"2.0","id":1,"method":"terminal.get","METHOD":"server.stop","params":{"terminal":"t7"}}`,
		"repeated method": `{"jsonrpc":"2.0","id":1,"method":"terminal.get","method":"server.stop","params":{"terminal":"t7"}}`,
		"trailing data":   `{"jsonrpc":"2.0","id":1,"method":"terminal.get","params":{"terminal":"t7"}} {}`,
	} {
		if d := f.filter.Decide(context.Background(), []byte(line)); d.Allow {
			t.Errorf("%s: allowed, forwarding %s", name, d.Forward)
		}
	}
}

func TestDecideWithoutTerminalIDDeniesEverything(t *testing.T) {
	f := newFilterFixture(t)
	f.filter.cfg.TerminalID = ""
	// An empty id must not match a request that names an empty caller.
	line := requestLine(t, methodGet, map[string]any{"caller": "", "terminal": ""})
	if d := f.filter.Decide(context.Background(), []byte(line)); d.Allow {
		t.Fatal("a filter with no host terminal id allowed a request")
	}
}

func TestDenyResponseEchoesID(t *testing.T) {
	var resp errorResponse
	if err := json.Unmarshal(denyResponse(json.RawMessage(`"abc"`), "nope"), &resp); err != nil {
		t.Fatal(err)
	}
	if string(resp.ID) != `"abc"` || resp.Error.Data.Kind != "forbidden" || !strings.Contains(resp.Error.Message, "nope") {
		t.Errorf("unexpected denial: %+v", resp)
	}
}
