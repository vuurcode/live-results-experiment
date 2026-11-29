// Package forwarder reads a live timing stream and passes every message on to the web server, in order.
//
// Connecting checks the web server and the API key first and then connects to the source, so that nothing is read that
// cannot be sent. Disconnecting goes the other way around: the source is closed first, then what is still waiting is sent,
// and last the web server is told that the marathon ended.
//
// The source sends its current state to a client that connects. The forwarder uses that to bring the web server up to date: it
// reconnects to the source after the web server restarted, and after more messages were waiting than it keeps.
//
// What waits is kept in memory only: the record of the race is that of the timing software.
package forwarder

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/vuurcode/live-results-experiment/marathon-live-results-forwarder/internal/settings"
)

// The phases of the forwarder.
const (
	Disconnected  = "disconnected"
	Connecting    = "connecting"
	Connected     = "connected"
	Disconnecting = "disconnecting"
)

// The states of the two links.
const (
	LinkOff      = "off"
	LinkUp       = "connected"
	LinkRetrying = "retrying"
)

// Status is what the user is shown.
type Status struct {
	Phase            string     `json:"phase"`
	Source           string     `json:"source"`
	Server           string     `json:"server"`
	MessagesReceived int64      `json:"messagesReceived"`
	BytesReceived    int64      `json:"bytesReceived"`
	MessagesSent     int64      `json:"messagesSent"`
	BytesSent        int64      `json:"bytesSent"`
	Waiting          int        `json:"waiting"`
	MessagesLost     int64      `json:"messagesLost"` // given up on: they never reach the web server
	LastSent         *time.Time `json:"lastSent"`
	CompetitionID    string     `json:"competitionId"`
	Error            string     `json:"error"` // the latest problem; empty while all is well
}

// Timing is how long the forwarder waits; the zero value of a field means its default.
type Timing struct {
	Retry     time.Duration // before connecting to the source again
	Heartbeat time.Duration // the longest silence towards the web server while the source is connected
	Backoff   time.Duration // before sending again after a failure, doubling up to 15 times as long
	Gather    time.Duration // how long messages are collected into one request
	Flush     time.Duration // how long disconnecting tries to send what is waiting
}

func (t *Timing) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&t.Retry, 5*time.Second)
	set(&t.Heartbeat, 5*time.Second)
	set(&t.Backoff, time.Second)
	set(&t.Gather, 100*time.Millisecond)
	set(&t.Flush, 5*time.Second)
}

const (
	defaultMaxWaiting = 100_000
	maxBatch          = 500       // messages
	maxBatchBytes     = 256 << 10 // of messages
	dialTimeout       = 5 * time.Second
)

type queued struct{ session, message string }

// Forwarder passes one timing stream on at a time.
type Forwarder struct {
	timing     Timing
	log        *slog.Logger // never given the text of a message
	maxWaiting int

	mu      sync.Mutex
	status  Status
	current *connection
	logged  string // the problem that was logged last
}

// connection is one run from connect to disconnect.
type connection struct {
	client   *client
	address  string
	instance string

	cancel     context.CancelFunc // of connecting and reading the source
	stopSender context.CancelFunc // gives up sending
	ctx, send  context.Context
	finish     chan struct{} // closed when the source is closed: send what is waiting, then end
	wake       chan struct{}
	readDone   chan struct{}
	done       chan struct{} // closed when the connection is over

	// guarded by Forwarder.mu
	conn     net.Conn
	session  string
	queue    []queued
	drops    int // how often the queue was thrown away
	server   string
	resync   bool // the source is being closed to get its current state again
	stopping bool
}

// New returns a forwarder that is disconnected. A nil log logs nothing.
func New(timing Timing, log *slog.Logger) *Forwarder {
	timing.defaults()
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Forwarder{
		timing: timing, log: log, maxWaiting: defaultMaxWaiting,
		status: Status{Phase: Disconnected, Source: LinkOff, Server: LinkOff},
	}
}

// Status is the current state and the counts since the latest connect.
func (f *Forwarder) Status() Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.status
	if f.current != nil {
		s.Waiting = len(f.current.queue)
	}
	return s
}

// problemLocked shows a problem and logs it, once for as long as it stays the same.
func (f *Forwarder) problemLocked(problem string) {
	f.status.Error = problem
	if problem != "" && problem != f.logged {
		f.log.Warn(problem)
		f.logged = problem
	}
}

func (f *Forwarder) workingLocked() {
	f.status.Error = ""
	if f.logged != "" {
		f.log.Info("Working again")
		f.logged = ""
	}
}

// ErrBusy means that the forwarder is not disconnected.
var ErrBusy = errors.New("already connected or busy")

// Connect checks the web server and the API key, connects to the source and starts forwarding. s must be valid, with the
// base URL of the server. When it fails, the forwarder stays disconnected.
func (f *Forwarder) Connect(s settings.Settings) error {
	f.mu.Lock()
	if f.current != nil {
		f.mu.Unlock()
		return ErrBusy
	}
	c := &connection{
		client: newClient(s.Server, s.APIKey), address: net.JoinHostPort(s.SourceHost, strconv.Itoa(s.SourcePort)), instance: s.Instance,
		finish: make(chan struct{}), wake: make(chan struct{}, 1), readDone: make(chan struct{}), done: make(chan struct{}),
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.send, c.stopSender = context.WithCancel(context.Background())
	f.current = c
	f.status = Status{Phase: Connecting, Source: LinkOff, Server: LinkOff}
	f.logged = ""
	f.log.Info("Connecting", "source", c.address, "server", s.Server)
	f.mu.Unlock()

	r, err := c.client.check(c.ctx)
	var conn net.Conn
	if err == nil {
		f.set(func(s *Status) { s.Server = LinkUp })
		if conn, err = dial(c.ctx, c.address); err != nil {
			err = fmt.Errorf("cannot connect to the source: %w", err)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil && c.stopping {
		_ = conn.Close()
		err = context.Canceled
	}
	if err != nil {
		if c.stopping {
			err = errors.New("connecting was cancelled")
		}
		f.endLocked(c, err.Error())
		return err
	}
	c.server = r.Server
	c.conn, c.session = conn, settings.Random()
	f.status.Phase, f.status.Source = Connected, LinkUp
	f.log.Info("Connected")
	go f.read(c, conn)
	go f.forward(c)
	return nil
}

// Disconnect closes the connection to the source, sends what is waiting, tells the web server that the marathon ended and
// returns when that is done. While connecting it cancels that.
func (f *Forwarder) Disconnect() {
	f.mu.Lock()
	c := f.current
	if c == nil {
		f.mu.Unlock()
		return
	}
	if c.stopping {
		f.mu.Unlock()
		<-c.done
		return
	}
	c.stopping = true
	connecting := f.status.Phase == Connecting
	f.status.Phase = Disconnecting
	conn := c.conn
	c.cancel()
	f.mu.Unlock()

	if connecting {
		<-c.done
		return
	}
	if conn != nil {
		_ = conn.Close()
	}
	<-c.readDone
	f.set(func(s *Status) { s.Source = LinkOff })
	close(c.finish)
	select {
	case <-c.done:
	case <-time.After(f.timing.Flush):
		c.stopSender()
		<-c.done
	}
}

func (f *Forwarder) set(change func(*Status)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.status)
}

// endLocked makes the forwarder disconnected; c is over.
func (f *Forwarder) endLocked(c *connection, problem string) {
	if f.current != c {
		return
	}
	c.cancel()
	c.stopSender()
	f.current = nil
	f.status.MessagesLost += int64(len(c.queue))
	f.status.Phase, f.status.Source, f.status.Server, f.status.Waiting = Disconnected, LinkOff, LinkOff, 0
	f.problemLocked(problem)
	f.log.Info("Disconnected", "received", f.status.MessagesReceived, "sent", f.status.MessagesSent, "lost", f.status.MessagesLost)
	close(c.done)
}

func dial(ctx context.Context, address string) (net.Conn, error) {
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(ctx, "tcp", address)
}

// read queues the messages of the source, connecting again whenever the connection is lost.
func (f *Forwarder) read(c *connection, conn net.Conn) {
	defer close(c.readDone)
	for {
		r := newReader(conn, func(n int) { f.set(func(s *Status) { s.BytesReceived += int64(n) }) }, f.tooLong)
		var err error
		for {
			var msg string
			if msg, err = r.next(); err != nil {
				break
			}
			f.enqueue(c, strip(msg))
		}
		_ = conn.Close()
		if c.ctx.Err() != nil {
			return
		}

		f.mu.Lock()
		resync := c.resync
		c.resync, c.conn = false, nil
		f.status.Source = LinkRetrying
		if !resync {
			f.problemLocked("the connection to the source was lost: " + err.Error())
		}
		f.mu.Unlock()

		wait := f.timing.Retry
		if resync {
			wait = f.timing.Gather
		}
		for {
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(wait):
			}
			if conn, err = dial(c.ctx, c.address); err == nil {
				break
			}
			f.mu.Lock()
			f.problemLocked("cannot connect to the source: " + err.Error())
			f.mu.Unlock()
			wait = f.timing.Retry
		}
		f.mu.Lock()
		if c.stopping {
			f.mu.Unlock()
			_ = conn.Close()
			return
		}
		c.conn, c.session = conn, settings.Random()
		f.status.Source = LinkUp
		f.workingLocked()
		f.log.Info("Connected to the source again")
		f.mu.Unlock()
	}
}

func (f *Forwarder) enqueue(c *connection, msg string) {
	f.mu.Lock()
	f.status.MessagesReceived++
	if n := len(c.queue); n >= f.maxWaiting {
		f.status.MessagesLost += int64(n) + 1
		c.queue = nil
		c.drops++
		f.log.Warn("Waiting messages are given up", "reason", "too many", "count", n+1)
		f.problemLocked("too many messages were waiting; getting the current state again")
		f.resyncLocked(c)
	} else {
		c.queue = append(c.queue, queued{c.session, msg})
	}
	f.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// tooLong counts a message of the source that is left out for its length.
func (f *Forwarder) tooLong() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status.MessagesLost++
	f.log.Warn("A message of the source is left out", "reason", "too long")
}

// resyncLocked closes the connection to the source, so that it is made again and the current state is sent.
func (f *Forwarder) resyncLocked(c *connection) {
	if c.conn != nil && !c.resync && !c.stopping {
		c.resync = true
		_ = c.conn.Close()
	}
}

// next takes the messages of the next batch, which stay in the queue until they are sent.
func (f *Forwarder) next(c *connection) (b batch, drops int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b = batch{Sender: c.instance, Session: c.session}
	size := 0
	for _, q := range c.queue {
		if len(b.Messages) == 0 {
			b.Session = q.session
		}
		if q.session != b.Session || len(b.Messages) >= maxBatch || len(b.Messages) > 0 && size+len(q.message) > maxBatchBytes {
			break
		}
		size += len(q.message)
		b.Messages = append(b.Messages, q.message)
	}
	return b, c.drops
}

// forward sends the queue to the web server, one batch at a time, and a sign of life while there is nothing to send.
func (f *Forwarder) forward(c *connection) {
	heartbeat := time.NewTimer(0) // at once, so that the server knows of the marathon
	defer heartbeat.Stop()
	backoff, due, finishing := f.timing.Backoff, false, false
	for {
		b, drops := f.next(c)
		if len(b.Messages) == 0 {
			if finishing {
				f.end(c, b)
				return
			}
			if !due {
				select {
				case <-c.wake:
					pause(c.send, f.timing.Gather)
				case <-heartbeat.C:
					due = f.Status().Source == LinkUp // a marathon without its source is not live
					if !due {
						heartbeat.Reset(f.timing.Heartbeat)
					}
				case <-c.finish:
					finishing = true
				case <-c.send.Done():
					f.stop(c, "")
					return
				}
				continue
			}
		}
		r, sent, err := c.client.send(c.send, b)
		switch {
		case c.send.Err() != nil:
			f.stop(c, "not everything could be sent before disconnecting")
			return
		case errors.Is(err, errKey):
			f.abort(c, err.Error())
			return
		case err != nil && !errors.Is(err, errBatch):
			f.mu.Lock()
			f.status.Server = LinkRetrying
			f.problemLocked(err.Error())
			f.mu.Unlock()
			select {
			case <-time.After(backoff):
			case <-c.finish:
				finishing = true
				pause(c.send, f.timing.Backoff)
			case <-c.send.Done():
			}
			backoff = min(backoff*2, 15*f.timing.Backoff)
			continue
		}
		backoff, due = f.timing.Backoff, false
		heartbeat.Reset(f.timing.Heartbeat)
		f.sent(c, b, drops, r, sent, err)
		select {
		case <-c.finish:
			finishing = true
		default:
		}
	}
}

// sent takes a batch off the queue: it was received, or the server will never take it (refused).
func (f *Forwarder) sent(c *connection, b batch, drops int, r reply, size int, refused error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if drops == c.drops {
		c.queue = c.queue[len(b.Messages):]
		if refused != nil {
			f.status.MessagesLost += int64(len(b.Messages))
		}
	} else if refused == nil { // the queue holds newer messages only; these were counted as lost, and arrived
		f.status.MessagesLost -= int64(len(b.Messages))
	}
	if refused != nil {
		f.log.Warn("The web server refused messages", "count", len(b.Messages))
		f.problemLocked(refused.Error())
		return
	}
	now := time.Now()
	if f.status.Server != LinkUp || f.status.Source == LinkUp {
		f.workingLocked()
	}
	f.status.Server, f.status.LastSent, f.status.CompetitionID = LinkUp, &now, r.CompetitionID
	f.status.MessagesSent += int64(len(b.Messages))
	f.status.BytesSent += int64(size)
	if r.Server != c.server {
		c.server = r.Server
		f.log.Info("The web server restarted; getting the current state again")
		f.resyncLocked(c) // the server restarted and lost what it knew
	}
}

// end tells the web server that the marathon is over and ends the connection. It tries again until disconnecting gives up.
func (f *Forwarder) end(c *connection, b batch) {
	b.End = true
	for {
		_, size, err := c.client.send(c.send, b)
		if err == nil {
			f.set(func(s *Status) { s.BytesSent += int64(size) })
			f.stop(c, "")
			return
		}
		if !errors.Is(err, errKey) && !errors.Is(err, errBatch) {
			pause(c.send, f.timing.Backoff)
			if c.send.Err() == nil {
				continue
			}
		}
		f.stop(c, "the web server could not be told that the marathon ended: "+err.Error())
		return
	}
}

func (f *Forwarder) stop(c *connection, problem string) {
	<-c.readDone
	f.mu.Lock()
	defer f.mu.Unlock()
	f.endLocked(c, problem)
}

// abort disconnects after a problem that trying again does not solve.
func (f *Forwarder) abort(c *connection, problem string) {
	f.mu.Lock()
	c.stopping = true
	conn := c.conn
	c.cancel()
	f.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	f.stop(c, problem)
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}
