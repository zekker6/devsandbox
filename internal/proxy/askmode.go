package proxy

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"devsandbox/internal/fsutil"
	"devsandbox/internal/notice"
	"devsandbox/internal/procstate"
	"devsandbox/internal/socketproxy"
)

// ErrNoMonitor indicates no client is connected to the ask socket.
var ErrNoMonitor = errors.New("no monitor connected")

// ErrTimeout indicates the request timed out waiting for user response.
var ErrTimeout = errors.New("request timed out waiting for user response")

// ErrAskClosed indicates the ask server shut down before the request was
// answered.
var ErrAskClosed = errors.New("ask server closed")

// AskProto is the ask socket protocol every hello names. A peer speaking
// another version is refused rather than guessed at, so bump it when the
// message shapes change.
const AskProto = "devsandbox-ask/2"

// AskRole says which end of the ask socket a process is.
type AskRole string

const (
	AskRoleProxy   AskRole = "proxy"
	AskRoleMonitor AskRole = "monitor"
	// AskRoleObserver is a client that is shown requests and decides nothing.
	AskRoleObserver AskRole = "observer"
)

// AskSession identifies the launch an ask-mode proxy belongs to. Every field
// is set by the host launcher; none comes from a request.
type AskSession struct {
	// ID is "<sandbox directory name>:<pid>", the key a consumer uses.
	ID string `json:"id"`
	// Name is a label, not a key: two launches started together can share it.
	Name    string `json:"name"`
	Project string `json:"project"`
	PID     int    `json:"pid"`
	Pane    string `json:"pane,omitempty"`
}

// AskHello is the first JSON line each end sends on an ask socket connection,
// before any request or response.
//
// A proxy listens on its own per-session socket and never dials. One socket
// per project had two concurrent sessions find each other on it, and one's
// requests were decoded by the other as responses: a matching id resolved a
// pending request nobody had been prompted for. The client names its role
// first, and the proxy answers only a monitor or an observer, so a proxy never
// exchanges a request with another proxy.
type AskHello struct {
	Proto string  `json:"proto"`
	Role  AskRole `json:"role"`
	// Session is set in the proxy's hello only.
	Session *AskSession `json:"session,omitempty"`
}

// askHelloTimeout bounds how long either end waits for the peer's hello. A
// peer that never sends one is refused, not admitted after a grace period.
var askHelloTimeout = 5 * time.Second

// ErrAskHelloTimeout is the handshake failure for a peer that sent nothing
// before the hello deadline.
var ErrAskHelloTimeout = errors.New("no hello from peer")

// readAskHello reads the peer's hello line from br and checks its protocol.
// br must be the reader the connection is read through afterwards: it buffers
// past the hello, and a second reader on conn would lose those bytes.
func readAskHello(conn net.Conn, br *bufio.Reader, timeout time.Duration) (AskHello, error) {
	if err := conn.SetReadDeadline(time.Now().Add(timeout)); err != nil {
		return AskHello{}, fmt.Errorf("set hello deadline: %w", err)
	}
	line, err := br.ReadBytes('\n')
	if clearErr := conn.SetReadDeadline(time.Time{}); err == nil && clearErr != nil {
		return AskHello{}, fmt.Errorf("clear hello deadline: %w", clearErr)
	}
	if err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && netErr.Timeout() {
			return AskHello{}, fmt.Errorf("%w within %s", ErrAskHelloTimeout, timeout)
		}
		return AskHello{}, fmt.Errorf("read hello: %w", err)
	}
	var hello AskHello
	if err := json.Unmarshal(line, &hello); err != nil {
		return AskHello{}, fmt.Errorf("read hello: %w", err)
	}
	if hello.Proto != AskProto {
		return AskHello{}, fmt.Errorf("peer sent no %q hello (got %q)", AskProto, hello.Proto)
	}
	return hello, nil
}

// AskClientHandshake runs the client's side of the hello on a freshly dialed
// connection: it names its role, then requires a proxy's answer and returns
// the session that proxy belongs to.
func AskClientHandshake(conn net.Conn, br *bufio.Reader, role AskRole) (AskSession, error) {
	if err := json.NewEncoder(conn).Encode(AskHello{Proto: AskProto, Role: role}); err != nil {
		return AskSession{}, fmt.Errorf("send hello: %w", err)
	}
	hello, err := readAskHello(conn, br, askHelloTimeout)
	if err != nil {
		return AskSession{}, err
	}
	if hello.Role != AskRoleProxy {
		return AskSession{}, fmt.Errorf("peer is a %q, not a %q", hello.Role, AskRoleProxy)
	}
	if hello.Session == nil {
		return AskSession{}, errors.New("proxy hello names no session")
	}
	return *hello.Session, nil
}

// readAskClientRole reads the hello of an accepted connection and returns the
// role the client took. The proxy reads first and answers only a peer it
// accepts, so a refused peer learns nothing.
func readAskClientRole(conn net.Conn, br *bufio.Reader, timeout time.Duration) (AskRole, error) {
	hello, err := readAskHello(conn, br, timeout)
	if err != nil {
		return "", err
	}
	if hello.Role != AskRoleMonitor && hello.Role != AskRoleObserver {
		return "", fmt.Errorf("peer is a %q, not a %q or an %q", hello.Role, AskRoleMonitor, AskRoleObserver)
	}
	return hello.Role, nil
}

// AskSocketPID reports the devsandbox pid a file in the ask socket directory
// is named after. Only the exact name a session creates, "<pid>.sock",
// answers true.
func AskSocketPID(name string) (int, bool) {
	stem, ok := strings.CutSuffix(name, ".sock")
	if !ok {
		return 0, false
	}
	pid, err := strconv.Atoi(stem)
	if err != nil || pid <= 0 || strconv.Itoa(pid) != stem {
		return 0, false
	}
	return pid, true
}

// lockAskSocketDir makes a sweep of dir and the creation of a socket in it wait
// for each other. The kernel can hand a dead session's pid to a new launch, and
// a sweep that had already probed that pid would unlink the new socket.
func lockAskSocketDir(dir string) (*fsutil.FileLock, error) {
	return fsutil.AcquireFileLock(filepath.Join(dir, ".lock"))
}

// SweepAskSockets removes the session sockets in dir whose pid probe reports
// as dead and returns how many it removed. An uncertain probe keeps the file,
// with no age backstop: the leak is one socket file, and a wrong unlink cuts
// a live session off from its monitor.
func SweepAskSockets(dir string, probe func(int) procstate.State) (int, error) {
	lock, err := lockAskSocketDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("failed to lock ask socket directory: %w", err)
	}
	defer func() { _ = lock.Release() }()

	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, fmt.Errorf("failed to read ask socket directory: %w", err)
	}

	removed := 0
	var errs []error
	for _, entry := range entries {
		pid, ok := AskSocketPID(entry.Name())
		if !ok || probe(pid) != procstate.Dead {
			continue
		}
		err := os.Remove(filepath.Join(dir, entry.Name()))
		switch {
		case err == nil:
			removed++
		case !errors.Is(err, fs.ErrNotExist):
			errs = append(errs, err)
		}
	}
	return removed, errors.Join(errs...)
}

// AskRequest is one request the proxy asks its clients about.
type AskRequest struct {
	ID      string            `json:"id"`
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Host    string            `json:"host"`
	Path    string            `json:"path"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
	// Deadline is when the proxy stops waiting for an answer. Ask sets it.
	Deadline time.Time `json:"deadline"`

	// cacheKey is the decisionCacheKey a remembered answer is stored under. It
	// stays on the proxy side.
	cacheKey string
}

// AskResponse is a monitor's decision on one request.
type AskResponse struct {
	ID       string       `json:"id"`
	Action   FilterAction `json:"action"`
	Remember bool         `json:"remember"`
}

// DecodeAskResponse reads one decision line. The decode is exact like that of
// every other payload a peer supplies: encoding/json alone takes "Action" for
// "action" and the last of two "action" keys, so a line could read differently
// here than to whoever wrote or logged it. It also reads a null as "leave the
// value as it is", so a null remember is refused and not taken as false. A line
// without remember does not remember.
func DecodeAskResponse(line []byte) (AskResponse, error) {
	var wire struct {
		ID       string          `json:"id"`
		Action   FilterAction    `json:"action"`
		Remember json.RawMessage `json:"remember"`
	}
	if err := socketproxy.StrictUnmarshal(line, &wire); err != nil {
		return AskResponse{}, err
	}
	// StrictUnmarshal takes Unicode space after the object, such as a vertical
	// tab, for JSON white space.
	if !json.Valid(line) {
		return AskResponse{}, errors.New("the line is not valid JSON")
	}
	resp := AskResponse{ID: wire.ID, Action: wire.Action}
	if len(wire.Remember) == 0 {
		return resp, nil
	}
	if string(wire.Remember) == "null" {
		return AskResponse{}, errors.New("remember is null, want true or false")
	}
	if err := json.Unmarshal(wire.Remember, &resp.Remember); err != nil {
		return AskResponse{}, fmt.Errorf("remember: %w", err)
	}
	return resp, nil
}

// AskOutcome says how a request ended.
type AskOutcome string

const (
	AskOutcomeAllow     AskOutcome = "allow"
	AskOutcomeBlock     AskOutcome = "block"
	AskOutcomeTimeout   AskOutcome = "timeout"
	AskOutcomeCancelled AskOutcome = "cancelled"
)

// AskResolved tells a client that a request it was sent is no longer pending.
type AskResolved struct {
	ID       string     `json:"id"`
	Outcome  AskOutcome `json:"outcome"`
	Remember bool       `json:"remember"`
	// Self is true only on the connection whose answer decided the request.
	Self bool `json:"self"`
}

const (
	askTypeRequest  = "request"
	askTypeResolved = "resolved"
)

// AskMessage is one message a proxy sends after its hello. Exactly one field
// is set.
type AskMessage struct {
	Request  *AskRequest
	Resolved *AskResolved
}

// ReadAskMessage reads the next message a proxy sent. It puts no cap on the
// line: a request carries a URL of any length, and a long one must not cost
// the client its connection.
func ReadAskMessage(br *bufio.Reader) (AskMessage, error) {
	line, err := br.ReadBytes('\n')
	if err != nil {
		return AskMessage{}, err
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		return AskMessage{}, fmt.Errorf("read message: %w", err)
	}
	switch head.Type {
	case askTypeRequest:
		var req AskRequest
		if err := json.Unmarshal(line, &req); err != nil {
			return AskMessage{}, fmt.Errorf("read request: %w", err)
		}
		return AskMessage{Request: &req}, nil
	case askTypeResolved:
		var resolved AskResolved
		if err := json.Unmarshal(line, &resolved); err != nil {
			return AskMessage{}, fmt.Errorf("read resolution: %w", err)
		}
		return AskMessage{Resolved: &resolved}, nil
	default:
		return AskMessage{}, fmt.Errorf("unknown message type %q", head.Type)
	}
}

// encodeAskLine renders one message as the line a client reads.
func encodeAskLine(msg any) ([]byte, error) {
	line, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	return append(line, '\n'), nil
}

const (
	// askClientLineLimit caps a line a client sends after its hello. A
	// decision is a few dozen bytes.
	askClientLineLimit = 4096

	// askPeerQueueSize bounds the messages waiting for one client, on top of
	// the ones it is sent when it connects. A sandbox opens many connections
	// at a time.
	askPeerQueueSize = 1024
)

// askWriteTimeout bounds one write to a client, and all the writes that are
// left when the server closes.
var askWriteTimeout = 5 * time.Second

// askAcceptRetry is the wait after a failed Accept. An error such as "too many
// open files" stays for a while, and a retry at once is a busy loop.
const askAcceptRetry = time.Second

// askPeer is a connected client: a monitor or an observer. Messages for it
// go through queue to its one writer goroutine, so the server never writes to
// a socket while it holds its lock and the client reads them in order.
type askPeer struct {
	conn  net.Conn
	role  AskRole
	queue chan []byte
	// last holds the messages of Close. The writer reads it once queue is
	// closed.
	last []byte
	// dropped is closed when the server disconnects the client.
	dropped chan struct{}
	// stalled is set when the server does so because queue is full.
	stalled bool
}

// askVerdict is how a pending request ended. err is set unless a monitor
// decided it.
type askVerdict struct {
	outcome  AskOutcome
	remember bool
	err      error
}

// askPending is a request no monitor has answered yet. line is kept to send
// to a client that connects later, cacheKey to remember a decision under.
type askPending struct {
	line     []byte
	cacheKey string
	deadline time.Time
	verdict  chan askVerdict
}

// askLogger is where the ask server reports a peer it refused and a client
// line it refused to act on. It is the method set of goproxy.Logger so the
// proxy's own logger fits.
type askLogger interface {
	Printf(format string, v ...any)
}

// AskServer listens on one session's ask socket and routes approval requests
// to the clients that dial it.
type AskServer struct {
	socketPath string
	session    AskSession
	logger     askLogger

	// Captured at construction so the goroutines below never read the
	// package-level knobs a test may be resetting.
	helloTimeout time.Duration
	writeTimeout time.Duration

	listener net.Listener

	// mu guards peers, pending and closed. Under it the server changes state,
	// queues messages and sets write deadlines only. It never writes to a
	// socket: one client that stopped reading would hold up every request.
	mu      sync.Mutex
	peers   map[*askPeer]struct{}
	pending map[string]*askPending
	closed  bool
	// filterEngine caches the remembered decisions, nil when none is kept.
	filterEngine *FilterEngine

	writers sync.WaitGroup
}

// NewAskServer listens on the ask socket of the launch session describes,
// "<pid>.sock" in the sandbox's ask socket directory. A peer it refuses on the
// socket is reported through logger.
func NewAskServer(sandboxRoot string, session AskSession, logger askLogger) (*AskServer, error) {
	if session.PID <= 0 {
		return nil, fmt.Errorf("ask server needs the pid of its session, got %d", session.PID)
	}

	socketDir := AskSocketDir(sandboxRoot)
	if err := os.MkdirAll(socketDir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create socket directory: %w", err)
	}

	// A leftover socket of another session is one stale file. Failing to
	// remove it must not cost this launch its own socket.
	if _, err := SweepAskSockets(socketDir, procstate.Probe); err != nil {
		notice.Warn("failed to remove stale ask sockets: %v", err)
	}

	lock, err := lockAskSocketDir(socketDir)
	if err != nil {
		return nil, fmt.Errorf("failed to lock socket directory: %w", err)
	}
	defer func() { _ = lock.Release() }()

	// No other live process can own <own pid>.sock, so a file there is left
	// from a killed session whose pid the kernel handed to this launch.
	// Listening over it would fail with "address already in use".
	socketPath := AskSessionSocketPath(sandboxRoot, session.PID)
	if err := os.Remove(socketPath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("failed to remove leftover socket: %w", err)
	}

	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("failed to listen on socket: %w", err)
	}

	server := &AskServer{
		socketPath:   socketPath,
		session:      session,
		logger:       logger,
		helloTimeout: askHelloTimeout,
		writeTimeout: askWriteTimeout,
		listener:     listener,
		peers:        make(map[*askPeer]struct{}),
		pending:      make(map[string]*askPending),
	}

	go server.acceptConnections()

	return server, nil
}

// SocketPath returns the path to the Unix socket.
func (s *AskServer) SocketPath() string {
	return s.socketPath
}

// HasMonitor returns true if at least one monitor is connected. An observer
// is not a monitor: it cannot answer a request.
func (s *AskServer) HasMonitor() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p := range s.peers {
		if p.role == AskRoleMonitor {
			return true
		}
	}
	return false
}

// acceptConnections handles incoming connections from clients.
func (s *AskServer) acceptConnections() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			s.logger.Printf("ask mode: failed to accept a connection on %s: %v", s.socketPath, err)
			time.Sleep(askAcceptRetry)
			continue
		}

		go s.admitClient(conn)
	}
}

// admitClient registers conn once it has identified as a monitor or an
// observer, and sends it the proxy's hello and every request that is pending.
// The hello is the first message in the client's queue, not a write of its
// own: a client that has read it counts as connected, so a request that comes
// right after must find it registered. The client's hello is read off the
// accept loop so a silent peer holds up nobody else. A refused peer
// is told nothing, so the log line is the only record of why a monitor - one
// from an older build, say - never got a request.
func (s *AskServer) admitClient(conn net.Conn) {
	br := bufio.NewReaderSize(conn, askClientLineLimit)
	role, err := readAskClientRole(conn, br, s.helloTimeout)
	if err != nil {
		_ = conn.Close()
		s.logger.Printf("ask mode: refused a connection on %s: %v", s.socketPath, err)
		return
	}
	hello, err := encodeAskLine(AskHello{Proto: AskProto, Role: AskRoleProxy, Session: &s.session})
	if err != nil {
		_ = conn.Close()
		s.logger.Printf("ask mode: failed to encode the hello on %s: %v", s.socketPath, err)
		return
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = conn.Close()
		return
	}
	p := &askPeer{
		conn: conn,
		role: role,
		// Room for the hello and every pending request on top of the usual
		// queue: nothing reads the queue until the writer starts below.
		queue:   make(chan []byte, askPeerQueueSize+len(s.pending)+1),
		dropped: make(chan struct{}),
	}
	s.peers[p] = struct{}{}
	s.writers.Add(1)
	s.enqueueLocked(p, hello)
	// A monitor shows requests in the order it gets them, so the one that
	// expires first goes first.
	entries := slices.SortedFunc(maps.Values(s.pending), func(a, b *askPending) int {
		return a.deadline.Compare(b.deadline)
	})
	for _, entry := range entries {
		s.enqueueLocked(p, entry.line)
	}
	s.mu.Unlock()

	go s.writePeer(p)
	s.readPeer(p, br)
}

// enqueueLocked queues line for p. A client whose queue is full has stopped
// reading and is disconnected: waiting for it would hold the lock. The
// messages of Close have no such limit. No writer can empty a queue while
// Close holds the lock, so a full one says nothing about the client.
func (s *AskServer) enqueueLocked(p *askPeer, line []byte) {
	if s.closed {
		p.last = append(p.last, line...)
		return
	}
	select {
	case p.queue <- line:
	default:
		// The writer logs it: the log can be slow and the lock is held here.
		p.stalled = true
		s.dropLocked(p)
	}
}

// dropLocked disconnects p. It does nothing for a client that is already
// gone, which includes every client once Close has run.
func (s *AskServer) dropLocked(p *askPeer) {
	if _, ok := s.peers[p]; !ok {
		return
	}
	delete(s.peers, p)
	close(p.dropped)
	_ = p.conn.Close()
}

func (s *AskServer) dropPeer(p *askPeer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropLocked(p)
}

// writePeer sends p its queued messages until p is dropped or Close closes
// the queue. On Close it sends what is queued first, so a client that reads
// learns its requests were cancelled.
func (s *AskServer) writePeer(p *askPeer) {
	defer s.writers.Done()
	defer func() {
		_ = p.conn.Close()
		s.mu.Lock()
		stalled := p.stalled
		s.mu.Unlock()
		if stalled {
			s.logger.Printf("ask mode: disconnected a %s that stopped reading", p.role)
		}
	}()
	for {
		select {
		case <-p.dropped:
			return
		case line, ok := <-p.queue:
			if !ok {
				if line = p.last; len(line) == 0 {
					return
				}
			}
			err := s.extendWriteDeadline(p)
			if err == nil {
				_, err = p.conn.Write(line)
			}
			if err != nil {
				if !errors.Is(err, net.ErrClosed) {
					s.logger.Printf("ask mode: disconnected a %s: %v", p.role, err)
				}
				s.dropPeer(p)
				return
			}
			if !ok {
				return
			}
		}
	}
}

// extendWriteDeadline gives p's next write its time. Close sets one deadline
// for all that is left to send, and nothing moves it after that.
func (s *AskServer) extendWriteDeadline(p *askPeer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return p.conn.SetWriteDeadline(time.Now().Add(s.writeTimeout))
}

// readPeer acts on the decision lines p sends until its connection ends.
func (s *AskServer) readPeer(p *askPeer, br *bufio.Reader) {
	defer s.dropPeer(p)
	for {
		line, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			s.logger.Printf("ask mode: disconnected a %s that sent a line over %d bytes", p.role, askClientLineLimit)
			return
		}
		if err != nil {
			return
		}

		resp, err := DecodeAskResponse(line)
		if err != nil {
			s.logger.Printf("ask mode: refused a decision line from a %s: %v", p.role, err)
			continue
		}
		if p.role != AskRoleMonitor {
			s.logger.Printf("ask mode: dropped a decision for request %q sent by an observer", resp.ID)
			continue
		}
		s.decide(p, resp)
	}
}

// decide resolves the request resp names with the decision of monitor p. An
// answer that is handled after the deadline is a timeout, also when the Ask
// that waits for it has not run since.
//
// Only the two decisions are acted on. Treating "anything but block" as allow
// let a mistyped verb, a case variant or a newer monitor's vocabulary approve
// a request nobody approved, and Remember would then have cached that
// non-decision for the rest of the session. The action is normalized here,
// before any client is told, so resolved never names a decision that was not
// applied.
func (s *AskServer) decide(p *askPeer, resp AskResponse) {
	verdict := askVerdict{outcome: AskOutcome(resp.Action), remember: resp.Remember}
	if resp.Action != FilterActionAllow && resp.Action != FilterActionBlock {
		s.logger.Printf("ask mode: monitor answered request %q with unrecognised action %q - blocked", resp.ID, string(resp.Action))
		verdict = askVerdict{outcome: AskOutcomeBlock}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.pending[resp.ID]
	if !ok {
		return
	}
	if !time.Now().Before(entry.deadline) {
		verdict, p = askVerdict{outcome: AskOutcomeTimeout, err: ErrTimeout}, nil
	}
	// Cached here and not by the Ask that waits: two of those run in any
	// order, and the decision made last is the one to remember.
	if verdict.remember && s.filterEngine != nil {
		verdict.remember = s.filterEngine.CacheDecision(entry.cacheKey, FilterAction(verdict.outcome))
	}
	s.resolveLocked(resp.ID, verdict, p)
}

// resolveLocked ends the pending request id, if it still is one: it tells
// every client and hands verdict to the waiting Ask. winner is the client
// whose answer decided it, nil when none did.
func (s *AskServer) resolveLocked(id string, verdict askVerdict, winner *askPeer) {
	entry, ok := s.pending[id]
	if !ok {
		return
	}
	delete(s.pending, id)

	for p := range s.peers {
		line, err := encodeAskLine(struct {
			Type string `json:"type"`
			AskResolved
		}{askTypeResolved, AskResolved{ID: id, Outcome: verdict.outcome, Remember: verdict.remember, Self: p == winner}})
		if err != nil {
			s.logger.Printf("ask mode: failed to encode the resolution of request %q: %v", id, err)
			continue
		}
		s.enqueueLocked(p, line)
	}
	entry.verdict <- verdict
}

// Ask sends req to the connected clients and waits up to timeout for a
// monitor's decision. With no client connected it returns ErrNoMonitor at once;
// with only observers it still waits, and a monitor that connects in that
// time is sent the request. The id of req must be unique among the pending
// requests.
func (s *AskServer) Ask(req *AskRequest, timeout time.Duration) (AskResponse, error) {
	wire := struct {
		Type string `json:"type"`
		AskRequest
	}{askTypeRequest, *req}
	wire.Deadline = time.Now().Add(timeout)
	line, err := encodeAskLine(wire)
	if err != nil {
		return AskResponse{}, fmt.Errorf("encode request: %w", err)
	}
	entry := &askPending{line: line, cacheKey: req.cacheKey, deadline: wire.Deadline, verdict: make(chan askVerdict, 1)}

	// closed is checked under the lock that registers the request, so an Ask
	// that races Close is either cancelled by it or refused here.
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return AskResponse{}, ErrAskClosed
	case len(s.peers) == 0:
		s.mu.Unlock()
		return AskResponse{}, ErrNoMonitor
	}
	s.pending[req.ID] = entry
	for p := range s.peers {
		s.enqueueLocked(p, line)
	}
	s.mu.Unlock()

	timer := time.NewTimer(time.Until(wire.Deadline))
	defer timer.Stop()

	var verdict askVerdict
	select {
	case verdict = <-entry.verdict:
	case <-timer.C:
		s.mu.Lock()
		s.resolveLocked(req.ID, askVerdict{outcome: AskOutcomeTimeout, err: ErrTimeout}, nil)
		s.mu.Unlock()
		// Whoever removed the entry sent its verdict: this call, or an
		// answer or Close that got there first.
		verdict = <-entry.verdict
	}

	if verdict.err != nil {
		return AskResponse{}, verdict.err
	}
	return AskResponse{ID: req.ID, Action: FilterAction(verdict.outcome), Remember: verdict.remember}, nil
}

// Close cancels the pending requests, shuts down the ask server and removes
// its own socket. Each client is sent what is queued for it before its
// connection closes. One write timeout bounds that for all clients and
// messages together, so a client that reads slowly can lose the last ones.
func (s *AskServer) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	for id := range s.pending {
		s.resolveLocked(id, askVerdict{outcome: AskOutcomeCancelled, err: ErrAskClosed}, nil)
	}
	deadline := time.Now().Add(s.writeTimeout)
	for p := range s.peers {
		if err := p.conn.SetWriteDeadline(deadline); err != nil {
			// A connection with no deadline could hold up the wait below.
			_ = p.conn.Close()
		}
		close(p.queue)
	}
	clear(s.peers)
	s.mu.Unlock()

	if s.listener != nil {
		_ = s.listener.Close()
	}
	_ = os.Remove(s.socketPath)
	s.writers.Wait()

	return nil
}

// AskQueue manages pending approval requests for ask mode.
type AskQueue struct {
	server  *AskServer
	timeout time.Duration
}

// NewAskQueue creates a new ask queue. The decisions that a monitor asks to
// remember are cached in engine, if there is one.
func NewAskQueue(server *AskServer, engine *FilterEngine, timeout time.Duration) *AskQueue {
	server.mu.Lock()
	server.filterEngine = engine
	server.mu.Unlock()
	return &AskQueue{server: server, timeout: timeout}
}

// RequestApproval blocks until a monitor approves or denies the request.
// Returns ErrNoMonitor if no client is connected, ErrTimeout if nobody
// answered in time and ErrAskClosed if the proxy shut down first.
func (q *AskQueue) RequestApproval(req *AskRequest) (FilterAction, error) {
	resp, err := q.server.Ask(req, q.timeout)
	if err != nil {
		return FilterActionBlock, err
	}

	return resp.Action, nil
}

// Close cleans up the ask queue.
func (q *AskQueue) Close() error {
	return nil
}
