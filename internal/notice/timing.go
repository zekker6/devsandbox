package notice

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// TimingEntry records the duration of a single named startup phase.
type TimingEntry struct {
	Name     string
	Duration time.Duration
}

// Timer records startup phase durations for DEVSANDBOX_DEBUG diagnostics.
// A nil *Timer is a no-op so callers pay no overhead when debug timing is off.
type Timer struct {
	mu      sync.Mutex
	start   time.Time
	entries []TimingEntry
}

// NewTimer starts a new startup timer anchored at the current time.
func NewTimer() *Timer {
	return &Timer{start: time.Now()}
}

// Phase begins timing a named startup phase and returns a stop callback that
// records its elapsed duration. Safe on a nil receiver and safe for concurrent
// calls from parallel startup goroutines.
func (t *Timer) Phase(name string) func() {
	if t == nil {
		return func() {}
	}
	begin := time.Now()
	return func() {
		t.Record(name, time.Since(begin))
	}
}

// Record appends a completed phase measurement. Safe on a nil receiver.
func (t *Timer) Record(name string, d time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.entries = append(t.entries, TimingEntry{Name: name, Duration: d})
	t.mu.Unlock()
}

// Entries returns a copy of all recorded phase entries in completion order.
func (t *Timer) Entries() []TimingEntry {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]TimingEntry, len(t.entries))
	copy(out, t.entries)
	return out
}

// Format renders a compact summary of recorded startup phases and total
// wall-clock elapsed time since NewTimer. Returns "" on a nil receiver.
func (t *Timer) Format() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	entries := make([]TimingEntry, len(t.entries))
	copy(entries, t.entries)
	total := time.Since(t.start)
	t.mu.Unlock()

	maxName := 0
	for _, e := range entries {
		if len(e.Name) > maxName {
			maxName = len(e.Name)
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "=== Startup Timing (total: %s) ===\n", formatDuration(total))
	for _, e := range entries {
		fmt.Fprintf(&sb, "  %-*s  %s\n", maxName+1, e.Name+":", formatDuration(e.Duration))
	}
	sb.WriteString("==================================")
	return sb.String()
}

// FlushToInfo emits the formatted timing summary via notice.Info. No-op on nil.
func (t *Timer) FlushToInfo() {
	if t == nil {
		return
	}
	Info("%s", t.Format())
}

func formatDuration(d time.Duration) string {
	if d < time.Millisecond {
		return fmt.Sprintf("%.2fms", float64(d)/float64(time.Millisecond))
	}
	return fmt.Sprintf("%.1fms", float64(d)/float64(time.Millisecond))
}
