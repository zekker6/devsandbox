package hcproxy

import "testing"

func TestParseCommandRejections(t *testing.T) {
	for _, entry := range []string{
		"", "   ",
		"<program> a",
		"/bin/x --file=<path>", // a placeholder inside a word
		"/bin/x <a b>",         // splits into two half-placeholders
		"/bin/x <>",
		"/bin/x <a$b>",
		"/bin/x a>b",
	} {
		if cmd, err := ParseCommand(entry); err == nil {
			t.Errorf("ParseCommand(%q) = %+v, want an error", entry, cmd)
		}
	}
}

func TestCommandMatch(t *testing.T) {
	tests := []struct {
		entry string
		argv  []string
		want  bool
	}{
		{"/bin/x", []string{"/bin/x"}, true},
		{"/bin/x", []string{"/bin/x", "a"}, false},
		{"/bin/x", []string{"x"}, false},
		{"/bin/x <a> <b>", []string{"/bin/x", "1", "2"}, true},
		{"/bin/x <a> <b>", []string{"/bin/x", "1"}, false},
		{"/bin/x <a> <b>", []string{"/bin/x", "1", "2", "3"}, false},
		{"/bin/x   review\t<a>", []string{"/bin/x", "review", "p q; id"}, true},
		{"/bin/x review <a>", []string{"/bin/x", "exec", "p"}, false},
		{"/bin/x <a>", []string{"/bin/x", ""}, true},
		{"/bin/x <a>", []string{"/bin/x", "é"}, true},
		{"/bin/x <a>", []string{"/bin/x", "a\u009bb"}, false}, // C1 CSI
		{"/bin/x <a>", []string{"/bin/x", "\xff"}, false},
		// A placeholder-shaped argument is a value, and a literal is never one.
		{"/bin/x lit", []string{"/bin/x", "<a>"}, false},
		{"/bin/x <a>", []string{"/bin/x", "<a>"}, true},
		{"/bin/x <a>", nil, false},
	}
	for _, tt := range tests {
		cmd, err := ParseCommand(tt.entry)
		if err != nil {
			t.Fatalf("ParseCommand(%q): %v", tt.entry, err)
		}
		if got := cmd.Match(tt.argv); got != tt.want {
			t.Errorf("%q.Match(%q) = %v, want %v", tt.entry, tt.argv, got, tt.want)
		}
	}
}
