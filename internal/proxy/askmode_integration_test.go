package proxy

import (
	"testing"
	"time"
)

// TestIntegration_MonitorRestart verifies that a session's proxy is served by
// a monitor that connects after it started, and by the next monitor once that
// one has gone.
func TestIntegration_MonitorRestart(t *testing.T) {
	dir := shortTempDir(t)
	server := newTestAskServer(t, dir, discardLogger())
	socketPath := server.SocketPath()

	conn, monitorDec, monitorEnc := dialAsMonitor(t, socketPath)
	go serveAsMonitor(monitorDec, monitorEnc, allowAll)
	waitForAskMonitor(t, server)

	resp, err := server.Ask(&AskRequest{
		ID:     "sandbox-first-1",
		Method: "GET",
		URL:    "https://example.com/test",
		Host:   "example.com",
		Path:   "/test",
	}, 5*time.Second)
	if err != nil {
		t.Fatalf("Ask failed: %v", err)
	}
	if resp.Action != FilterActionAllow {
		t.Errorf("expected allow, got %s", resp.Action)
	}

	resp2, err := server.Ask(&AskRequest{
		ID:     "sandbox-first-2",
		Method: "POST",
		URL:    "https://example.com/api",
		Host:   "example.com",
		Path:   "/api",
	}, 5*time.Second)
	if err != nil {
		t.Fatalf("second Ask failed: %v", err)
	}
	if resp2.Action != FilterActionAllow {
		t.Errorf("expected allow, got %s", resp2.Action)
	}

	// The monitor disconnects and a new one connects.
	_ = conn.Close()
	waitForMonitorState(t, server, false)

	_, monitorDec2, monitorEnc2 := dialAsMonitor(t, socketPath)
	go serveAsMonitor(monitorDec2, monitorEnc2, blockAll) // Different action to distinguish
	waitForAskMonitor(t, server)

	resp3, err := server.Ask(&AskRequest{
		ID:     "sandbox-first-3",
		Method: "DELETE",
		URL:    "https://example.com/resource",
		Host:   "example.com",
		Path:   "/resource",
	}, 5*time.Second)
	if err != nil {
		t.Fatalf("third Ask failed: %v", err)
	}
	if resp3.Action != FilterActionBlock {
		t.Errorf("expected block from second monitor, got %s", resp3.Action)
	}
}
