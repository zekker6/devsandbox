package hcproxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"

	"devsandbox/internal/herdrproxy"
	"devsandbox/internal/socketproxy"
)

// Logger matches socketproxy.Logger and the existing tools.ErrorLogger.
type Logger = socketproxy.Logger

// Proxy is a filtering proxy for the herdr-core socket.
//
// The hc CLI sends one request per connection, but the protocol does not
// require that, so a connection is served as a sequence: each request is
// decided, and an allowed one is exchanged with herdr-core over a connection
// of its own before the next line is read. Nothing the proxy permits makes
// herdr-core send more than one reply.
type Proxy struct {
	upstreamPath string
	filter       *Filter

	server *socketproxy.Server
	logger Logger
}

// New creates a proxy listening at listenPath that forwards approved requests
// to upstreamPath. cfg.Lookup defaults to asking herdr-core at upstreamPath.
func New(upstreamPath, listenPath string, cfg FilterConfig) *Proxy {
	p := &Proxy{upstreamPath: upstreamPath}
	if cfg.Lookup == nil {
		cfg.Lookup = p.lookup
	}
	p.filter = NewFilter(cfg)
	p.server = socketproxy.NewServer(listenPath, 0o600, "hc-proxy", p.handle)
	return p
}

func (p *Proxy) SetLogger(l Logger) {
	p.logger = l
	p.server.SetLogger(l)
}

func (p *Proxy) Start(ctx context.Context) error { return p.server.Start(ctx) }

// Stop shuts the listener down and closes in-flight connections.
func (p *Proxy) Stop() error { return p.server.Stop() }

func (p *Proxy) logErr(format string, args ...any) {
	if p.logger != nil {
		p.logger.LogErrorf("hc-proxy", format, args...)
	}
}

func (p *Proxy) logInf(format string, args ...any) {
	if p.logger != nil {
		p.logger.LogInfof("hc-proxy", format, args...)
	}
}

func (p *Proxy) handle(ctx context.Context, client net.Conn) {
	r := bufio.NewReader(client)
	for {
		line, err := herdrproxy.ReadLine(r)
		if err != nil {
			if !errors.Is(err, io.EOF) && !isClosed(err) {
				p.logErr("read client: %v", err)
			}
			return
		}
		if err := herdrproxy.WriteLine(client, p.serve(ctx, line)); err != nil {
			if !isClosed(err) {
				p.logErr("write client: %v", err)
			}
			return
		}
	}
}

// serve returns the reply line for one request line.
func (p *Proxy) serve(ctx context.Context, line []byte) []byte {
	d := p.filter.Decide(ctx, line)
	if !d.Allow {
		p.logInf("deny method=%s reason=%s", d.Method, d.Reason)
		return denyResponse(d.ID, d.Reason)
	}
	p.logInf("allow method=%s", d.Method)
	reply, err := p.exchange(ctx, d.Forward)
	if err != nil {
		p.logErr("upstream %s: %v", d.Method, err)
		return denyResponse(d.ID, "upstream unreachable")
	}
	return reply
}

// exchange sends one request line to herdr-core and returns its one reply.
func (p *Proxy) exchange(ctx context.Context, line []byte) ([]byte, error) {
	var dialer net.Dialer
	upstream, err := dialer.DialContext(ctx, "unix", p.upstreamPath)
	if err != nil {
		return nil, fmt.Errorf("dial: %w", err)
	}
	defer func() { _ = upstream.Close() }()

	// terminal.wait blocks for as long as the terminal runs, and a blocking
	// read is not interrupted by cancellation alone.
	stop := context.AfterFunc(ctx, func() { _ = upstream.Close() })
	defer stop()

	if err := herdrproxy.WriteLine(upstream, line); err != nil {
		return nil, fmt.Errorf("write: %w", err)
	}
	reply, err := herdrproxy.ReadLine(bufio.NewReader(upstream))
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	return reply, nil
}

// call runs one request of the proxy's own against herdr-core and decodes its
// result into dst.
func (p *Proxy) call(ctx context.Context, method string, params, dst any) error {
	line, err := forward(json.RawMessage("0"), method, params)
	if err != nil {
		return err
	}
	reply, err := p.exchange(ctx, line)
	if err != nil {
		return err
	}
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *errorBody      `json:"error"`
	}
	if err := json.Unmarshal(reply, &envelope); err != nil {
		return fmt.Errorf("parse %s reply: %w", method, err)
	}
	if envelope.Error != nil {
		return fmt.Errorf("%s: %s", method, envelope.Error.Message)
	}
	if err := json.Unmarshal(envelope.Result, dst); err != nil {
		return fmt.Errorf("parse %s result: %w", method, err)
	}
	return nil
}

// lookup is the default FilterConfig.Lookup.
func (p *Proxy) lookup(ctx context.Context, terminal string) (Terminal, error) {
	var t Terminal
	// No caller: the lookup is the proxy's own question, not the sandbox's.
	err := p.call(ctx, methodGet, struct {
		Terminal string `json:"terminal"`
	}{Terminal: terminal}, &t)
	return t, err
}

// isClosed reports whether err is the ordinary "peer went away" condition,
// which is expected during shutdown and not worth logging as an error.
func isClosed(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE)
}
