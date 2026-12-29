package proxy

import (
	"bufio"
	"bytes"
	"crypto/sha1" //nolint:gosec // WebSocket handshake mandates SHA-1 (RFC 6455)
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/elazarl/goproxy"

	"devsandbox/internal/logging"
)

func TestNewServer(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 0) // Port 0 for random port

	server, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	if server.ca == nil {
		t.Error("server CA is nil")
	}

	if server.proxy == nil {
		t.Error("server proxy is nil")
	}
}

func TestServerStartStop(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18080)

	server, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	if err := server.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}

	if !server.IsRunning() {
		t.Error("server should be running")
	}

	addr := server.Addr()
	if addr == "" {
		t.Error("server address is empty")
	}

	// Try starting again - should fail
	if err := server.Start(); err == nil {
		t.Error("starting twice should fail")
	}

	if err := server.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}

	if server.IsRunning() {
		t.Error("server should not be running")
	}
}

func TestServerHTTPProxy(t *testing.T) {
	// Start a test HTTP server
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "hello from test server")
	}))
	defer testServer.Close()

	// Start proxy
	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18081)

	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	// Give the server a moment to start
	time.Sleep(100 * time.Millisecond)

	// Create HTTP client that uses proxy
	proxyURL := testProxyURL(proxyServer)
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
		Timeout: 5 * time.Second,
	}

	// Make request through proxy
	resp, err := client.Get(testServer.URL)
	if err != nil {
		t.Fatalf("request through proxy failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("unexpected status: %d", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello from test server" {
		t.Errorf("unexpected body: %s", body)
	}
}

// trustUpstreamCert makes the proxy's upstream transport trust the given
// self-signed test server. goproxy v1.8.4 verifies upstream certificates by
// default (v1.8.3 skipped verification via its tlsClientSkipVerify config), so
// MITM tests that proxy to an httptest TLS server must register that server's
// cert with the proxy's upstream root pool. A fresh *tls.Config is assigned
// rather than mutating the shared default, so other proxies are unaffected.
func trustUpstreamCert(t *testing.T, proxyServer *Server, ts *httptest.Server) {
	t.Helper()
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	proxyServer.proxy.Tr.TLSClientConfig = &tls.Config{RootCAs: pool}
}

func TestServerHTTPSProxy(t *testing.T) {
	// Start a test HTTPS server
	testServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "hello from TLS server")
	}))
	defer testServer.Close()

	// Start proxy
	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18082)

	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	trustUpstreamCert(t, proxyServer, testServer)

	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	time.Sleep(100 * time.Millisecond)

	// Create HTTPS client that uses proxy and trusts our CA
	proxyURL := testProxyURL(proxyServer)

	// Trust both our CA and the test server's CA
	certPool := x509.NewCertPool()
	certPool.AddCert(proxyServer.CA().Certificate)
	certPool.AddCert(testServer.Certificate())

	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				RootCAs:            certPool,
				InsecureSkipVerify: true, // For test server
			},
		},
		Timeout: 5 * time.Second,
	}

	// Make HTTPS request through proxy
	resp, err := client.Get(testServer.URL)
	if err != nil {
		t.Fatalf("HTTPS request through proxy failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("unexpected status: %d", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello from TLS server" {
		t.Errorf("unexpected body: %s", body)
	}
}

func TestServerDynamicPortSelection(t *testing.T) {
	// Create two servers requesting the same port
	// The second should automatically get a different port

	tmpDir1, err := os.MkdirTemp("", "proxy-test-1-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir1) }()

	tmpDir2, err := os.MkdirTemp("", "proxy-test-2-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir2) }()

	// Both request port 18084
	requestedPort := 18084

	cfg1 := newTestConfig(tmpDir1, requestedPort)
	server1, err := NewServer(cfg1)
	if err != nil {
		t.Fatalf("NewServer 1 failed: %v", err)
	}

	if err := server1.Start(); err != nil {
		t.Fatalf("Start 1 failed: %v", err)
	}
	defer func() { _ = server1.Stop() }()

	// Server 1 should get the requested port
	if server1.Port() != requestedPort {
		t.Errorf("server1 should get requested port %d, got %d", requestedPort, server1.Port())
	}

	// Now start second server requesting same port
	cfg2 := newTestConfig(tmpDir2, requestedPort)
	server2, err := NewServer(cfg2)
	if err != nil {
		t.Fatalf("NewServer 2 failed: %v", err)
	}

	if err := server2.Start(); err != nil {
		t.Fatalf("Start 2 failed: %v", err)
	}
	defer func() { _ = server2.Stop() }()

	// Server 2 should get a different port
	if server2.Port() == requestedPort {
		t.Errorf("server2 should get different port than %d", requestedPort)
	}

	// Server 2 should get the next port
	if server2.Port() != requestedPort+1 {
		t.Errorf("server2 should get port %d, got %d", requestedPort+1, server2.Port())
	}

	t.Logf("Server 1 port: %d, Server 2 port: %d", server1.Port(), server2.Port())
}

func TestNewServer_NoMITM(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 0)
	cfg.MITM = false

	server, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer with MITM=false failed: %v", err)
	}

	if server.ca != nil {
		t.Error("CA should be nil when MITM is disabled")
	}
	if server.proxy == nil {
		t.Error("proxy should still be created")
	}
}

func TestServerHTTPS_NoMITM_Tunnels(t *testing.T) {
	// Skip when running inside an environment with a transparent/system proxy.
	// CONNECT tunnel mode uses raw TCP which gets intercepted by the outer proxy,
	// causing the test to fail with EOF. MITM tests work because goproxy uses HTTP
	// transport (which chains through the system proxy correctly).
	if os.Getenv("HTTP_PROXY") != "" || os.Getenv("http_proxy") != "" {
		t.Skip("skipping: CONNECT tunnel test cannot run behind a system proxy")
	}

	// Start a test HTTPS server
	testServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "hello from TLS tunnel")
	}))
	defer testServer.Close()

	// Start proxy with MITM disabled
	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18083)
	cfg.MITM = false

	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}

	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	time.Sleep(100 * time.Millisecond)

	// Create HTTPS client that uses proxy — no proxy CA needed since MITM is off.
	// InsecureSkipVerify is used because httptest.NewTLSServer uses a self-signed cert;
	// the test verifies tunnel functionality, not certificate validation.
	proxyURL := testProxyURL(proxyServer)

	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, //nolint:gosec // test only
			},
		},
		Timeout: 5 * time.Second,
	}

	// Make HTTPS request — should tunnel through without MITM
	resp, err := client.Get(testServer.URL)
	if err != nil {
		t.Fatalf("HTTPS request through tunnel failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("unexpected status: %d", resp.StatusCode)
	}

	body, _ := io.ReadAll(resp.Body)
	if string(body) != "hello from TLS tunnel" {
		t.Errorf("unexpected body: %s", body)
	}
}

// TestServerHEAD_PreservesContentLength is a regression test for a bug where
// the proxy stripped the upstream Content-Length header from HEAD responses
// and substituted Transfer-Encoding: chunked. That breaks OCI/registry clients
// (oras-go, helm, crane, BuildKit, skopeo) which rely on HEAD for manifest
// size validation per RFC 9110 §9.3.2. The root cause was LogResponse
// replacing resp.Body with a fresh NopCloser; goproxy detects the body
// identity changed and drops Content-Length, after which Go's net/http
// switches to chunked encoding. The fix skips body replacement for HEAD.
func TestServerHEAD_PreservesContentLength(t *testing.T) {
	const upstreamLen = "1048576"

	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate an OCI registry manifest endpoint: HEAD returns headers
		// that describe what the eventual GET would return.
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", "sha256:deadbeef")
		w.Header().Set("Content-Length", upstreamLen)
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18085)
	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	time.Sleep(100 * time.Millisecond)

	proxyURL := testProxyURL(proxyServer)
	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
		Timeout: 5 * time.Second,
	}

	req, err := http.NewRequest(http.MethodHead, testServer.URL+"/v2/repo/manifests/v1", nil)
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HEAD through proxy failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("unexpected status: %d", resp.StatusCode)
	}

	// Critical assertion: Content-Length must equal what upstream sent.
	if got := resp.Header.Get("Content-Length"); got != upstreamLen {
		t.Errorf("Content-Length: got %q, want %q (upstream value must be preserved verbatim)", got, upstreamLen)
	}

	// Critical assertion: must NOT be chunked. resp.TransferEncoding is the
	// authoritative field — Go's transport already consumed the header.
	for _, te := range resp.TransferEncoding {
		if te == "chunked" {
			t.Errorf("HEAD response was chunk-encoded; upstream Content-Length must be preserved instead")
		}
	}

	// resp.ContentLength should also reflect the upstream value.
	if resp.ContentLength != 1048576 {
		t.Errorf("resp.ContentLength: got %d, want 1048576", resp.ContentLength)
	}

	// Header passthrough sanity check.
	if got := resp.Header.Get("Docker-Content-Digest"); got != "sha256:deadbeef" {
		t.Errorf("Docker-Content-Digest: got %q, want %q", got, "sha256:deadbeef")
	}
}

// TestServerHEAD_PreservesContentLength_MITM is the same regression test but
// over HTTPS with MITM enabled — the actual configuration where the bug was
// reported (devsandbox MITM proxy in front of an OCI registry). HTTPS MITM
// runs through the same filterResponse code path as plain HTTP, so the fix
// must hold here too.
func TestServerHEAD_PreservesContentLength_MITM(t *testing.T) {
	const upstreamLen = "524"

	testServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
		w.Header().Set("Docker-Content-Digest", "sha256:cafebabe")
		w.Header().Set("Content-Length", upstreamLen)
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18086)
	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	trustUpstreamCert(t, proxyServer, testServer)
	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	time.Sleep(100 * time.Millisecond)

	proxyURL := testProxyURL(proxyServer)

	certPool := x509.NewCertPool()
	certPool.AddCert(proxyServer.CA().Certificate)
	certPool.AddCert(testServer.Certificate())

	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				RootCAs:            certPool,
				InsecureSkipVerify: true, //nolint:gosec // test only
			},
		},
		Timeout: 5 * time.Second,
	}

	req, err := http.NewRequest(http.MethodHead, testServer.URL+"/v2/repo/manifests/v1", nil)
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("HEAD through MITM proxy failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("unexpected status: %d", resp.StatusCode)
	}

	if got := resp.Header.Get("Content-Length"); got != upstreamLen {
		t.Errorf("Content-Length: got %q, want %q (upstream value must be preserved verbatim)", got, upstreamLen)
	}

	for _, te := range resp.TransferEncoding {
		if te == "chunked" {
			t.Errorf("HEAD response was chunk-encoded; upstream Content-Length must be preserved instead")
		}
	}

	if resp.ContentLength != 524 {
		t.Errorf("resp.ContentLength: got %d, want 524", resp.ContentLength)
	}

	if got := resp.Header.Get("Docker-Content-Digest"); got != "sha256:cafebabe" {
		t.Errorf("Docker-Content-Digest: got %q, want %q", got, "sha256:cafebabe")
	}
}

// TestServerSSE_StreamsHeadersWithoutBuffering is a regression test for codex
// (and other SSE clients) failing through the MITM proxy with "Codex SSE
// response headers timed out after 20000ms". The root cause was LogResponse
// calling io.ReadAll on the response body inside goproxy's OnResponse handler:
// goproxy relays the response to the client only after OnResponse returns, so
// reading a long-lived text/event-stream body blocks until the stream closes
// and the client never receives the response headers. The fix passes streaming
// bodies through untouched.
//
// The test server holds the SSE stream open for far longer than the client is
// willing to wait for headers. With the bug, client.Do never returns in time;
// with the fix, headers arrive immediately and the first event streams through
// while the server still holds the connection open.
func TestServerSSE_StreamsHeadersWithoutBuffering(t *testing.T) {
	release := make(chan struct{})

	testServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("test server ResponseWriter does not support flushing")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher.Flush() // send headers immediately

		_, _ = io.WriteString(w, "data: first\n\n")
		flusher.Flush() // send first event, then hold the stream open

		select {
		case <-release:
		case <-time.After(10 * time.Second): // safety net so the goroutine never leaks
		}
		_, _ = io.WriteString(w, "data: second\n\n")
		flusher.Flush()
	}))
	defer testServer.Close()
	defer close(release)

	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18087)
	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	trustUpstreamCert(t, proxyServer, testServer)
	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	time.Sleep(100 * time.Millisecond)

	proxyURL := testProxyURL(proxyServer)
	certPool := x509.NewCertPool()
	certPool.AddCert(proxyServer.CA().Certificate)
	certPool.AddCert(testServer.Certificate())

	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				RootCAs:            certPool,
				InsecureSkipVerify: true, //nolint:gosec // test only
			},
		},
		// No client.Timeout: it would also bound the (intentionally long-lived)
		// body read. We bound header delivery explicitly via the select below.
	}

	req, err := http.NewRequest(http.MethodGet, testServer.URL+"/v1/responses", nil)
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}

	type doResult struct {
		resp *http.Response
		err  error
	}
	done := make(chan doResult, 1)
	go func() {
		resp, err := client.Do(req)
		done <- doResult{resp, err}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("SSE request through MITM proxy failed: %v", res.err)
		}
		defer func() { _ = res.resp.Body.Close() }()

		if got := res.resp.Header.Get("Content-Type"); got != "text/event-stream" {
			t.Errorf("Content-Type: got %q, want text/event-stream", got)
		}

		// The first event must arrive while the server still holds the stream
		// open (release has not been signalled), proving incremental delivery.
		lineCh := make(chan string, 1)
		go func() {
			line, _ := bufio.NewReader(res.resp.Body).ReadString('\n')
			lineCh <- line
		}()
		select {
		case line := <-lineCh:
			if !strings.Contains(line, "first") {
				t.Errorf("first streamed event: got %q, want it to contain %q", line, "first")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out reading first SSE event; proxy is buffering the stream body")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("client.Do did not return within 3s; proxy is buffering SSE response headers")
	}
}

// TestServerStreaming_EmptyContentTypeNotBuffered reproduces the codex failure
// captured in the field: codex's chatgpt.com/backend-api/codex/responses
// streams a response with an EMPTY Content-Type. Earlier media-type-based
// detection did not recognize it as a stream, so the proxy buffered the body
// for 10-80s before relaying headers and codex aborted with "SSE response
// headers timed out after 20000ms". The proxy must stream it through and
// deliver headers immediately regardless of Content-Type.
func TestServerStreaming_EmptyContentTypeNotBuffered(t *testing.T) {
	release := make(chan struct{})

	testServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Errorf("test server ResponseWriter does not support flushing")
			return
		}
		// Deliberately no Content-Type, like codex's streamed responses.
		w.WriteHeader(http.StatusOK)
		flusher.Flush() // headers out immediately

		_, _ = io.WriteString(w, "chunk-1\n")
		flusher.Flush() // first chunk, then hold the stream open

		select {
		case <-release:
		case <-time.After(10 * time.Second):
		}
		_, _ = io.WriteString(w, "chunk-2\n")
		flusher.Flush()
	}))
	defer testServer.Close()
	defer close(release)

	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18089)
	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	trustUpstreamCert(t, proxyServer, testServer)
	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	time.Sleep(100 * time.Millisecond)

	proxyURL := testProxyURL(proxyServer)
	certPool := x509.NewCertPool()
	certPool.AddCert(proxyServer.CA().Certificate)
	certPool.AddCert(testServer.Certificate())

	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				RootCAs:            certPool,
				InsecureSkipVerify: true, //nolint:gosec // test only
			},
		},
	}

	req, _ := http.NewRequest(http.MethodPost, testServer.URL+"/backend-api/codex/responses", nil)

	type doResult struct {
		resp *http.Response
		err  error
	}
	done := make(chan doResult, 1)
	go func() {
		resp, err := client.Do(req)
		done <- doResult{resp, err}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatalf("request through MITM proxy failed: %v", res.err)
		}
		defer func() { _ = res.resp.Body.Close() }()

		lineCh := make(chan string, 1)
		go func() {
			line, _ := bufio.NewReader(res.resp.Body).ReadString('\n')
			lineCh <- line
		}()
		select {
		case line := <-lineCh:
			if !strings.Contains(line, "chunk-1") {
				t.Errorf("first streamed chunk: got %q, want it to contain %q", line, "chunk-1")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out reading first chunk; proxy is buffering the stream body")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("client.Do did not return within 3s; proxy is buffering response headers (empty Content-Type stream)")
	}
}

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// wsAcceptKey computes the Sec-WebSocket-Accept value for a given
// Sec-WebSocket-Key, per RFC 6455 §4.2.2.
func wsAcceptKey(key string) string {
	h := sha1.New() //nolint:gosec // RFC 6455 mandates SHA-1 for the accept key
	_, _ = io.WriteString(h, key+wsGUID)
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// wsWriteFrame writes a single unfragmented text frame (RFC 6455). Client frames
// must be masked; server frames must not be. Payloads are limited to 125 bytes,
// which is all these tests need.
func wsWriteFrame(w io.Writer, payload []byte, mask bool) error {
	if len(payload) > 125 {
		return errors.New("wsWriteFrame: payload too large for test helper")
	}
	frame := []byte{0x81} // FIN + text opcode
	if mask {
		frame = append(frame, 0x80|byte(len(payload)))
		maskKey := []byte{0xAA, 0xBB, 0xCC, 0xDD}
		frame = append(frame, maskKey...)
		for i, b := range payload {
			frame = append(frame, b^maskKey[i%4])
		}
	} else {
		frame = append(frame, byte(len(payload)))
		frame = append(frame, payload...)
	}
	_, err := w.Write(frame)
	return err
}

// wsReadFrame reads a single text frame (RFC 6455), unmasking if needed.
func wsReadFrame(r io.Reader) ([]byte, error) {
	h := make([]byte, 2)
	if _, err := io.ReadFull(r, h); err != nil {
		return nil, err
	}
	masked := h[1]&0x80 != 0
	n := int(h[1] & 0x7f)
	if n > 125 {
		return nil, errors.New("wsReadFrame: extended length not supported in test helper")
	}
	var maskKey []byte
	if masked {
		maskKey = make([]byte, 4)
		if _, err := io.ReadFull(r, maskKey); err != nil {
			return nil, err
		}
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return payload, nil
}

// wsEchoHandler upgrades to WebSocket and echoes the first text frame it
// receives. It hijacks the connection and speaks raw RFC 6455 so the test needs
// no WebSocket dependency.
func wsEchoHandler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !headerHasToken(r.Header.Get("Connection"), "upgrade") ||
			!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			http.Error(w, "expected websocket upgrade", http.StatusBadRequest)
			return
		}
		key := r.Header.Get("Sec-WebSocket-Key")
		if key == "" {
			http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
			return
		}

		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Errorf("server ResponseWriter does not support hijacking")
			return
		}
		conn, buf, err := hj.Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()

		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
			"Upgrade: websocket\r\n" +
			"Connection: Upgrade\r\n" +
			"Sec-WebSocket-Accept: " + wsAcceptKey(key) + "\r\n\r\n")
		if err := buf.Flush(); err != nil {
			return
		}

		payload, err := wsReadFrame(buf)
		if err != nil {
			return
		}
		if err := wsWriteFrame(buf, payload, false); err != nil {
			return
		}
		_ = buf.Flush()
	}
}

func headerHasToken(header, token string) bool {
	for part := range strings.SplitSeq(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}

// TestServerWebSocket_MITMTunnel drives a real WebSocket (WSS) through the MITM
// proxy: CONNECT, TLS interception, the HTTP Upgrade handshake (101), and a
// bidirectional echo over the upgraded connection. This is the codex
// `status=101` upgrade case from the field logs. The fix that stops buffering
// response bodies is what makes this work: goproxy relays a WebSocket by
// type-asserting resp.Body to io.ReadWriter after our OnResponse handler runs;
// the old code read the 101 body with io.ReadAll and replaced it with a
// bytes.Reader, which both stalled the stream and failed the assertion
// ("Unable to use Websocket connection").
func TestServerWebSocket_MITMTunnel(t *testing.T) {
	testServer := httptest.NewTLSServer(wsEchoHandler(t))
	defer testServer.Close()

	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18090)
	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	trustUpstreamCert(t, proxyServer, testServer)
	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	time.Sleep(100 * time.Millisecond)

	proxyURL := testProxyURL(proxyServer)
	certPool := x509.NewCertPool()
	certPool.AddCert(proxyServer.CA().Certificate)
	certPool.AddCert(testServer.Certificate())

	// Transport drives the CONNECT tunnel + MITM TLS, and (since Go 1.12)
	// returns resp.Body as an io.ReadWriteCloser for a 101 upgrade response.
	transport := &http.Transport{
		Proxy: http.ProxyURL(proxyURL),
		TLSClientConfig: &tls.Config{
			RootCAs:            certPool,
			InsecureSkipVerify: true, //nolint:gosec // test only
		},
	}
	defer transport.CloseIdleConnections()

	const wsKey = "dGhlIHNhbXBsZSBub25jZQ==" // RFC 6455 example 16-byte key
	req, err := http.NewRequest(http.MethodGet, testServer.URL+"/ws", nil)
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", wsKey)
	req.Header.Set("Sec-WebSocket-Version", "13")

	type result struct {
		got string
		err error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := transport.RoundTrip(req)
		if err != nil {
			done <- result{err: fmt.Errorf("websocket handshake through MITM proxy failed: %w", err)}
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusSwitchingProtocols {
			done <- result{err: fmt.Errorf("status: got %d, want 101", resp.StatusCode)}
			return
		}
		if got := resp.Header.Get("Sec-WebSocket-Accept"); got != wsAcceptKey(wsKey) {
			done <- result{err: fmt.Errorf("Sec-WebSocket-Accept: got %q, want %q", got, wsAcceptKey(wsKey))}
			return
		}
		conn, ok := resp.Body.(io.ReadWriteCloser)
		if !ok {
			done <- result{err: errors.New("resp.Body is not io.ReadWriteCloser; proxy broke the upgraded connection")}
			return
		}
		if err := wsWriteFrame(conn, []byte("hello websocket"), true); err != nil {
			done <- result{err: fmt.Errorf("write frame: %w", err)}
			return
		}
		echo, err := wsReadFrame(conn)
		if err != nil {
			done <- result{err: fmt.Errorf("read echo frame: %w", err)}
			return
		}
		done <- result{got: string(echo)}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.got != "hello websocket" {
			t.Errorf("echoed message: got %q, want %q", res.got, "hello websocket")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WebSocket exchange did not complete within 5s; proxy is not tunneling the upgrade")
	}
}

// TestServerWebSocket_PlainHTTPNonMITM drives a plain ws:// WebSocket through
// the proxy with MITM disabled. Plain HTTP never uses CONNECT, so this goes
// through goproxy's HTTP handler (http.go) rather than the MITM path
// (https.go), but the upgrade relay is the same: filterResponse (our
// OnResponse) runs first, then goproxy type-asserts resp.Body to io.ReadWriter.
// The response-body streaming fix must keep the 101 body untouched here too.
func TestServerWebSocket_PlainHTTPNonMITM(t *testing.T) {
	testServer := httptest.NewServer(wsEchoHandler(t)) // plain HTTP, not TLS
	defer testServer.Close()

	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18091)
	cfg.MITM = false // transparent mode: no HTTPS interception
	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	time.Sleep(100 * time.Millisecond)

	proxyURL := testProxyURL(proxyServer)
	transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
	defer transport.CloseIdleConnections()

	const wsKey = "dGhlIHNhbXBsZSBub25jZQ==" // RFC 6455 example 16-byte key
	req, err := http.NewRequest(http.MethodGet, testServer.URL+"/ws", nil)
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req.Header.Set("Sec-WebSocket-Key", wsKey)
	req.Header.Set("Sec-WebSocket-Version", "13")

	type result struct {
		got string
		err error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := transport.RoundTrip(req)
		if err != nil {
			done <- result{err: fmt.Errorf("websocket handshake through proxy failed: %w", err)}
			return
		}
		defer func() { _ = resp.Body.Close() }()

		if resp.StatusCode != http.StatusSwitchingProtocols {
			done <- result{err: fmt.Errorf("status: got %d, want 101", resp.StatusCode)}
			return
		}
		if got := resp.Header.Get("Sec-WebSocket-Accept"); got != wsAcceptKey(wsKey) {
			done <- result{err: fmt.Errorf("Sec-WebSocket-Accept: got %q, want %q", got, wsAcceptKey(wsKey))}
			return
		}
		conn, ok := resp.Body.(io.ReadWriteCloser)
		if !ok {
			done <- result{err: errors.New("resp.Body is not io.ReadWriteCloser; proxy broke the upgraded connection")}
			return
		}
		if err := wsWriteFrame(conn, []byte("hello ws plain"), true); err != nil {
			done <- result{err: fmt.Errorf("write frame: %w", err)}
			return
		}
		echo, err := wsReadFrame(conn)
		if err != nil {
			done <- result{err: fmt.Errorf("read echo frame: %w", err)}
			return
		}
		done <- result{got: string(echo)}
	}()

	select {
	case res := <-done:
		if res.err != nil {
			t.Fatal(res.err)
		}
		if res.got != "hello ws plain" {
			t.Errorf("echoed message: got %q, want %q", res.got, "hello ws plain")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WebSocket exchange did not complete within 5s; proxy is not tunneling the plain ws:// upgrade")
	}
}

func TestStripQuery(t *testing.T) {
	tests := []struct {
		in, want string
	}{
		{"https://api.openai.com/v1/responses", "https://api.openai.com/v1/responses"},
		{"https://api.openai.com/v1/responses?token=secret", "https://api.openai.com/v1/responses"},
		{"https://h/p?a=1&b=2", "https://h/p"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := stripQuery(tt.in); got != tt.want {
			t.Errorf("stripQuery(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// syncBuffer is a concurrency-safe io.Writer for capturing proxy.Logger output
// written from goproxy's worker goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestServerDebugLogging verifies that DEVSANDBOX_DEBUG emits the per-request
// lifecycle diagnostics used to investigate the codex SSE timeout: a CONNECT
// line (interception confirmed), a request line, and a response line carrying
// the content-type and streaming detection. This is the output a user inspects
// via `devsandbox logs internal --type proxy`.
func TestServerDebugLogging(t *testing.T) {
	t.Setenv("DEVSANDBOX_DEBUG", "1")

	testServer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: hi\n\n")
	}))
	defer testServer.Close()

	tmpDir, err := os.MkdirTemp("", "proxy-test-*")
	if err != nil {
		t.Fatalf("failed to create temp dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	cfg := newTestConfig(tmpDir, 18088)
	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if !proxyServer.debug {
		t.Fatal("expected debug mode enabled via DEVSANDBOX_DEBUG")
	}
	// Redirect the internal proxy log to an in-memory buffer for assertion.
	buf := &syncBuffer{}
	proxyServer.proxy.Logger = log.New(buf, "", 0)

	trustUpstreamCert(t, proxyServer, testServer)
	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	time.Sleep(100 * time.Millisecond)

	proxyURL := testProxyURL(proxyServer)
	certPool := x509.NewCertPool()
	certPool.AddCert(proxyServer.CA().Certificate)
	certPool.AddCert(testServer.Certificate())

	client := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{
				RootCAs:            certPool,
				InsecureSkipVerify: true, //nolint:gosec // test only
			},
		},
		Timeout: 5 * time.Second,
	}

	req, _ := http.NewRequest(http.MethodGet, testServer.URL+"/v1/responses?token=secret", nil)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request through MITM proxy failed: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	out := buf.String()
	wantContains := []string{
		"DEBUG CONNECT",
		"DEBUG request: GET",
		"DEBUG response: GET",
		"status=200",
		`content-type="text/event-stream"`,
		"streaming=true",
	}
	for _, w := range wantContains {
		if !strings.Contains(out, w) {
			t.Errorf("debug log missing %q\nfull log:\n%s", w, out)
		}
	}
	// Query string carrying a token must never appear in debug logs.
	if strings.Contains(out, "token=secret") {
		t.Errorf("debug log leaked query token:\n%s", out)
	}
}

// TestServerHTTPProxy_BoundsLoggedRequestBody drives the capture bound through
// the whole proxy path: upstream must receive the body intact while the log
// entry records only the configured prefix, marked truncated.
func TestServerHTTPProxy_BoundsLoggedRequestBody(t *testing.T) {
	const bodySize = 64 * 1024
	received := make(chan int, 1)
	testServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("upstream read body: %v", err)
		}
		received <- len(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer testServer.Close()

	tmpDir := t.TempDir()
	cfg := newTestConfig(tmpDir, 0)
	limit := 4096
	cfg.MaxLogBodyBytes = &limit

	proxyServer, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if err := proxyServer.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = proxyServer.Stop() }()

	proxyURL := testProxyURL(proxyServer)
	client := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
		Timeout:   10 * time.Second,
	}

	resp, err := client.Post(testServer.URL, "application/octet-stream",
		strings.NewReader(strings.Repeat("a", bodySize)))
	if err != nil {
		t.Fatalf("request through proxy failed: %v", err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if got := <-received; got != bodySize {
		t.Errorf("upstream received %d bytes, want the full %d", got, bodySize)
	}

	logDir := filepath.Join(tmpDir, LogBaseDirName, ProxyLogDirName)
	entry := waitForLoggedEntry(t, logDir)
	if len(entry.RequestBody) != limit {
		t.Errorf("logged %d body bytes, want cap %d", len(entry.RequestBody), limit)
	}
	if !entry.RequestBodyTruncated {
		t.Error("logged entry does not mark the request body truncated")
	}
}

// waitForLoggedEntry returns the first request-log entry to appear in dir. The
// entry is written when the response body closes, which races the client's
// return from Post.
func waitForLoggedEntry(t *testing.T, dir string) *RequestLog {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		line, _, _ := strings.Cut(readActiveLogFile(t, dir), "\n")
		if line != "" {
			var entry RequestLog
			if err := json.Unmarshal([]byte(line), &entry); err != nil {
				t.Fatalf("parse log entry %q: %v", line, err)
			}
			return &entry
		}
		if time.Now().After(deadline) {
			t.Fatal("no request log entry written")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestServer_CredentialInjector_SpecificityOrder(t *testing.T) {
	cfg := map[string]any{
		"specific": map[string]any{
			"enabled":      true,
			"host":         "api.github.com",
			"header":       "X-Specific",
			"value_format": "specific-{token}",
			"source":       map[string]any{"value": "S"},
		},
		"wide": map[string]any{
			"enabled":      true,
			"host":         "*.github.com",
			"header":       "X-Wide",
			"value_format": "wide-{token}",
			"source":       map[string]any{"value": "W"},
		},
	}
	injs, err := buildInjectors(t, cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Mirror server.go's first-match-wins loop on the pre-sorted slice.
	req := httptest.NewRequest("GET", "https://api.github.com/user", nil)
	for _, inj := range injs {
		if inj.Match(req) {
			inj.Inject(req)
			break
		}
	}
	if req.Header.Get("X-Specific") != "specific-S" {
		t.Errorf("specific injector should win for api.github.com; got X-Specific=%q X-Wide=%q",
			req.Header.Get("X-Specific"), req.Header.Get("X-Wide"))
	}
	if req.Header.Get("X-Wide") != "" {
		t.Errorf("wide injector must not run when specific matched")
	}
}

func TestHandleAskMode_RequestIDsAreRandom(t *testing.T) {
	askServer := newTestAskServer(t, shortTempDir(t), discardLogger())

	var (
		idsMu sync.Mutex
		ids   []string
	)
	startMonitor(t, askServer, func(req AskRequest) AskResponse {
		idsMu.Lock()
		ids = append(ids, req.ID)
		idsMu.Unlock()
		return AskResponse{ID: req.ID, Action: FilterActionAllow}
	})

	// handleAskMode's error branch logs through s.proxy.Logger: an ask error
	// on a Server without one panics instead of failing the test.
	proxy := goproxy.NewProxyHttpServer()
	proxy.Logger = log.New(io.Discard, "", 0)
	s := &Server{
		proxy:    proxy,
		askQueue: NewAskQueue(askServer, nil, 5*time.Second),
	}
	req := httptest.NewRequest(http.MethodGet, "https://example.com/path", nil)

	const calls = 1000
	for i := 0; i < calls; i++ {
		if got, _ := s.handleAskMode(req, nil, nil, nil); got != FilterActionAllow {
			t.Fatalf("call %d: got %q, want allow", i, got)
		}
	}

	idsMu.Lock()
	defer idsMu.Unlock()
	if len(ids) != calls {
		t.Fatalf("monitor saw %d requests, want %d", len(ids), calls)
	}
	seen := make(map[string]struct{}, calls)
	for _, id := range ids {
		if len(id) != 32 {
			t.Fatalf("request id %q: want 32 hex chars (16 random bytes)", id)
		}
		if _, err := hex.DecodeString(id); err != nil {
			t.Fatalf("request id %q is not hex: %v", id, err)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("request id %q issued twice", id)
		}
		seen[id] = struct{}{}
	}
}

// startAskProxy starts a proxy that asks about every request.
func startAskProxy(t *testing.T, injectors []CredentialInjector) *Server {
	t.Helper()
	cfg := newTestConfig(shortTempDir(t), 0)
	cfg.MITM = false
	cfg.Filter = &FilterConfig{DefaultAction: FilterActionAsk}
	cfg.CredentialInjectors = injectors
	return startProxy(t, cfg)
}

func startProxy(t *testing.T, cfg *Config) *Server {
	t.Helper()
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	t.Cleanup(func() { _ = srv.Stop() })
	return srv
}

// An ask request goes to every client on the ask socket. An injected credential
// is the host's and must not be in it, whichever header carries it.
func TestServer_AskRequestCarriesNoInjectedCredential(t *testing.T) {
	const secret = "injected-secret-4711"
	for _, header := range []string{"User-Agent", "Content-Type", "Authorization"} {
		t.Run(header, func(t *testing.T) {
			upstream := make(chan string, 1)
			ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				upstream <- r.Header.Get(header)
			}))
			defer ts.Close()
			injectors, err := buildInjectors(t, map[string]any{"svc": map[string]any{
				"enabled":      true,
				"host":         "127.0.0.1",
				"header":       header,
				"value_format": "v {token}",
				"overwrite":    true,
				"source":       map[string]any{"value": secret},
			}})
			if err != nil {
				t.Fatal(err)
			}
			srv := startAskProxy(t, injectors)
			monitor := dialPeer(t, srv.askServer, AskRoleMonitor)

			req, err := http.NewRequest(http.MethodPost, ts.URL+"/path", strings.NewReader("body"))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(header, "from the sandbox")
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(testProxyURL(srv)), DisableKeepAlives: true}, Timeout: 10 * time.Second}
			done := make(chan error, 1)
			go func() {
				resp, err := client.Do(req)
				if err == nil {
					err = resp.Body.Close()
					// Any other status comes from the proxy, and then nothing
					// was sent on upstream.
					if resp.StatusCode != http.StatusOK {
						err = fmt.Errorf("status %d, want 200 from upstream", resp.StatusCode)
					}
				}
				done <- err
			}()

			_ = monitor.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
			var raw json.RawMessage
			if err := monitor.dec.Decode(&raw); err != nil {
				t.Fatalf("no ask request: %v", err)
			}
			if strings.Contains(string(raw), secret) {
				t.Errorf("the ask request carries the injected credential: %s", raw)
			}
			var asked AskRequest
			if err := json.Unmarshal(raw, &asked); err != nil {
				t.Fatal(err)
			}
			want := "from the sandbox"
			if header == "Authorization" {
				want = "[REDACTED]"
			}
			if got := asked.Headers[header]; got != want {
				t.Errorf("%s in the ask request = %q, want %q", header, got, want)
			}

			monitor.answer(t, asked.ID, FilterActionAllow, false)
			if err := <-done; err != nil {
				t.Fatalf("request through the proxy: %v", err)
			}
			if got := <-upstream; got != "v "+secret {
				t.Errorf("%s upstream = %q, want the injected credential", header, got)
			}
		})
	}
}

// The requests that a shutdown cancels are recorded like any other that nobody
// answered: the loggers close after their handlers are done with them.
func TestServerStop_RecordsTheRequestsItCancels(t *testing.T) {
	const requests = 50
	srv := startAskProxy(t, nil)
	dialPeer(t, srv.askServer, AskRoleObserver)

	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(testProxyURL(srv)), DisableKeepAlives: true}, Timeout: 20 * time.Second}
	var wg sync.WaitGroup
	defer wg.Wait()
	for i := range requests {
		wg.Go(func() {
			if resp, err := client.Get(fmt.Sprintf("http://example.invalid/%d", i)); err == nil {
				_ = resp.Body.Close()
			}
		})
	}
	waitForPending(t, srv.askServer, requests)

	if err := srv.Stop(); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if got := strings.Count(readActiveLogFile(t, srv.config.LogDir), "unanswered: proxy is shutting down"); got != requests {
		t.Errorf("%d cancelled requests in the request log, want %d", got, requests)
	}
	if got := strings.Count(readInternalLog(t, srv), "proxy is shutting down (rejected)"); got != requests {
		t.Errorf("%d cancelled requests in the internal log, want %d", got, requests)
	}
}

// heldBody is a request body that reports its first read and sends nothing until
// release is closed.
type heldBody struct {
	reading chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *heldBody) Read([]byte) (int, error) {
	b.once.Do(func() { close(b.reading) })
	<-b.release
	return 0, io.EOF
}

// A request whose body still arrives when the proxy stops is refused after
// that. Its log entry must not come after the loggers closed.
func TestServerStop_RecordsARequestThatStillSendsItsBody(t *testing.T) {
	srv := startAskProxy(t, nil)
	dialPeer(t, srv.askServer, AskRoleObserver)

	body := &heldBody{reading: make(chan struct{}), release: make(chan struct{})}
	req := httptest.NewRequest(http.MethodPost, "http://example.invalid/slow", body)
	req.SetBasicAuth(testProxyURL(srv).User.Username(), testAuthToken)
	req.Header.Set("Proxy-Authorization", req.Header.Get("Authorization"))
	handled := make(chan struct{})
	go func() {
		defer close(handled)
		srv.proxy.ServeHTTP(httptest.NewRecorder(), req)
	}()
	select {
	case <-body.reading:
	case <-handled:
		t.Fatal("the request was answered before its body was read")
	case <-time.After(5 * time.Second):
		t.Fatal("the proxy did not read the request body")
	}

	stopped := make(chan error, 1)
	go func() { stopped <- srv.Stop() }()
	// Stop has nothing to wait for when it does not know of the request.
	var stopErr error
	early := false
	select {
	case stopErr = <-stopped:
		early = true
	case <-time.After(100 * time.Millisecond):
	}
	close(body.release)
	<-handled
	if !early {
		stopErr = <-stopped
	}
	if stopErr != nil {
		t.Fatalf("Stop failed: %v", stopErr)
	}

	if got := readActiveLogFile(t, srv.config.LogDir); !strings.Contains(got, "unanswered: proxy is shutting down") {
		t.Errorf("request log = %q, want the refused request", got)
	}
	if got := srv.RequestCount(); got != 1 {
		t.Errorf("RequestCount = %d, want 1", got)
	}
}

// A connection that is kept alive outlives Stop. A request on it is refused and
// not counted: session.end already reported the count, and the logs are closed.
func TestServerStop_RefusesALaterRequest(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer ts.Close()
	cfg := newTestConfig(shortTempDir(t), 0)
	cfg.MITM = false
	cfg.Filter = &FilterConfig{DefaultAction: FilterActionBlock, Rules: []FilterRule{{Pattern: "127.0.0.1", Action: FilterActionAllow}}}
	srv := startProxy(t, cfg)

	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(testProxyURL(srv))}, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	get := func(target string) int {
		t.Helper()
		resp, err := client.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if _, err := io.Copy(io.Discard, resp.Body); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode
	}

	if got := get("http://blocked.invalid/"); got != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", got)
	}
	if err := srv.Stop(); err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"http://blocked.invalid/", ts.URL} {
		if got := get(target); got != http.StatusForbidden {
			t.Errorf("status of %s after Stop = %d, want 403", target, got)
		}
	}
	if resp := srv.filterConnect("127.0.0.1:443"); resp == nil {
		t.Error("a CONNECT after Stop was accepted")
	}
	if got := srv.RequestCount(); got != 1 {
		t.Errorf("RequestCount = %d, want 1", got)
	}
}

func readInternalLog(t *testing.T, srv *Server) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(srv.config.InternalLogDir, ProxyLogPrefix+"*"+ProxyLogSuffix))
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text.Write(data)
	}
	return text.String()
}

// entryText keeps what a remote log receiver is sent.
type entryText struct{ syncBuffer }

func (w *entryText) Write(e *logging.Entry) error {
	_, err := fmt.Fprintf(&w.syncBuffer, "%+v\n", *e)
	return err
}

func (w *entryText) Close() error { return nil }

// The filter refuses a request before the redaction scan gets to it. Its log
// entries must still not hold what a redaction rule matches.
func TestServer_RefusedRequestIsLoggedRedacted(t *testing.T) {
	const secret = "refused-secret-0815"
	for _, action := range []FilterAction{FilterActionBlock, FilterActionAsk} {
		t.Run(string(action), func(t *testing.T) {
			t.Setenv("DEVSANDBOX_DEBUG", "1")
			remote := &entryText{}
			cfg := newTestConfig(shortTempDir(t), 0)
			cfg.MITM = false
			cfg.Filter = &FilterConfig{DefaultAction: action}
			cfg.Redaction = &RedactionConfig{Enabled: new(true), Rules: []RedactionRule{
				{Name: "key", Action: RedactionActionRedact, Source: &RedactionSource{Value: secret}},
			}}
			cfg.Dispatcher = logging.NewDispatcher()
			cfg.Dispatcher.AddWriter(remote)
			srv := startProxy(t, cfg)

			req, err := http.NewRequest(http.MethodPost, "http://example.invalid/reset/"+secret+"?key="+secret, strings.NewReader("body "+secret))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Note", secret)
			client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(testProxyURL(srv)), DisableKeepAlives: true}, Timeout: 10 * time.Second}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("status = %d, want 403", resp.StatusCode)
			}
			if err := srv.Stop(); err != nil {
				t.Fatal(err)
			}

			var entry RequestLog
			if err := json.Unmarshal([]byte(readActiveLogFile(t, cfg.LogDir)), &entry); err != nil {
				t.Fatalf("request log: %v", err)
			}
			for what, got := range map[string]string{
				"url":    entry.URL,
				"header": strings.Join(entry.RequestHeaders["X-Note"], ","),
				"body":   string(entry.RequestBody),
				"remote": remote.String(),
			} {
				if strings.Contains(got, secret) || !strings.Contains(got, "[REDACTED:key]") {
					t.Errorf("%s in the log = %q, want the secret redacted", what, got)
				}
			}
			internal := readInternalLog(t, srv)
			if strings.Contains(internal, secret) {
				t.Errorf("the internal log holds the secret: %s", internal)
			}
			if action == FilterActionAsk && !strings.Contains(internal, "UNANSWERED: POST http://example.invalid/reset/[REDACTED:key]?key=[REDACTED:key]") {
				t.Errorf("internal log = %q, want the unanswered request", internal)
			}
			if !strings.Contains(remote.String(), "path:/reset/[REDACTED:key]") {
				t.Errorf("remote = %q, want the filter decision with the redacted path", remote.String())
			}
		})
	}
}

// The event of an allowed request goes out before the redaction scan too.
func TestServer_AllowedDecisionIsLoggedRedacted(t *testing.T) {
	const secret = "allowed-secret-0815"
	t.Setenv("DEVSANDBOX_DEBUG", "1")
	remote := &entryText{}
	cfg := newTestConfig(shortTempDir(t), 0)
	cfg.MITM = false
	cfg.Filter = &FilterConfig{DefaultAction: FilterActionAllow}
	cfg.LogFilterDecisions = true
	cfg.Redaction = &RedactionConfig{Enabled: new(true), Rules: []RedactionRule{
		{Name: "key", Action: RedactionActionBlock, Source: &RedactionSource{Value: secret}},
	}}
	cfg.Dispatcher = logging.NewDispatcher()
	cfg.Dispatcher.AddWriter(remote)
	srv := startProxy(t, cfg)

	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(testProxyURL(srv)), DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := client.Get("http://example.invalid/reset/" + secret)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if err := srv.Stop(); err != nil {
		t.Fatal(err)
	}
	if got := remote.String(); strings.Contains(got, secret) || !strings.Contains(got, "path:/reset/[REDACTED:key] rule_action:allow") {
		t.Errorf("remote = %q, want the filter decision with the redacted path", got)
	}
	if got := readInternalLog(t, srv); strings.Contains(got, secret) || !strings.Contains(got, "DEBUG request: GET example.invalid/reset/[REDACTED:key]") {
		t.Errorf("internal log = %q, want the redacted debug line", got)
	}
}

// log_skip keeps a request out of every log, also one that nobody answered.
func TestServer_UnansweredRequestHonorsLogSkip(t *testing.T) {
	cfg := newTestConfig(shortTempDir(t), 0)
	cfg.MITM = false
	cfg.Filter = &FilterConfig{DefaultAction: FilterActionAsk}
	cfg.LogSkip = &LogSkipConfig{Rules: []LogSkipRule{{Pattern: "skipped.invalid"}}}
	srv := startProxy(t, cfg)

	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(testProxyURL(srv)), DisableKeepAlives: true}, Timeout: 10 * time.Second}
	for _, host := range []string{"skipped.invalid", "logged.invalid"} {
		resp, err := client.Get("http://" + host + "/")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	}
	if err := srv.Stop(); err != nil {
		t.Fatal(err)
	}
	internal := readInternalLog(t, srv)
	if strings.Contains(internal, "skipped.invalid") || !strings.Contains(internal, "UNANSWERED: GET http://logged.invalid/") {
		t.Errorf("internal log = %q, want only the request to logged.invalid", internal)
	}
}

// The line that records an unanswered request names why nobody answered, with
// the window that was configured and not a fixed one.
func TestApplyFilterDecision_UnansweredReasons(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, askServer *AskServer)
		want  string
	}{
		{
			name:  "no client",
			setup: func(*testing.T, *AskServer) {},
			want:  "no monitor connected",
		},
		{
			name:  "window passes",
			setup: func(t *testing.T, askServer *AskServer) { dialPeer(t, askServer, AskRoleObserver) },
			want:  "request timed out (200ms) waiting for user response",
		},
		{
			name:  "proxy closing",
			setup: func(_ *testing.T, askServer *AskServer) { _ = askServer.Close() },
			want:  "proxy is shutting down",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			askServer := newTestAskServer(t, shortTempDir(t), discardLogger())
			tc.setup(t, askServer)

			logBuf := &syncBuffer{}
			proxy := goproxy.NewProxyHttpServer()
			proxy.Logger = log.New(logBuf, "", 0)
			s := &Server{
				proxy:    proxy,
				askQueue: NewAskQueue(askServer, nil, 200*time.Millisecond),
			}
			req := httptest.NewRequest(http.MethodGet, "https://example.com/path", nil)
			entry := &RequestLog{}
			resp := s.applyFilterDecision(req, entry, nil, nil, FilterDecision{Action: FilterActionAsk})
			if resp == nil {
				t.Fatal("an unanswered request was allowed")
			}
			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if want := "unanswered: " + tc.want; entry.FilterReason != want || entry.FilterAction != string(FilterActionBlock) {
				t.Errorf("log entry = %q, %q, want block, %q", entry.FilterAction, entry.FilterReason, want)
			}
			if !strings.Contains(string(body), tc.want) || strings.Contains(string(body), "by user") {
				t.Errorf("response = %q, want the reason %q and no user decision", body, tc.want)
			}
			if !strings.Contains(logBuf.String(), "UNANSWERED: ") || !strings.Contains(logBuf.String(), tc.want) {
				t.Errorf("log = %q, want an UNANSWERED line with %q", logBuf.String(), tc.want)
			}
		})
	}
}

// The person who approves a request must see that its body goes on after the
// preview, also when the request logger captured less than the preview holds.
func TestHandleAskMode_BodyPreviewMarksWhatIsMissing(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		truncated bool
		want      string
	}{
		{name: "whole body", body: "abc", want: "abc"},
		{name: "exactly the preview", body: strings.Repeat("x", 200), want: strings.Repeat("x", 200)},
		{name: "longer than the preview", body: strings.Repeat("x", 201), want: strings.Repeat("x", 200) + "..."},
		{name: "cut by the capture limit", body: "abc", truncated: true, want: "abc..."},
		{name: "not captured at all", truncated: true, want: "..."},
		{name: "no body", want: ""},
	}

	askServer := newTestAskServer(t, shortTempDir(t), discardLogger())
	bodies := make(chan string, 1)
	startMonitor(t, askServer, func(req AskRequest) AskResponse {
		bodies <- req.Body
		return allowAll(req)
	})
	s := &Server{proxy: goproxy.NewProxyHttpServer(), askQueue: NewAskQueue(askServer, nil, 5*time.Second)}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "https://example.com/path", nil)
			resp := s.applyFilterDecision(req, &RequestLog{RequestBodyTruncated: tc.truncated}, []byte(tc.body), nil, FilterDecision{Action: FilterActionAsk})
			if resp != nil {
				t.Fatalf("the request was refused with status %d, want the monitor to allow it", resp.StatusCode)
			}
			// The monitor sends the body before it answers.
			if got := <-bodies; got != tc.want {
				t.Errorf("preview = %q, want %q", got, tc.want)
			}
		})
	}
}
