package logging

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// blockingWriter blocks every Write until release is closed.
type blockingWriter struct {
	release chan struct{}
	writes  atomic.Int64
	closed  atomic.Bool
}

func (b *blockingWriter) Write(*Entry) error {
	<-b.release
	b.writes.Add(1)
	return nil
}

func (b *blockingWriter) Close() error {
	b.closed.Store(true)
	return nil
}

func shortDrain(t *testing.T, d time.Duration) {
	t.Helper()
	prev := closeDrainTimeout
	closeDrainTimeout = d
	t.Cleanup(func() { closeDrainTimeout = prev })
}

func newTestErrorLogger(t *testing.T) (*ErrorLogger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "errors.log")
	el, err := NewErrorLogger(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = el.Close() })
	return el, path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestAsyncWriter_StalledDestinationDoesNotBlockWrite(t *testing.T) {
	shortDrain(t, 50*time.Millisecond)
	el, logPath := newTestErrorLogger(t)
	inner := &blockingWriter{release: make(chan struct{})}
	defer close(inner.release)
	a := newAsyncWriter(inner, "syslog", el)

	start := time.Now()
	var full int
	for range asyncQueueSize + 10 {
		if err := a.Write(&Entry{Message: "x"}); err == errQueueFull {
			full++
		}
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Write blocked on a stalled destination for %s", elapsed)
	}
	// The worker holds one entry in the blocked Write, the queue the rest.
	if full < 9 {
		t.Errorf("errQueueFull returned %d times, want at least 9", full)
	}

	start = time.Now()
	if err := a.Close(); err == nil {
		t.Error("Close on a stalled destination returned nil, want a drain-timeout error")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("Close took %s, want it bounded by the drain timeout", elapsed)
	}
	if inner.closed.Load() {
		t.Error("stalled destination was closed; Close would have blocked on its write")
	}
	if got := readFile(t, logPath); !strings.Contains(got, "dropped") {
		t.Errorf("error log does not report the dropped entries: %q", got)
	}
}

func TestAsyncWriter_CloseDeliversQueuedEntries(t *testing.T) {
	inner := &blockingWriter{release: make(chan struct{})}
	a := newAsyncWriter(inner, "syslog", nil)
	for range 5 {
		if err := a.Write(&Entry{Message: "x"}); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	close(inner.release)

	if err := a.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if n := inner.writes.Load(); n != 5 {
		t.Errorf("delivered %d entries, want 5", n)
	}
	if !inner.closed.Load() {
		t.Error("destination not closed after a full drain")
	}
	if err := a.Write(&Entry{}); err != errWriterClosed {
		t.Errorf("Write after Close = %v, want errWriterClosed", err)
	}
	if err := a.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
}
