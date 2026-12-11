// Package logging provides remote log forwarding capabilities.
package logging

import (
	"maps"
	"sync"
	"time"
)

// Level represents log severity level.
type Level string

const (
	LevelDebug Level = "debug"
	LevelInfo  Level = "info"
	LevelWarn  Level = "warn"
	LevelError Level = "error"
)

// Entry represents a log entry to be forwarded.
type Entry struct {
	Timestamp time.Time
	Level     Level
	Message   string
	Fields    map[string]any
}

// Writer is the interface for log destinations.
//
// Write runs on the caller's goroutine - a proxied response finishing, a
// notice under the notice lock - so it must not block on I/O. A destination
// whose transport can stall queues the entry and returns (see asyncWriter).
type Writer interface {
	// Write sends a log entry to the destination.
	Write(entry *Entry) error

	// Close flushes any buffered data and closes the writer.
	Close() error
}

// resourceFieldsWriter is a Writer that carries the session fields once per
// export, on the OTLP Resource, instead of on every entry. The Dispatcher hands
// such a writer the fields and skips the per-entry merge for it.
type resourceFieldsWriter interface {
	Writer
	SetResourceFields(fields map[string]any)
}

// Dispatcher fans out log entries to multiple writers.
type Dispatcher struct {
	writers       []Writer
	errorLogger   *ErrorLogger
	sessionFields map[string]any
	mu            sync.RWMutex
}

// NewDispatcher creates a new log dispatcher.
func NewDispatcher() *Dispatcher {
	return &Dispatcher{
		writers: make([]Writer, 0),
	}
}

// AddWriter adds a writer to the dispatcher.
func (d *Dispatcher) AddWriter(w Writer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if rw, ok := w.(resourceFieldsWriter); ok && d.sessionFields != nil {
		rw.SetResourceFields(d.sessionFields)
	}
	d.writers = append(d.writers, w)
}

// SetSessionFields stores per-session fields that are merged into every
// dispatched Entry's Fields map at Write time. Per-event keys win on
// collision, so this is a "fill the gaps" merge. A resourceFieldsWriter gets
// them once as resource fields instead. Pass nil to clear.
func (d *Dispatcher) SetSessionFields(fields map[string]any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var cp map[string]any
	if fields != nil {
		cp = make(map[string]any, len(fields))
		maps.Copy(cp, fields)
	}
	d.sessionFields = cp
	for _, w := range d.writers {
		if rw, ok := w.(resourceFieldsWriter); ok {
			rw.SetResourceFields(cp)
		}
	}
}

// Write sends an entry to all registered writers, merging session fields
// into a copy of entry.Fields for writers that carry them per entry. The
// caller-supplied entry is not mutated. Errors from individual writers are
// ignored to ensure delivery to other writers.
func (d *Dispatcher) Write(entry *Entry) error {
	d.mu.RLock()
	defer d.mu.RUnlock()

	var merged *Entry
	for _, w := range d.writers {
		if _, ok := w.(resourceFieldsWriter); ok || len(d.sessionFields) == 0 {
			_ = w.Write(entry)
			continue
		}
		if merged == nil {
			fields := make(map[string]any, len(entry.Fields)+len(d.sessionFields))
			maps.Copy(fields, d.sessionFields)
			maps.Copy(fields, entry.Fields)
			copyEntry := *entry
			copyEntry.Fields = fields
			merged = &copyEntry
		}
		_ = w.Write(merged)
	}

	return nil
}

// Close closes all registered writers and the error logger.
func (d *Dispatcher) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	for _, w := range d.writers {
		_ = w.Close()
	}

	if d.errorLogger != nil {
		_ = d.errorLogger.Close()
	}

	d.writers = nil
	return nil
}

// Event dispatches a structured event entry: Message and Fields["event"] are
// both set to name, the supplied fields are merged in (caller-supplied map is
// not mutated), and the entry is written through the dispatcher. The "event"
// key is always the helper-controlled name even if the caller passed one.
func (d *Dispatcher) Event(level Level, name string, fields map[string]any) error {
	merged := make(map[string]any, len(fields)+1)
	maps.Copy(merged, fields)
	merged["event"] = name

	return d.Write(&Entry{
		Timestamp: time.Now(),
		Level:     level,
		Message:   name,
		Fields:    merged,
	})
}

// HasWriters returns true if the dispatcher has any writers registered.
func (d *Dispatcher) HasWriters() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.writers) > 0
}
