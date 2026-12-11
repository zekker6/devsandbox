package logging

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	"google.golang.org/protobuf/proto"
)

func TestScopeNameFor(t *testing.T) {
	cases := map[string]struct {
		entry *Entry
		want  string
	}{
		"component=proxy":   {&Entry{Fields: map[string]any{"component": "proxy"}}, "devsandbox.proxy"},
		"component=mounts":  {&Entry{Fields: map[string]any{"component": "mounts"}}, "devsandbox.mounts"},
		"component=wrapper": {&Entry{Fields: map[string]any{"component": "wrapper"}}, "devsandbox.wrapper"},
		"empty component":   {&Entry{Fields: map[string]any{"component": ""}}, "devsandbox"},
		"missing component": {&Entry{Fields: map[string]any{"event": "session.start"}}, "devsandbox"},
		"non-string":        {&Entry{Fields: map[string]any{"component": 42}}, "devsandbox"},
		"nil fields":        {&Entry{Fields: nil}, "devsandbox"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := scopeNameFor(tc.entry); got != tc.want {
				t.Errorf("scopeNameFor = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOTLPWriter_BuildProtoRequest_GroupsByScope(t *testing.T) {
	w := &OTLPWriter{cfg: OTLPConfig{}}
	now := time.Now()

	entries := []*Entry{
		{Timestamp: now, Level: LevelInfo, Message: "GET /x", Fields: map[string]any{"component": "proxy"}},
		{Timestamp: now, Level: LevelInfo, Message: "mount.decision", Fields: map[string]any{"component": "mounts", "event": "mount.decision"}},
		{Timestamp: now, Level: LevelInfo, Message: "session.start", Fields: map[string]any{"event": "session.start"}}, // no component → "devsandbox"
		{Timestamp: now, Level: LevelInfo, Message: "GET /y", Fields: map[string]any{"component": "proxy"}},            // same scope as first
		{Timestamp: now, Level: LevelInfo, Message: "starting up", Fields: map[string]any{"component": "wrapper"}},
	}

	req := w.buildProtoRequest(otlpBatch{entries: entries, resource: buildResource(nil, nil)})
	if len(req.ResourceLogs) != 1 {
		t.Fatalf("ResourceLogs = %d, want 1", len(req.ResourceLogs))
	}

	got := map[string]int{}
	for _, sl := range req.ResourceLogs[0].ScopeLogs {
		got[sl.Scope.Name] = len(sl.LogRecords)
	}
	want := map[string]int{
		"devsandbox.proxy":   2,
		"devsandbox.mounts":  1,
		"devsandbox":         1,
		"devsandbox.wrapper": 1,
	}
	if len(got) != len(want) {
		t.Fatalf("got scopes %v, want %v", got, want)
	}
	for name, count := range want {
		if got[name] != count {
			t.Errorf("scope %q: got %d records, want %d (full: %+v)", name, got[name], count, got)
		}
	}
}

func TestBuildResource_SessionFieldsDoNotDuplicateKeys(t *testing.T) {
	res := buildResource(
		map[string]string{"deployment.environment": "dev"},
		map[string]any{"session_id": "s1", "pid": 7, "service.name": "spoofed", "deployment.environment": "other"},
	)
	seen := map[string]int{}
	values := map[string]*commonpb.AnyValue{}
	for _, a := range res.Attributes {
		seen[a.Key]++
		values[a.Key] = a.Value
	}
	for k, n := range seen {
		if n != 1 {
			t.Errorf("resource key %q appears %d times", k, n)
		}
	}
	if values["service.name"].GetStringValue() != "devsandbox" {
		t.Errorf("service.name = %v, want devsandbox", values["service.name"])
	}
	if values["deployment.environment"].GetStringValue() != "dev" {
		t.Errorf("configured attribute overridden by a session field: %v", values["deployment.environment"])
	}
	if values["session_id"].GetStringValue() != "s1" || values["pid"].GetIntValue() != 7 {
		t.Errorf("session fields missing from resource: %v", values)
	}
}

// otlpCollector is an OTLP/HTTP receiver that decodes what it is sent.
type otlpCollector struct {
	mu          sync.Mutex
	contentType string
	requests    []*collectorlogs.ExportLogsServiceRequest
}

func (c *otlpCollector) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var req collectorlogs.ExportLogsServiceRequest
	if err := proto.Unmarshal(body, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	c.mu.Lock()
	c.contentType = r.Header.Get("Content-Type")
	c.requests = append(c.requests, &req)
	c.mu.Unlock()
}

func TestOTLPWriter_HTTPSendsProtobufWithSessionFieldsOnResource(t *testing.T) {
	col := &otlpCollector{}
	srv := httptest.NewServer(col)
	defer srv.Close()

	w, err := NewOTLPWriter(OTLPConfig{Endpoint: srv.URL, FlushInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	d := NewDispatcher()
	d.AddWriter(w)
	d.SetSessionFields(map[string]any{"session_id": "s1"})

	if err := d.Event(LevelInfo, "session.end", map[string]any{"exit_code": 0}); err != nil {
		t.Fatal(err)
	}
	// Close alone must deliver the last batch: it is the one holding session.end.
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	col.mu.Lock()
	defer col.mu.Unlock()
	if col.contentType != "application/x-protobuf" {
		t.Errorf("Content-Type = %q, want application/x-protobuf", col.contentType)
	}
	if len(col.requests) != 1 {
		t.Fatalf("collector got %d exports, want 1", len(col.requests))
	}
	rl := col.requests[0].ResourceLogs[0]

	var onResource bool
	for _, a := range rl.Resource.Attributes {
		if a.Key == "session_id" && a.Value.GetStringValue() == "s1" {
			onResource = true
		}
	}
	if !onResource {
		t.Error("session_id missing from the resource")
	}
	rec := rl.ScopeLogs[0].LogRecords[0]
	if rec.Body.GetStringValue() != "session.end" {
		t.Errorf("record body = %q, want session.end", rec.Body.GetStringValue())
	}
	for _, a := range rec.Attributes {
		if a.Key == "session_id" {
			t.Error("session_id repeated on the log record")
		}
	}
}

func TestOTLPWriter_StalledCollectorBoundsCloseAndDropsOverflow(t *testing.T) {
	shortDrain(t, 100*time.Millisecond)
	el, logPath := newTestErrorLogger(t)

	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	w, err := NewOTLPWriter(OTLPConfig{
		Endpoint:      srv.URL,
		BatchSize:     1,
		FlushInterval: time.Hour,
		Timeout:       time.Minute,
		ErrorLogger:   el,
	})
	if err != nil {
		t.Fatal(err)
	}

	// One batch in flight, maxPendingBatches queued, the rest dropped.
	start := time.Now()
	for range maxPendingBatches + 10 {
		_ = w.Write(&Entry{Message: "x"})
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Write blocked on a stalled collector for %s", elapsed)
	}

	start = time.Now()
	if err := w.Close(); err == nil {
		t.Error("Close on a stalled collector returned nil, want a drain-timeout error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Close took %s, want it bounded by the drain timeout", elapsed)
	}

	got := readFile(t, logPath)
	if !strings.Contains(got, "dropped") {
		t.Errorf("error log does not report dropped entries: %q", got)
	}
	if !strings.Contains(got, "failed to send") {
		t.Errorf("error log does not report the aborted exports: %q", got)
	}
}
