package logging

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// asyncQueueSize bounds the entries a stalled destination can hold back. Past
// it new entries are dropped and counted rather than blocking the caller.
const asyncQueueSize = 1024

// closeDrainTimeout bounds how long Close waits for queued entries to reach a
// destination, so a dead one cannot hold the process at exit. A variable only
// so tests can shorten it.
var closeDrainTimeout = 5 * time.Second

var (
	errWriterClosed = errors.New("log writer is closed")
	errQueueFull    = errors.New("log writer queue is full")
)

// dropCounter counts entries a writer had to discard and reports them to the
// error log in one line, so a sustained outage costs a line per delivery
// attempt rather than one per dropped entry.
type dropCounter struct{ n atomic.Int64 }

func (c *dropCounter) add(k int) { c.n.Add(int64(k)) }

// report logs and resets the count. ErrorLogger is nil-safe.
func (c *dropCounter) report(el *ErrorLogger, component, reason string) {
	if n := c.n.Swap(0); n > 0 {
		el.LogErrorf(component, "dropped %d log entries: %s", n, reason)
	}
}

// asyncWriter moves a destination's blocking I/O off the caller's goroutine.
//
// Writers are called synchronously from the proxy's response path and from
// notice while it holds its global lock, and log/syslog writes and redials
// under its own mutex with no timeout - so one stalled remote syslog server
// used to hold every proxied request and every notice line in the process.
type asyncWriter struct {
	inner       Writer
	component   string
	errorLogger *ErrorLogger
	queue       chan *Entry
	done        chan struct{}
	dropped     dropCounter

	// mu orders Write's send against Close's close(queue).
	mu     sync.RWMutex
	closed bool
}

func newAsyncWriter(inner Writer, component string, errorLogger *ErrorLogger) *asyncWriter {
	a := &asyncWriter{
		inner:       inner,
		component:   component,
		errorLogger: errorLogger,
		queue:       make(chan *Entry, asyncQueueSize),
		done:        make(chan struct{}),
	}
	go a.run()
	return a
}

func (a *asyncWriter) run() {
	defer close(a.done)
	for e := range a.queue {
		// The inner writer reports its own delivery failures to the error log.
		_ = a.inner.Write(e)
		a.dropped.report(a.errorLogger, a.component, "queue full")
	}
}

// Write queues the entry and returns without waiting for delivery.
func (a *asyncWriter) Write(e *Entry) error {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.closed {
		return errWriterClosed
	}
	select {
	case a.queue <- e:
		return nil
	default:
		a.dropped.add(1)
		return errQueueFull
	}
}

// Close delivers what is queued, waiting at most closeDrainTimeout, then
// closes the destination.
func (a *asyncWriter) Close() error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	close(a.queue)
	a.mu.Unlock()

	select {
	case <-a.done:
	case <-time.After(closeDrainTimeout):
		// inner.Close would wait on the same stalled write, so the destination
		// is abandoned rather than closed.
		a.dropped.add(len(a.queue))
		a.dropped.report(a.errorLogger, a.component, "destination did not accept them before shutdown")
		return fmt.Errorf("%s: gave up delivering queued log entries after %s", a.component, closeDrainTimeout)
	}
	a.dropped.report(a.errorLogger, a.component, "queue full")
	return a.inner.Close()
}
