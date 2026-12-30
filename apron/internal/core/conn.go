package core

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// Writer is the side of a transport (§1) a Conn writes to.
type Writer interface {
	// Write sends one frame to the client.
	Write(ctx context.Context, frame []byte) error
	// Ping checks that the client is still there; a transport that cannot
	// tell returns nil.
	Ping(ctx context.Context) error
	// Close ends the transport at once.
	Close() error
}

// StatusCloser is a transport that can close with a status code and a
// reason, as a WebSocket's close frame carries them (SendLastClosing).
type StatusCloser interface {
	CloseStatus(code int, reason string) error
}

// Fence holds a connection's writer until Done is closed. If Err is then
// not nil, the frames queued after the fence are never written: the
// connection writes Options.FenceFailed instead, and closes.
type Fence interface {
	Done() <-chan struct{}
	Err() error
}

// Options configure a Conn.
type Options struct {
	// Queue bounds the batches waiting to be written; a client that lets
	// more pile up is too slow to keep up, and is disconnected. Serve's
	// worker takes no more of a connection's frames while half of them
	// wait, so that a client's own requests pace it rather than overflow
	// its queue (Serve).
	Queue int
	// WriteTimeout bounds writing one frame.
	WriteTimeout time.Duration
	// PingInterval and PingTimeout pace the transport's pings (Start), and
	// how long a client that sent liveness pings may fall silent.
	PingInterval time.Duration
	PingTimeout  time.Duration
	// Inbound bounds the frames that wait for Serve's worker, in bytes, a
	// frame counting frameCost more than its own; a frame past it goes to
	// Serve's overflow. One frame waits whatever its size.
	Inbound int
	// FenceFailed is the frame written in place of the frames behind a
	// fence that failed, before the connection closes.
	FenceFailed []byte
	// OnStop, if set, runs once as the connection stops, before the
	// transport closes.
	OnStop func()
	// OnFellBehind, if set, runs when a batch or fence finds the queue
	// full, before the connection stops.
	OnFellBehind func()
}

// batch is one place in the queue: frames written one after another, with
// nothing between them, or a fence. A batch of one frame, the most of
// them, is that frame, one, without a slice of frames to allocate.
type batch struct {
	one    []byte
	frames [][]byte
	// last closes the connection once the frames are written.
	last  bool
	fence Fence
	// slot, if set, is a place for frames to come (Reserve).
	slot *Slot
}

// A Slot is a place in a connection's queue, kept for frames that are not
// made yet, such as a result still being encoded: the writer waits there
// until they are given (Fill), and writes them, then the frames queued
// after the slot. A slot not filled within Options.WriteTimeout stops the
// connection, as a write that takes longer does.
type Slot struct {
	frames [][]byte
	once   sync.Once
	filled chan struct{}
}

// Fill gives the slot its frames, written one after another, with nothing
// between them; only the first Fill gives any.
func (s *Slot) Fill(frames ...[]byte) {
	s.once.Do(func() {
		s.frames = frames
		close(s.filled)
	})
}

// Reserve queues a slot for frames to come, and returns it, or nil when
// the connection is closing or stopped, or fell behind.
func (c *Conn) Reserve() *Slot {
	s := &Slot{filled: make(chan struct{})}
	if !c.enqueue(batch{slot: s}) {
		return nil
	}
	return s
}

// Conn is a connection's runtime: its bounded write queue, the writer and
// pinger goroutines that drain it and check the transport, and the reader
// and in-order worker of Serve. Its methods are safe for concurrent use.
type Conn struct {
	t       Writer
	options Options
	// queue is the batches waiting to be written, a ring that grows to
	// Options.Queue, from head, of n of them, under qmu. idle is set while
	// no writer runs, once started: whoever queues the next batch starts
	// one (Wake), which writes until the queue is empty, so that an idle
	// connection, as most are, keeps no goroutine for it.
	qmu   sync.Mutex
	queue []batch
	head  int
	n     int
	idle  bool
	// writer is writeLoop, made once, which a go statement starts without
	// allocating.
	writer func()
	// room, while Serve's worker or reader waits for the queue to drain
	// below paceAt (waitRoom), is closed once it does, which wakes them
	// all.
	room chan struct{}
	done chan struct{}
	stop sync.Once
	// stopped is set as done is closed, for enqueue to tell without a
	// channel operation.
	stopped atomic.Bool
	// closing is set once the last batch is queued; nothing more is queued,
	// and Serve's worker drops the frames still waiting. closeCode and
	// closeReason are the status the transport closes with, if it can
	// (StatusCloser), set before that batch is queued.
	closing     atomic.Bool
	closeCode   int
	closeReason string
	// pinged is set by the first liveness ping (§1); lastFrame is when the
	// latest frame arrived, in Unix nanoseconds.
	pinged    atomic.Bool
	lastFrame atomic.Int64
	// ctx is the writer's context, canceled as the connection stops.
	ctx    context.Context
	cancel context.CancelFunc
	// timer bounds each write (Options.WriteTimeout), once for the
	// connection rather than a context with a deadline for each frame:
	// deadline is when the write under way must be done, in Unix
	// nanoseconds, or 0 between writes, and armed is set while timer is.
	timer    *time.Timer
	deadline atomic.Int64
	armed    atomic.Bool
	// pinger fires each ping (Start), under pingMu.
	pingMu sync.Mutex
	pinger *time.Timer
}

// NewConn returns the runtime of a connection on t. Start starts it.
func NewConn(t Writer, options Options) *Conn {
	c := &Conn{t: t, options: options, done: make(chan struct{})}
	c.writer = c.writeLoop
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.lastFrame.Store(time.Now().UnixNano())
	if options.WriteTimeout > 0 {
		c.timer = time.AfterFunc(options.WriteTimeout, c.writeExpired)
		c.timer.Stop()
	}
	return c
}

// Start starts the writer and, with ping, the pinger.
func (c *Conn) Start(ping bool) {
	// What was queued before is written now; until then, nobody started a
	// writer for it, as idle was not set.
	c.qmu.Lock()
	run := c.n > 0
	c.idle = !run
	c.qmu.Unlock()
	if run {
		go c.writer()
	}
	if ping && c.options.PingInterval > 0 {
		// A timer, not a goroutine, waits for each ping: an idle
		// connection keeps no goroutine for its pings.
		t := time.AfterFunc(time.Hour, c.ping)
		t.Stop()
		c.pingMu.Lock()
		c.pinger = t
		c.pingMu.Unlock()
		t.Reset(c.options.PingInterval)
	}
}

// Done is closed once the connection stops.
func (c *Conn) Done() <-chan struct{} { return c.done }

// Stopped reports whether the connection stopped.
func (c *Conn) Stopped() bool { return c.stopped.Load() }

// Closing reports whether the connection's last batch is queued, or it
// stopped.
func (c *Conn) Closing() bool { return c.closing.Load() }

// Queued is the number of batches waiting to be written.
func (c *Conn) Queued() int {
	c.qmu.Lock()
	defer c.qmu.Unlock()
	return c.n
}

// Send queues frames as one batch: written one after another, with no
// other frame between them, in one place in the queue. A full queue stops
// the connection. It reports false when the connection is closing or
// stopped, or fell behind.
func (c *Conn) Send(frames ...[]byte) bool {
	switch len(frames) {
	case 0:
		return true
	case 1:
		return c.enqueue(batch{one: frames[0]})
	}
	return c.enqueue(batch{frames: frames})
}

// SendFrame queues one frame, as Send does, without a slice of frames.
func (c *Conn) SendFrame(frame []byte) bool { return c.enqueue(batch{one: frame}) }

// Fence holds the writer, and so every frame queued after it, until f is
// done; see Fence.
func (c *Conn) Fence(f Fence) bool { return c.enqueue(batch{fence: f}) }

func (c *Conn) enqueue(b batch) bool {
	queued, wake := c.enqueueDeferred(b)
	if wake {
		c.Wake()
	}
	return queued
}

// SendFrameDeferred queues one frame as SendFrame does, but leaves the
// writer waiting for it, if it is: it reports whether the frame was
// queued, and whether the writer is to be woken for it with Wake, which
// the caller does once it has queued what else it queues, such as a
// broadcast's frame to every connection: so that waking the writers is
// not part of what it does while it holds a lock.
func (c *Conn) SendFrameDeferred(frame []byte) (queued, wake bool) {
	return c.enqueueDeferred(batch{one: frame})
}

// Wake starts the writer for what SendFrameDeferred queued; only the
// caller told to wake it does, so that one writer runs at a time.
func (c *Conn) Wake() {
	go c.writer()
}

func (c *Conn) enqueueDeferred(b batch) (queued, wake bool) {
	// A connection closing or stopped queues nothing, even when its
	// queue has room.
	if c.closing.Load() || c.stopped.Load() {
		return false, false
	}
	return c.push(b, c.options.OnFellBehind)
}

// push queues a batch, and reports whether the writer waits for it; a
// full queue stops the connection, once fellBehind, if set, has run.
func (c *Conn) push(b batch, fellBehind func()) (queued, wake bool) {
	c.qmu.Lock()
	if c.n == len(c.queue) && !c.grow() {
		c.qmu.Unlock()
		// A slow client holds up neither its sender nor anyone else's.
		if fellBehind != nil {
			fellBehind()
		}
		c.Stop()
		return false, false
	}
	c.queue[(c.head+c.n)%len(c.queue)] = b
	c.n++
	wake = c.idle
	c.idle = false
	c.qmu.Unlock()
	return true, wake
}

// initialQueue is the room a queue starts with: it grows, as batches pile
// up, to Options.Queue, so that an idle connection, as most are, keeps
// little.
const initialQueue = 4

// grow makes the queue's ring larger, with qmu held, up to Options.Queue,
// and reports whether it did.
func (c *Conn) grow() bool {
	bound := max(c.options.Queue, 1)
	if len(c.queue) >= bound {
		return false
	}
	ring := make([]batch, min(max(2*len(c.queue), initialQueue), bound))
	for i := range c.n {
		ring[i] = c.queue[(c.head+i)%len(c.queue)]
	}
	c.queue, c.head = ring, 0
	return true
}

// next returns the next batch to write, or reports false once the queue is
// empty, when the writer ends and whoever queues the next batch starts
// another, or the connection stopped.
func (c *Conn) next() (batch, bool) {
	if c.stopped.Load() {
		return batch{}, false
	}
	c.qmu.Lock()
	defer c.qmu.Unlock()
	if c.n == 0 {
		c.idle = true
		return batch{}, false
	}
	b := c.queue[c.head]
	c.queue[c.head] = batch{}
	c.head = (c.head + 1) % len(c.queue)
	c.n--
	if c.room != nil && c.n < c.paceAt() {
		close(c.room)
		c.room = nil
	}
	return b, true
}

// paceAt is how many batches waiting hold up Serve's worker: half the
// queue's bound.
func (c *Conn) paceAt() int { return max(c.options.Queue/2, 1) }

// waitRoom waits while half the queue's bound or more waits to be written,
// and reports false if the connection stops meanwhile.
func (c *Conn) waitRoom() bool {
	c.qmu.Lock()
	for c.n >= c.paceAt() {
		if c.room == nil {
			c.room = make(chan struct{})
		}
		room := c.room
		c.qmu.Unlock()
		select {
		case <-room:
		case <-c.done:
			return false
		}
		c.qmu.Lock()
	}
	c.qmu.Unlock()
	return true
}

// SendLast queues the connection's last frame, such as an error about the
// connection as a whole (§1.1), after the frames already queued; the
// connection closes once it is written, and nothing more is queued. A full
// queue stops the connection at once. It reports whether the frame was
// queued; only the first call queues one.
func (c *Conn) SendLast(frame []byte) bool {
	return c.SendLastClosing(frame, 0, "")
}

// SendLastClosing queues the connection's last frame, as SendLast does, and
// has a transport that can (StatusCloser) close with the status code and
// reason once it is written, unless code is 0.
func (c *Conn) SendLastClosing(frame []byte, code int, reason string) bool {
	if !c.closing.CompareAndSwap(false, true) {
		return false
	}
	if c.stopped.Load() {
		return false
	}
	// Only the call that queues the last frame sets the status, and before
	// the writer can read it.
	c.qmu.Lock()
	c.closeCode, c.closeReason = code, reason
	c.qmu.Unlock()
	queued, wake := c.push(batch{one: frame, last: true}, nil)
	if wake {
		c.Wake()
	}
	return queued
}

// Stop ends the connection at once.
func (c *Conn) Stop() {
	c.stop.Do(func() {
		c.stopped.Store(true)
		close(c.done)
		c.pingMu.Lock()
		if c.pinger != nil {
			c.pinger.Stop()
		}
		c.pingMu.Unlock()
		c.cancel()
		if c.timer != nil {
			c.timer.Stop()
		}
		if c.options.OnStop != nil {
			c.options.OnStop()
		}
		_ = c.t.Close()
	})
}

// Pong answers a liveness ping (§1), before sign-in too.
func (c *Conn) Pong() {
	c.pinged.Store(true)
	c.SendFrame(PongFrame)
}

// write writes one frame, within Options.WriteTimeout: a write still under
// way then stops the connection, which cancels the context the writer
// has, and closes the transport.
func (c *Conn) write(frame []byte) error {
	if c.timer == nil {
		return c.t.Write(c.ctx, frame)
	}
	c.deadline.Store(time.Now().Add(c.options.WriteTimeout).UnixNano())
	// The timer, once armed, stays armed while writes follow each other,
	// and writeExpired arms it again for the write under way.
	if c.armed.CompareAndSwap(false, true) {
		c.timer.Reset(c.options.WriteTimeout)
	}
	err := c.t.Write(c.ctx, frame)
	c.deadline.Store(0)
	return err
}

// waitSlot waits for a slot to be filled, as long as a write may take,
// and reports whether it was: else the write timer stops the connection.
func (c *Conn) waitSlot(s *Slot) bool {
	if c.timer != nil {
		c.deadline.Store(time.Now().Add(c.options.WriteTimeout).UnixNano())
		if c.armed.CompareAndSwap(false, true) {
			c.timer.Reset(c.options.WriteTimeout)
		}
		defer c.deadline.Store(0)
	}
	select {
	case <-c.done:
		return false
	case <-s.filled:
		return true
	}
}

// writeExpired runs when the write timer fires: it stops the connection
// if the write under way is past its deadline, arms the timer again for
// one that is not, and else leaves it unarmed until the next write.
func (c *Conn) writeExpired() {
	for {
		if deadline := c.deadline.Load(); deadline != 0 {
			if left := time.Until(time.Unix(0, deadline)); left > 0 {
				c.timer.Reset(left)
				return
			}
			c.Stop()
			return
		}
		c.armed.Store(false)
		// A write that began before armed was cleared found the timer
		// armed, and left it to this.
		if c.deadline.Load() == 0 || !c.armed.CompareAndSwap(false, true) {
			return
		}
	}
}

func (c *Conn) writeLoop() {
	for {
		b, ok := c.next()
		if !ok {
			return
		}
		if b.slot != nil {
			if !c.waitSlot(b.slot) {
				return
			}
			b.frames = b.slot.frames
			if b.frames == nil {
				continue
			}
		}
		if b.fence != nil {
			select {
			case <-c.done:
				return
			case <-b.fence.Done():
			}
			if b.fence.Err() != nil {
				// What the frames behind it acknowledge did not happen:
				// the connection closes rather than send them.
				_ = c.write(c.options.FenceFailed)
				c.Stop()
				return
			}
			continue
		}
		if b.frames == nil {
			if err := c.write(b.one); err != nil {
				c.Stop()
				return
			}
		}
		for _, frame := range b.frames {
			select {
			case <-c.done:
				return
			default:
			}
			if err := c.write(frame); err != nil {
				c.Stop()
				return
			}
		}
		if b.last {
			// The last frame explains the close; a close handshake
			// would wait on a peer that may not be reading, but for one
			// with a status (SendLastClosing), which the transport bounds
			// in time.
			c.qmu.Lock()
			code, reason := c.closeCode, c.closeReason
			c.qmu.Unlock()
			if closer, ok := c.t.(StatusCloser); ok && code != 0 {
				_ = closer.CloseStatus(code, reason)
			}
			c.Stop()
			return
		}
	}
}

// ping pings the transport, which finds dead ones, at each interval, and
// closes a connection whose client sent liveness pings (§1) and then fell
// silent for three intervals: its page is frozen or gone even if the
// transport is not. Three intervals leave room for background timer
// throttling. It runs on the pinger's own goroutine, as a ticker's
// receiver did, and the next ping is an interval after this one began,
// or at once when this one took longer.
func (c *Conn) ping() {
	if c.stopped.Load() {
		return
	}
	interval, timeout := c.options.PingInterval, c.options.PingTimeout
	start := time.Now()
	if c.pinged.Load() && start.Sub(time.Unix(0, c.lastFrame.Load())) > 3*interval+timeout {
		c.Stop()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	err := c.t.Ping(ctx)
	cancel()
	if err != nil {
		c.Stop()
		return
	}
	c.pingMu.Lock()
	if !c.stopped.Load() {
		c.pinger.Reset(max(0, interval-time.Since(start)))
	}
	c.pingMu.Unlock()
}

// InboundQueue is how many frames of the largest size a client may send
// wait for a connection's worker at most (Options.Inbound); frameCost is
// what each frame counts beside its bytes, so that tiny ones are bounded
// too.
const (
	InboundQueue = 64
	frameCost    = 64
)

// Serve reads frames with read until it fails or the connection stops.
// The exact liveness ping is answered at once, without waiting for the
// frames before it (§1). Every other frame goes to process, in order, each
// to completion before the next, on a worker goroutine of the
// connection's own, which makes auth a barrier (§3.2.2). The reader never
// waits for the worker, so that the transport's pings and close stay
// answered however far ahead of it a client sends: the frames wait for
// the worker up to Options.Inbound bytes, and one past them goes to
// overflow instead, on the reader's goroutine. Overflow's answer waits for
// room in the queue, as the worker's do, so that a burst of them cannot
// overrun it; meanwhile the reader reads nothing, pings and close
// included, until the client reads what is queued for it. Frames read
// before reading ended are still processed, unless the connection is
// closing. Once reading ends, readDone runs, if
// set, and Serve returns when the worker has finished.
//
// The worker takes the next frame only while less than half of the
// queue's bound waits to be written (Options.Queue): what a client's
// requests queue for it, such as their replies, and the broadcasts of
// what it posts, then waits for it to read, and its requests wait in turn,
// so that a client that sends many at once, each before the result of the
// one before, is paced by how fast it reads rather than disconnected, and
// so is the reader past Options.Inbound. The
// other half is room for what others queue for it meanwhile, such as
// their broadcasts, which a client that stops reading still falls behind
// on.
func (c *Conn) Serve(read func() ([]byte, error), process, overflow func(payload []byte), readDone func()) {
	// waiting are the frames read and not yet taken by the worker, from
	// head on, which take held bytes (frameCost each more); ended is set
	// once reading ended. All under mu, which wake waits on.
	var (
		mu      sync.Mutex
		wake    = sync.NewCond(&mu)
		waiting [][]byte
		head    int
		held    int
		ended   bool
	)
	worked := make(chan struct{})
	go func() {
		defer close(worked)
		for {
			mu.Lock()
			for head == len(waiting) && !ended {
				wake.Wait()
			}
			if head == len(waiting) {
				mu.Unlock()
				return
			}
			payload := waiting[head]
			waiting[head], head, held = nil, head+1, held-len(payload)-frameCost
			if head == len(waiting) {
				// Emptied: kept for the next frames, unless a burst grew it.
				waiting, head = waiting[:0], 0
				if cap(waiting) > InboundQueue {
					waiting = nil
				}
			}
			mu.Unlock()
			if !c.waitRoom() {
				continue
			}
			if !c.closing.Load() {
				process(payload)
			}
		}
	}()
	defer func() {
		if readDone != nil {
			readDone()
		}
		mu.Lock()
		ended = true
		wake.Signal()
		mu.Unlock()
		<-worked
	}()
	for {
		payload, err := read()
		if err != nil || c.stopped.Load() {
			return
		}
		c.lastFrame.Store(time.Now().UnixNano())
		if bytes.Equal(payload, PingFrame) {
			c.Pong()
			continue
		}
		mu.Lock()
		// One frame waits however large: it is no larger than a client may
		// send.
		fits := head == len(waiting) || held+len(payload)+frameCost <= c.options.Inbound
		if fits {
			waiting = append(waiting, payload)
			held += len(payload) + frameCost
			wake.Signal()
		}
		mu.Unlock()
		// Overflow's answer waits for room as the worker's replies do, so
		// that a client that sends far ahead without reading falls behind
		// on its own requests, not on a burst of retry_after.
		if !fits && !c.closing.Load() && c.waitRoom() {
			overflow(payload)
		}
	}
}

// WebSocket is a WebSocket transport (§1), which carries text frames.
type WebSocket struct{ Conn *websocket.Conn }

var errBinaryFrame = errors.New("text frames required")

// Read returns the next frame. A binary frame closes the WebSocket.
func (t WebSocket) Read(ctx context.Context) ([]byte, error) {
	kind, payload, err := ReadMessage(ctx, t.Conn)
	if err != nil {
		return nil, err
	}
	if kind != websocket.MessageText {
		_ = t.Conn.Close(websocket.StatusUnsupportedData, "text frames required")
		return nil, errBinaryFrame
	}
	return payload, nil
}

// Write sends one text frame. It writes without ctx, which websocket.Conn
// would watch with a context.AfterFunc of each write: a Conn's own timer
// bounds the write (Options.WriteTimeout), and closing the WebSocket, as
// a Conn that stops does, ends a write under way.
func (t WebSocket) Write(_ context.Context, frame []byte) error {
	return t.Conn.Write(context.Background(), websocket.MessageText, frame)
}

// Ping pings at the WebSocket level.
func (t WebSocket) Ping(ctx context.Context) error { return t.Conn.Ping(ctx) }

// Close closes the WebSocket without a handshake.
func (t WebSocket) Close() error { return t.Conn.CloseNow() }

// CloseStatus closes the WebSocket with a close frame of the status code
// and reason, and the handshake, which the library bounds in time.
func (t WebSocket) CloseStatus(code int, reason string) error {
	return t.Conn.Close(websocket.StatusCode(code), reason)
}

// readBuffers are the buffers ReadMessage reads into.
var readBuffers = sync.Pool{New: func() any { return new(bytes.Buffer) }}

// ReadMessage reads the next message of a WebSocket, as Conn.Read does, into
// a buffer of a pool, and returns a copy of the size it has: Conn.Read
// grows a new buffer for each message, which for one of tens of kilobytes,
// such as a page of history, allocates it several times over.
func ReadMessage(ctx context.Context, ws *websocket.Conn) (websocket.MessageType, []byte, error) {
	kind, r, err := ws.Reader(ctx)
	if err != nil {
		return 0, nil, err
	}
	buf := readBuffers.Get().(*bytes.Buffer)
	defer func() {
		// A buffer grown for a large message is not kept.
		if buf.Cap() <= 1<<20 {
			buf.Reset()
			readBuffers.Put(buf)
		}
	}()
	if _, err := buf.ReadFrom(r); err != nil {
		return 0, nil, err
	}
	return kind, bytes.Clone(buf.Bytes()), nil
}
