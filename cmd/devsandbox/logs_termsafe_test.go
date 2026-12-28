package main

import (
	"io"
	"os"
	"strings"
	"testing"
	"time"
	"unicode"

	"devsandbox/internal/proxy"
)

// TestProxyLogPrinters_ShowControlCharactersAsText: a request URL and both
// bodies are sandbox and server bytes. The proxy refuses an ASCII control
// character in a request target, but a C1 control passes in the query and a
// body can hold anything, so every printer must show them as text.
func TestProxyLogPrinters_ShowControlCharactersAsText(t *testing.T) {
	entry := proxy.RequestLog{
		Timestamp:    time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Method:       "POST",
		URL:          "https://example.com/p?q=\u009b2J\u202egnp.exe",
		StatusCode:   200,
		RequestBody:  []byte("{\"k\":\"\x1b]0;owned\x07\"}"),
		ResponseBody: []byte("ok\x1b[2J\u009b1;1H\xff"),
	}

	printers := map[string]func(){
		"line":    func() { printProxyLogLine(&entry, true, true) },
		"compact": func() { printProxyLogCompactLine(&entry, true) },
		"table": func() {
			if err := printProxyLogsTable([]proxy.RequestLog{entry}, true, true); err != nil {
				t.Errorf("printProxyLogsTable: %v", err)
			}
		},
	}
	for name, print := range printers {
		t.Run(name, func(t *testing.T) {
			out := captureStdoutText(t, print)
			for _, r := range out {
				if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == unicode.ReplacementChar) {
					t.Fatalf("output holds %U, a character a terminal acts on:\n%q", r, out)
				}
			}
			if !strings.Contains(out, `\u009b2J`) {
				t.Errorf("the URL's control character is not shown as text:\n%q", out)
			}
			if name != "compact" && !strings.Contains(out, `{"k":"\x1b]0;owned`) {
				t.Errorf("the request body lost its quotes or its escape:\n%q", out)
			}
		})
	}
}

func TestTruncateLogBody_CutsOnARuneBoundary(t *testing.T) {
	got := truncateLogBody([]byte(strings.Repeat("é", 300)), 200)
	if want := strings.Repeat("é", 197) + "..."; got != want {
		t.Errorf("truncateLogBody = %q, want %q", got, want)
	}
}

func captureStdoutText(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		data, _ := io.ReadAll(r)
		done <- string(data)
	}()
	fn()
	os.Stdout = orig
	if err := w.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	return <-done
}
