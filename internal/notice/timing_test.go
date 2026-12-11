package notice

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTimer_NilSafe(t *testing.T) {
	var timer *Timer
	stop := timer.Phase("noop")
	stop()
	timer.Record("noop2", time.Millisecond)
	if entries := timer.Entries(); entries != nil {
		t.Fatalf("nil timer Entries() = %v, want nil", entries)
	}
	if s := timer.Format(); s != "" {
		t.Fatalf("nil timer Format() = %q, want empty", s)
	}
	timer.FlushToInfo()
}

func TestTimer_RecordsAndFormats(t *testing.T) {
	timer := NewTimer()
	timer.Record("config", 1500*time.Microsecond)
	stop := timer.Phase("builder")
	stop()

	entries := timer.Entries()
	if len(entries) != 2 {
		t.Fatalf("len(Entries) = %d, want 2", len(entries))
	}
	if entries[0].Name != "config" || entries[0].Duration != 1500*time.Microsecond {
		t.Errorf("entries[0] = %+v, want config 1.5ms", entries[0])
	}
	if entries[1].Name != "builder" {
		t.Errorf("entries[1].Name = %q, want builder", entries[1].Name)
	}

	out := timer.Format()
	for _, want := range []string{"Startup Timing", "config:", "1.5ms", "builder:"} {
		if !strings.Contains(out, want) {
			t.Errorf("Format() missing %q:\n%s", want, out)
		}
	}
}

func TestTimer_Concurrent(t *testing.T) {
	timer := NewTimer()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			stop := timer.Phase("parallel")
			stop()
		})
	}
	wg.Wait()
	if got := len(timer.Entries()); got != 8 {
		t.Fatalf("len(Entries) = %d, want 8", got)
	}
}
