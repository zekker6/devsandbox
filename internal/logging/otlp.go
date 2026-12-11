package logging

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"

	"devsandbox/internal/version"
)

// OTLPConfig contains OpenTelemetry writer configuration.
type OTLPConfig struct {
	// Endpoint is the OTLP endpoint.
	// For HTTP: "http://localhost:4318/v1/logs"
	// For gRPC: "localhost:4317"
	Endpoint string

	// Protocol is "http" or "grpc" (default: http).
	Protocol string

	// Headers are custom headers (for authentication, etc.).
	Headers map[string]string

	// BatchSize is the number of entries before automatic flush.
	BatchSize int

	// FlushInterval is the maximum time before flushing buffered entries.
	FlushInterval time.Duration

	// Timeout is the request timeout.
	Timeout time.Duration

	// Insecure disables TLS for gRPC connections.
	Insecure bool

	// ResourceAttributes are custom attributes added to the resource.
	ResourceAttributes map[string]string

	// ErrorLogger logs internal errors to a file (optional).
	ErrorLogger *ErrorLogger
}

// maxPendingBatches bounds the batches waiting for the sender. A collector
// that stalls holds at most this many; later batches are dropped and counted.
const maxPendingBatches = 8

// otlpBatch is one export: the entries and the resource current when they were
// flushed.
type otlpBatch struct {
	entries  []*Entry
	resource *resourcepb.Resource
}

// OTLPWriter sends logs to an OpenTelemetry collector.
//
// One sender goroutine exports batches in order. Before, every flush started
// its own goroutine with nothing bounding how many were in flight, and Close
// returned without waiting for the last one - so the final batch, which always
// holds session.end, was usually lost at exit.
type OTLPWriter struct {
	cfg         OTLPConfig
	httpClient  *http.Client
	grpcConn    *grpc.ClientConn
	grpcClient  collectorlogs.LogsServiceClient
	errorLogger *ErrorLogger

	mu       sync.Mutex
	buffer   []*Entry
	resource *resourcepb.Resource
	closing  bool

	done    chan struct{}
	wg      sync.WaitGroup
	batches chan otlpBatch
	sent    chan struct{}
	dropped dropCounter

	// sendCtx parents every export; Close cancels it when the drain deadline
	// passes so a stalled collector cannot hold the process.
	sendCtx     context.Context
	cancelSends context.CancelFunc
}

// NewOTLPWriter creates a new OTLP writer.
func NewOTLPWriter(cfg OTLPConfig) (*OTLPWriter, error) {
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("OTLP endpoint is required")
	}

	// Apply defaults
	if cfg.Protocol == "" {
		cfg.Protocol = "http"
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 100
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 1 * time.Second
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 10 * time.Second
	}

	w := &OTLPWriter{
		cfg:         cfg,
		errorLogger: cfg.ErrorLogger,
		buffer:      make([]*Entry, 0, cfg.BatchSize),
		resource:    buildResource(cfg.ResourceAttributes, nil),
		done:        make(chan struct{}),
		batches:     make(chan otlpBatch, maxPendingBatches),
		sent:        make(chan struct{}),
	}

	// Initialize transport
	switch cfg.Protocol {
	case "grpc":
		if err := w.initGRPC(); err != nil {
			return nil, fmt.Errorf("failed to initialize gRPC: %w", err)
		}
	case "http":
		w.httpClient = &http.Client{Timeout: cfg.Timeout}
	default:
		return nil, fmt.Errorf("unsupported protocol: %s (use 'http' or 'grpc')", cfg.Protocol)
	}

	w.sendCtx, w.cancelSends = context.WithCancel(context.Background())
	go w.sendLoop()

	// Start background flusher
	w.wg.Add(1)
	go w.flushLoop()

	return w, nil
}

func (w *OTLPWriter) initGRPC() error {
	var opts []grpc.DialOption

	if w.cfg.Insecure {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	conn, err := grpc.NewClient(w.cfg.Endpoint, opts...)
	if err != nil {
		return err
	}

	w.grpcConn = conn
	w.grpcClient = collectorlogs.NewLogsServiceClient(conn)
	return nil
}

// SetResourceFields puts the session fields on the OTLP Resource, once per
// export, instead of on every log record. Batches already flushed keep the
// resource they were flushed with.
func (w *OTLPWriter) SetResourceFields(fields map[string]any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.resource = buildResource(w.cfg.ResourceAttributes, fields)
}

// Write buffers a log entry for batched sending.
func (w *OTLPWriter) Write(entry *Entry) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closing {
		return fmt.Errorf("writer is closing")
	}

	w.buffer = append(w.buffer, entry)

	// Flush if batch is full
	if len(w.buffer) >= w.cfg.BatchSize {
		return w.flushLocked()
	}

	return nil
}

// Close flushes remaining entries, waits up to closeDrainTimeout for the
// sender to deliver them, and stops the writer.
func (w *OTLPWriter) Close() error {
	w.mu.Lock()
	if w.closing {
		w.mu.Unlock()
		return nil
	}
	w.closing = true
	w.mu.Unlock()

	// Signal flush loop to stop
	close(w.done)
	w.wg.Wait()

	// Final flush. Write refuses entries once closing is set, so nothing sends
	// on batches after it is closed here.
	w.mu.Lock()
	_ = w.flushLocked()
	close(w.batches)
	w.mu.Unlock()

	var err error
	select {
	case <-w.sent:
	case <-time.After(closeDrainTimeout):
		// Cancelling aborts the export in flight; the batches still queued then
		// fail at once, and send logs each one.
		w.cancelSends()
		<-w.sent
		err = fmt.Errorf("otlp: gave up delivering queued log entries to %s after %s", w.cfg.Endpoint, closeDrainTimeout)
	}
	w.cancelSends()
	w.dropped.report(w.errorLogger, "otlp", "send queue full")

	// Closed only once the sender is done, so the last export is not cut off.
	if w.grpcConn != nil {
		if cerr := w.grpcConn.Close(); cerr != nil && err == nil {
			err = cerr
		}
	}

	return err
}

func (w *OTLPWriter) flushLoop() {
	defer w.wg.Done()

	ticker := time.NewTicker(w.cfg.FlushInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			w.mu.Lock()
			_ = w.flushLocked()
			w.mu.Unlock()
		case <-w.done:
			return
		}
	}
}

// flushLocked hands the buffer to the sender without waiting for it. When the
// sender is too far behind, the batch is dropped and counted.
func (w *OTLPWriter) flushLocked() error {
	if len(w.buffer) == 0 {
		return nil
	}

	b := otlpBatch{entries: w.buffer, resource: w.resource}
	w.buffer = make([]*Entry, 0, w.cfg.BatchSize)

	select {
	case w.batches <- b:
		return nil
	default:
		w.dropped.add(len(b.entries))
		return errQueueFull
	}
}

func (w *OTLPWriter) sendLoop() {
	defer close(w.sent)
	for b := range w.batches {
		w.send(b)
		w.dropped.report(w.errorLogger, "otlp", "send queue full")
	}
}

func (w *OTLPWriter) send(b otlpBatch) {
	ctx, cancel := context.WithTimeout(w.sendCtx, w.cfg.Timeout)
	defer cancel()

	switch w.cfg.Protocol {
	case "grpc":
		w.sendGRPC(ctx, b)
	default:
		w.sendHTTP(ctx, b)
	}
}

// sendHTTP posts the batch as binary protobuf, the encoding every OTLP/HTTP
// receiver must accept (JSON is optional in the spec) and the smaller one.
func (w *OTLPWriter) sendHTTP(ctx context.Context, b otlpBatch) {
	payload, err := proto.Marshal(w.buildProtoRequest(b))
	if err != nil {
		w.errorLogger.LogErrorf("otlp-http", "failed to encode %d entries: %v", len(b.entries), err)
		return
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.cfg.Endpoint, bytes.NewReader(payload))
	if err != nil {
		w.errorLogger.LogErrorf("otlp-http", "failed to create request to %s: %v", w.cfg.Endpoint, err)
		return
	}

	req.Header.Set("Content-Type", "application/x-protobuf")
	for k, v := range w.cfg.Headers {
		req.Header.Set(k, v)
	}

	resp, err := w.httpClient.Do(req)
	if err != nil {
		w.errorLogger.LogErrorf("otlp-http", "failed to send %d entries to %s: %v", len(b.entries), w.cfg.Endpoint, err)
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		w.errorLogger.LogErrorf("otlp-http", "server %s returned status %d for %d entries", w.cfg.Endpoint, resp.StatusCode, len(b.entries))
	}
}

func (w *OTLPWriter) sendGRPC(ctx context.Context, b otlpBatch) {
	request := w.buildProtoRequest(b)

	// Add headers as metadata
	if len(w.cfg.Headers) > 0 {
		md := metadata.New(w.cfg.Headers)
		ctx = metadata.NewOutgoingContext(ctx, md)
	}

	_, err := w.grpcClient.Export(ctx, request)
	if err != nil {
		w.errorLogger.LogErrorf("otlp-grpc", "failed to export %d entries to %s: %v", len(b.entries), w.cfg.Endpoint, err)
	}
}

// buildResource builds the OTLP Resource: the service identity, the configured
// resource attributes, then the session fields. A session field never repeats
// a key already present, since an OTLP Resource must not carry duplicate keys.
func buildResource(configAttrs map[string]string, sessionFields map[string]any) *resourcepb.Resource {
	attrs := []*commonpb.KeyValue{
		{
			Key:   "service.name",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: "devsandbox"}},
		},
		{
			Key:   "service.version",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: version.Version}},
		},
		{
			Key:   "service.commit",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: version.Commit}},
		},
		{
			Key:   "service.dirty",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: version.IsDirty()}},
		},
	}

	if version.DirtyHash != "" {
		attrs = append(attrs, &commonpb.KeyValue{
			Key:   "service.dirty_hash",
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: version.DirtyHash}},
		})
	}

	// Add custom resource attributes
	for k, v := range configAttrs {
		attrs = append(attrs, &commonpb.KeyValue{
			Key:   k,
			Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}},
		})
	}

	seen := make(map[string]bool, len(attrs))
	for _, a := range attrs {
		seen[a.Key] = true
	}
	for _, k := range slices.Sorted(maps.Keys(sessionFields)) {
		if seen[k] {
			continue
		}
		attrs = append(attrs, fieldsToProtoAttributes(map[string]any{k: sessionFields[k]})...)
	}

	return &resourcepb.Resource{Attributes: attrs}
}

func (w *OTLPWriter) buildProtoRequest(b otlpBatch) *collectorlogs.ExportLogsServiceRequest {
	// Group records by their `component` field so each component gets its own
	// InstrumentationScope. Records with no `component` field fall under the
	// "devsandbox" scope as a catch-all.
	byScope := make(map[string][]*logspb.LogRecord)
	scopeOrder := make([]string, 0)

	for _, e := range b.entries {
		record := &logspb.LogRecord{
			TimeUnixNano:         uint64(e.Timestamp.UnixNano()),
			ObservedTimeUnixNano: uint64(time.Now().UnixNano()),
			SeverityNumber:       levelToSeverityNumber(e.Level),
			SeverityText:         string(e.Level),
			Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: e.Message}},
			Attributes:           fieldsToProtoAttributes(e.Fields),
		}
		scope := scopeNameFor(e)
		if _, seen := byScope[scope]; !seen {
			scopeOrder = append(scopeOrder, scope)
		}
		byScope[scope] = append(byScope[scope], record)
	}

	scopeLogs := make([]*logspb.ScopeLogs, 0, len(scopeOrder))
	for _, scope := range scopeOrder {
		scopeLogs = append(scopeLogs, &logspb.ScopeLogs{
			Scope: &commonpb.InstrumentationScope{
				Name:    scope,
				Version: version.Version,
			},
			LogRecords: byScope[scope],
		})
	}

	return &collectorlogs.ExportLogsServiceRequest{
		ResourceLogs: []*logspb.ResourceLogs{
			{
				Resource:  b.resource,
				ScopeLogs: scopeLogs,
			},
		},
	}
}

// scopeNameFor derives the OTLP InstrumentationScope name from the entry's
// `component` field. Components map to "devsandbox.<component>" (e.g.,
// "devsandbox.proxy", "devsandbox.mounts", "devsandbox.wrapper"). Entries
// without a `component` field — synthesized lifecycle/security events emitted
// directly via Dispatcher.Event — fall back to "devsandbox" so they land
// somewhere queryable.
func scopeNameFor(e *Entry) string {
	if comp, ok := e.Fields["component"].(string); ok && comp != "" {
		return "devsandbox." + comp
	}
	return "devsandbox"
}

func levelToSeverityNumber(level Level) logspb.SeverityNumber {
	switch level {
	case LevelDebug:
		return logspb.SeverityNumber_SEVERITY_NUMBER_DEBUG
	case LevelInfo:
		return logspb.SeverityNumber_SEVERITY_NUMBER_INFO
	case LevelWarn:
		return logspb.SeverityNumber_SEVERITY_NUMBER_WARN
	case LevelError:
		return logspb.SeverityNumber_SEVERITY_NUMBER_ERROR
	default:
		return logspb.SeverityNumber_SEVERITY_NUMBER_INFO
	}
}

func fieldsToProtoAttributes(fields map[string]any) []*commonpb.KeyValue {
	if len(fields) == 0 {
		return nil
	}

	attrs := make([]*commonpb.KeyValue, 0, len(fields))
	for k, v := range fields {
		attr := &commonpb.KeyValue{Key: k}
		switch val := v.(type) {
		case string:
			attr.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: val}}
		case int:
			attr.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(val)}}
		case int64:
			attr.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: val}}
		case int32:
			attr.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: int64(val)}}
		case bool:
			attr.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: val}}
		case float64:
			attr.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: val}}
		default:
			attr.Value = &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: fmt.Sprintf("%v", v)}}
		}
		attrs = append(attrs, attr)
	}
	return attrs
}
