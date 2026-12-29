package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"

	"devsandbox/internal/proxy"
	"devsandbox/internal/sandbox"
)

const (
	// askScanInterval is how often the monitor looks for the sockets of
	// sessions that started after it.
	askScanInterval = time.Second

	// askDialTimeout bounds one dial of an ask socket.
	askDialTimeout = 2 * time.Second

	// askDecisionTimeout bounds the write of one decision to a session.
	askDecisionTimeout = 2 * time.Second
)

// errAskUnknownRequest is returned for a decision on a request no connected
// session has open.
var errAskUnknownRequest = errors.New("no open request with this id")

type askEventKind int

const (
	// askEventSession reports a session that connected or disconnected.
	askEventSession askEventKind = iota
	askEventRequest
	askEventResolved
	askEventError
)

// askEvent is one thing the manager saw. Session is the zero value on an
// error that belongs to no session.
type askEvent struct {
	Kind      askEventKind
	Session   proxy.AskSession
	Connected bool
	Request   *proxy.AskRequest
	Resolved  *proxy.AskResolved
	// Lost is set on a resolution that the proxy did not send: the connection
	// ended first, so how the request ended is not known.
	Lost    bool
	Message string
}

// askConn is the connection to one session's proxy.
type askConn struct {
	conn    net.Conn
	session proxy.AskSession
}

// askSocketState is what the manager remembers about one socket file between
// scans.
type askSocketState struct {
	// file identifies the file, nil when it could not be read. A new session
	// can get the pid of a killed one and replace the socket between two scans.
	file os.FileInfo
	// active is set while a connection to the socket is served.
	active bool
	// silent is set once a hello timeout was reported.
	silent bool
	// undialed is set once a failed dial was reported.
	undialed bool
	// failures counts the failed hellos of a peer that did answer or hang up.
	failures int
}

// askMaxHelloFailures is how many failed hellos in a row make a socket one
// that is not dialed again. A proxy that shuts down as it is dialed fails one
// hello and is gone at the next scan. A peer that fails two refuses this
// monitor or is not a proxy, and dialing it every second would fill its log.
const askMaxHelloFailures = 2

// askManager finds the ask sockets of running sessions, dials them and merges
// what their proxies send into one event stream. It never unlinks a socket:
// every one belongs to the process that listens on it.
type askManager struct {
	// roots returns the sandbox roots to scan. It is called on every scan, so
	// a sandbox created later is found.
	roots func() ([]string, error)
	// socketPath, when set, is the one socket to serve in place of a scan.
	socketPath string
	role       proxy.AskRole
	interval   time.Duration

	// events has no buffer, and a consumer that stops reading stops the
	// manager reading its sockets. The proxy then disconnects it like any
	// client that stalls, so requests do not wait for somebody who is not
	// there and nothing the sandbox sends piles up in this process.
	events chan askEvent

	// mu is never held while an event is sent: Decide has to work while the
	// consumer is busy.
	mu      sync.Mutex
	sockets map[string]*askSocketState
	// reported holds what else was reported once: a live legacy socket, one
	// that cannot be dialed, a directory that cannot be read.
	reported map[string]bool
	// owners maps an open request to the session that sent it.
	owners map[string]*askConn

	conns sync.WaitGroup
}

// newAskManager returns a manager that serves every session of the sandboxes
// roots returns, and scans for new ones each interval.
func newAskManager(roots func() ([]string, error), role proxy.AskRole, interval time.Duration) *askManager {
	return &askManager{
		roots:    roots,
		role:     role,
		interval: interval,
		events:   make(chan askEvent),
		sockets:  make(map[string]*askSocketState),
		reported: make(map[string]bool),
		owners:   make(map[string]*askConn),
	}
}

// newAskSocketManager returns a manager that serves the one session that
// listens on socketPath and ends when that session disconnects.
func newAskSocketManager(socketPath string, role proxy.AskRole) *askManager {
	m := newAskManager(nil, role, 0)
	m.socketPath = socketPath
	return m
}

// fixedAskRoots is the source for one known sandbox.
func fixedAskRoots(sandboxRoot string) func() ([]string, error) {
	return func() ([]string, error) { return []string{sandboxRoot}, nil }
}

// allAskRoots is the source for every sandbox under base.
func allAskRoots(base string) func() ([]string, error) {
	return func() ([]string, error) {
		sandboxes, err := sandbox.ListSandboxes(base)
		if err != nil {
			return nil, err
		}
		roots := make([]string, 0, len(sandboxes))
		for _, s := range sandboxes {
			roots = append(roots, s.SandboxRoot)
		}
		return roots, nil
	}
}

// Events returns the event stream. It is closed when Run has ended. The
// consumer must read it until then or cancel Run's context.
func (m *askManager) Events() <-chan askEvent { return m.events }

// Run serves sessions until ctx is cancelled or, for a manager of one socket,
// until that session disconnects.
func (m *askManager) Run(ctx context.Context) error {
	defer close(m.events)
	err := m.serve(ctx)
	m.conns.Wait()
	if ctx.Err() != nil {
		// A dial or a hello that the shutdown cut short is not a failure.
		return nil
	}
	return err
}

func (m *askManager) serve(ctx context.Context) error {
	if m.socketPath != "" {
		conn, err := net.DialTimeout("unix", m.socketPath, askDialTimeout)
		if err != nil {
			return fmt.Errorf("failed to connect to ask server at %s: %w\nMake sure the sandbox is running with --filter-default=ask", m.socketPath, err)
		}
		if err := m.serveConn(ctx, conn); err != nil {
			return fmt.Errorf("ask socket %s: %w", m.socketPath, err)
		}
		return nil
	}

	// With no roots at the start there is nothing to serve. Later, the
	// connected sessions are still served and the next scan tries again.
	if err := m.scan(ctx); err != nil {
		return err
	}
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	failed := false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		err := m.scan(ctx)
		if err != nil && !failed {
			m.emit(ctx, askEvent{Kind: askEventError, Message: fmt.Sprintf("Failed to look for new sessions, trying again: %v", err)})
		}
		failed = err != nil
	}
}

// emit hands ev to the consumer and waits until it is taken.
func (m *askManager) emit(ctx context.Context, ev askEvent) {
	select {
	case m.events <- ev:
	case <-ctx.Done():
	}
}

// reportOnce emits an error event for key unless one was emitted before.
func (m *askManager) reportOnce(ctx context.Context, key, message string) {
	m.mu.Lock()
	seen := m.reported[key]
	m.reported[key] = true
	m.mu.Unlock()
	if !seen {
		m.emit(ctx, askEvent{Kind: askEventError, Message: message})
	}
}

func (m *askManager) wasReported(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reported[key]
}

// scan dials the session sockets that have no connection yet.
func (m *askManager) scan(ctx context.Context) error {
	roots, err := m.roots()
	if err != nil {
		return err
	}
	present := make(map[string]bool)
	unread := make(map[string]bool)
	for _, root := range roots {
		dir := proxy.AskSocketDir(root)
		// A missing directory has no sockets: no session of this sandbox has
		// used ask mode yet.
		entries, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			// One unreadable directory must not end the service of the
			// other sandboxes.
			m.reportOnce(ctx, dir, fmt.Sprintf("Failed to read ask socket directory: %v", err))
			unread[dir] = true
			continue
		}
		m.checkLegacySocket(ctx, proxy.LegacyAskSocketPath(root))
		for _, entry := range entries {
			if _, ok := proxy.AskSocketPID(entry.Name()); ok {
				path := filepath.Join(dir, entry.Name())
				present[path] = true
				m.dial(ctx, path)
			}
		}
	}
	m.forgetRemovedSockets(present, unread)
	return nil
}

// forgetRemovedSockets drops the state of the sockets that a scan did not find,
// also when their whole sandbox is gone. A later session can get the same pid,
// and with it the same path. Nothing is known about a directory in unread.
func (m *askManager) forgetRemovedSockets(present, unread map[string]bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for path, state := range m.sockets {
		if !present[path] && !unread[filepath.Dir(path)] && !state.active {
			delete(m.sockets, path)
		}
	}
}

// sameSocketFile reports whether a and b are one file. A file system can give
// the inode number of a removed file to the next one, so the time counts too.
func sameSocketFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.ModTime().Equal(b.ModTime())
}

// isDeadAskSocket reports whether a dial failed because nothing listens. The
// file is left from a killed session, and the next launch of the sandbox
// removes it.
func isDeadAskSocket(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, fs.ErrNotExist)
}

// dial connects to one session socket and serves it on its own goroutine, so
// one session does not hold up the hello of the next.
func (m *askManager) dial(ctx context.Context, socketPath string) {
	// A file that cannot be read cannot be dialed either, which is reported.
	file, _ := os.Lstat(socketPath)

	m.mu.Lock()
	state := m.sockets[socketPath]
	if state == nil || !state.active && !sameSocketFile(state.file, file) {
		state = &askSocketState{file: file}
		m.sockets[socketPath] = state
	}
	skip := state.active || state.failures >= askMaxHelloFailures
	m.mu.Unlock()
	if skip {
		return
	}

	conn, err := net.DialTimeout("unix", socketPath, askDialTimeout)
	if isDeadAskSocket(err) {
		return
	}
	if err != nil {
		m.mu.Lock()
		reported := state.undialed
		state.undialed = true
		m.mu.Unlock()
		if !reported {
			m.emit(ctx, askEvent{Kind: askEventError, Message: fmt.Sprintf("Failed to connect to the session on %s, trying again: %v", socketPath, err)})
		}
		return
	}

	m.mu.Lock()
	state.active = true
	state.undialed = false
	m.mu.Unlock()

	m.conns.Add(1)
	go func() {
		defer m.conns.Done()
		err := m.serveConn(ctx, conn)
		if message := m.endConn(socketPath, state, err); message != "" && ctx.Err() == nil {
			m.emit(ctx, askEvent{Kind: askEventError, Message: message})
		}
	}()
}

// endConn records how a connection to socketPath ended, with the hello error
// if its peer never became a session, and returns the error to report, if any.
func (m *askManager) endConn(socketPath string, state *askSocketState, helloErr error) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	state.active = false
	switch {
	case helloErr == nil:
		delete(m.sockets, socketPath)
	case errors.Is(helloErr, proxy.ErrAskHelloTimeout):
		// A stopped or overloaded session can recover, so it is dialed again.
		state.failures = 0
		if !state.silent {
			state.silent = true
			return fmt.Sprintf("The session on %s does not answer, trying again: %v", socketPath, helloErr)
		}
	default:
		state.failures++
		if state.failures == askMaxHelloFailures {
			return fmt.Sprintf("Refused a connection to %s: %v", socketPath, helloErr)
		}
	}
	return ""
}

// checkLegacySocket reports a live ask.sock once. Nothing in this build
// listens there, so whatever answers is a session or a monitor of an older
// build that this build cannot serve. A failed dial is reported once and tried
// again.
func (m *askManager) checkLegacySocket(ctx context.Context, legacyPath string) {
	if m.wasReported(legacyPath) {
		return
	}
	// Not left to the dial: a path that is too long for a socket fails it with
	// EINVAL, also when there is no file.
	if _, err := os.Lstat(legacyPath); errors.Is(err, fs.ErrNotExist) {
		return
	}
	conn, err := net.DialTimeout("unix", legacyPath, askDialTimeout)
	if isDeadAskSocket(err) {
		return
	}
	if err != nil {
		m.reportOnce(ctx, "dial "+legacyPath, fmt.Sprintf("Failed to connect to a session or monitor of an older devsandbox build on %s, trying again: %v", legacyPath, err))
		return
	}
	_ = conn.Close()
	m.reportOnce(ctx, legacyPath, fmt.Sprintf("A session or monitor of an older devsandbox build listens on %s. This monitor cannot serve it: restart it with this build.", legacyPath))
}

// serveConn handles one dialed connection until it ends. Whoever answered has
// to prove it is a proxy before any of its messages becomes an event. The
// handshake error of a refused peer is returned.
func (m *askManager) serveConn(ctx context.Context, conn net.Conn) error {
	// Close the connection on shutdown so a blocked read unblocks.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer func() { _ = conn.Close() }()

	br := bufio.NewReader(conn)
	session, err := proxy.AskClientHandshake(conn, br, m.role)
	if err != nil {
		return fmt.Errorf("no hello from a devsandbox proxy of this version: %w", err)
	}
	c := &askConn{conn: conn, session: session}
	m.emit(ctx, askEvent{Kind: askEventSession, Session: session, Connected: true})

	// owners changes before the event is sent, so a consumer can act on a
	// request it was just given and not on one it was told has ended.
	for {
		msg, err := proxy.ReadAskMessage(br)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, io.EOF) {
				m.emit(ctx, askEvent{Kind: askEventError, Session: session, Message: fmt.Sprintf("Connection error: %v", err)})
			}
			break
		}

		switch {
		case msg.Request != nil:
			m.mu.Lock()
			m.owners[msg.Request.ID] = c
			m.mu.Unlock()
			m.emit(ctx, askEvent{Kind: askEventRequest, Session: session, Request: msg.Request})
		case msg.Resolved != nil:
			m.mu.Lock()
			if m.owners[msg.Resolved.ID] == c {
				delete(m.owners, msg.Resolved.ID)
			}
			m.mu.Unlock()
			m.emit(ctx, askEvent{Kind: askEventResolved, Session: session, Resolved: msg.Resolved})
		}
	}

	// A killed proxy sends nothing for the requests it had open, and a
	// consumer that waits for their end would wait forever.
	m.mu.Lock()
	var ids []string
	for id, owner := range m.owners {
		if owner == c {
			ids = append(ids, id)
			delete(m.owners, id)
		}
	}
	m.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		m.emit(ctx, askEvent{
			Kind:     askEventResolved,
			Session:  session,
			Resolved: &proxy.AskResolved{ID: id, Outcome: proxy.AskOutcomeCancelled},
			Lost:     true,
		})
	}
	m.emit(ctx, askEvent{Kind: askEventSession, Session: session})
	return nil
}

// Decide sends a decision to the session that has request id open.
func (m *askManager) Decide(id string, action proxy.FilterAction, remember bool) error {
	m.mu.Lock()
	c := m.owners[id]
	m.mu.Unlock()
	if c == nil {
		return fmt.Errorf("%w: %q", errAskUnknownRequest, id)
	}

	line, err := json.Marshal(proxy.AskResponse{ID: id, Action: action, Remember: remember})
	if err != nil {
		return fmt.Errorf("failed to encode the decision: %w", err)
	}

	if err := c.conn.SetWriteDeadline(time.Now().Add(askDecisionTimeout)); err != nil {
		return fmt.Errorf("failed to send the decision: %w", err)
	}
	if _, err := c.conn.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("failed to send the decision: %w", err)
	}
	return nil
}
