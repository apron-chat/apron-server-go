package core

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// slowWriter takes delay to write each frame, or, with delay negative,
// until its context is done, as a transport whose client stopped reading.
type slowWriter struct {
	delay   time.Duration
	written atomic.Int64
}

func (w *slowWriter) Write(ctx context.Context, _ []byte) error {
	if w.delay < 0 {
		<-ctx.Done()
		return ctx.Err()
	}
	select {
	case <-time.After(w.delay):
		w.written.Add(1)
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (*slowWriter) Ping(context.Context) error { return nil }
func (*slowWriter) Close() error               { return nil }

// A write that takes longer than WriteTimeout stops the connection, and
// cancels the context its writer has; writes that each take less do not,
// however long they take together, nor does a connection that waits
// between them.
func TestWriteTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stuck := &slowWriter{delay: -1}
		c := NewConn(stuck, Options{Queue: 8, WriteTimeout: time.Second})
		c.Start(false)
		c.SendFrame([]byte(`{}`))
		start := time.Now()
		<-c.Done()
		if waited := time.Since(start); waited != time.Second {
			t.Fatalf("a stuck write stopped the connection after %v, want 1s", waited)
		}

		slow := &slowWriter{delay: 900 * time.Millisecond}
		c = NewConn(slow, Options{Queue: 8, WriteTimeout: time.Second})
		c.Start(false)
		for range 2 {
			for range 5 {
				c.SendFrame([]byte(`{}`))
			}
			time.Sleep(10 * time.Second)
			synctest.Wait()
		}
		select {
		case <-c.Done():
			t.Fatalf("writes within the timeout stopped the connection after %d frames", slow.written.Load())
		default:
		}
		if slow.written.Load() != 10 {
			t.Fatalf("%d frames written, want 10", slow.written.Load())
		}
		c.Stop()
	})
}

// countingWriter counts the frames written, and signals each.
type countingWriter struct {
	written atomic.Int64
	wrote   chan struct{}
}

func (w *countingWriter) Write(context.Context, []byte) error {
	w.written.Add(1)
	select {
	case w.wrote <- struct{}{}:
	default:
	}
	return nil
}

func (*countingWriter) Ping(context.Context) error { return nil }
func (*countingWriter) Close() error               { return nil }

// Every frame queued is written, whether its sender woke the writer at
// once or later (SendFrameDeferred), however senders interleave.
func TestQueueWakes(t *testing.T) {
	w := &countingWriter{wrote: make(chan struct{}, 1)}
	c := NewConn(w, Options{Queue: 1 << 16, WriteTimeout: time.Minute})
	c.Start(false)
	defer c.Stop()
	const senders, frames = 8, 2000
	done := make(chan struct{})
	for s := range senders {
		go func() {
			defer func() { done <- struct{}{} }()
			for i := range frames {
				if (s+i)%3 == 0 {
					c.SendFrame([]byte(`{}`))
					continue
				}
				if _, wake := c.SendFrameDeferred([]byte(`{}`)); wake {
					if i%2 == 0 {
						go c.Wake()
					} else {
						c.Wake()
					}
				}
			}
		}()
	}
	for range senders {
		<-done
	}
	deadline := time.After(10 * time.Second)
	for w.written.Load() < senders*frames {
		select {
		case <-w.wrote:
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatalf("%d of %d frames written", w.written.Load(), senders*frames)
		}
	}
}

// pingWriter counts its pings, and fails them once fail is set.
type pingWriter struct {
	countingWriter
	pings atomic.Int64
	fail  atomic.Bool
}

func (w *pingWriter) Ping(context.Context) error {
	w.pings.Add(1)
	if w.fail.Load() {
		return context.DeadlineExceeded
	}
	return nil
}

// The transport is pinged at each interval, and a failed ping stops the
// connection; a client that sent liveness pings (§1) and then fell silent
// for three intervals and the timeout is closed, and one that goes on
// sending frames is not.
func TestPings(t *testing.T) {
	options := Options{Queue: 8, WriteTimeout: time.Second, PingInterval: 30 * time.Second, PingTimeout: 10 * time.Second}
	synctest.Test(t, func(t *testing.T) {
		w := &pingWriter{}
		c := NewConn(w, options)
		c.Start(true)
		time.Sleep(95 * time.Second)
		if n := w.pings.Load(); n != 3 {
			t.Fatalf("%d pings in 95 seconds, want 3", n)
		}
		w.fail.Store(true)
		time.Sleep(30 * time.Second)
		synctest.Wait()
		if !c.Stopped() {
			t.Fatal("a failed ping left the connection open")
		}
		n := w.pings.Load()
		time.Sleep(time.Minute)
		if w.pings.Load() != n {
			t.Fatal("a stopped connection was pinged")
		}
	})
	synctest.Test(t, func(t *testing.T) {
		silent := NewConn(&pingWriter{}, options)
		silent.Start(true)
		talking := NewConn(&pingWriter{}, options)
		talking.Start(true)
		silent.Pong()
		talking.Pong()
		for range 12 {
			time.Sleep(10 * time.Second)
			talking.lastFrame.Store(time.Now().UnixNano())
		}
		synctest.Wait()
		// 120 seconds of silence, past 3×30+10 = 100.
		if !silent.Stopped() || talking.Stopped() {
			t.Fatalf("after 120 s, the silent connection stopped %v, the talking one %v", silent.Stopped(), talking.Stopped())
		}
		talking.Stop()
	})
}

// The reader never waits for the worker: a frame that finds Inbound's
// bytes waiting goes to overflow, and the exact liveness ping after it is
// answered at once, while the worker is busy; the frames that waited are
// processed in order once it is not.
func TestServeOverflows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const frames, fit = 30, 10
		w := &slowWriter{}
		c := NewConn(w, Options{Queue: 8, Inbound: fit * (3 + frameCost), WriteTimeout: time.Second})
		c.Start(false)
		sent := 0
		read := func() ([]byte, error) {
			switch sent++; {
			case sent <= frames:
				return fmt.Appendf(nil, "%03d", sent), nil
			case sent == frames+1:
				return PingFrame, nil
			}
			<-c.Done()
			return nil, context.Canceled
		}
		busy := make(chan struct{})
		var mu sync.Mutex
		var processed, overflowed []string
		go c.Serve(read, func(payload []byte) {
			<-busy
			mu.Lock()
			processed = append(processed, string(payload))
			mu.Unlock()
		}, func(payload []byte) {
			mu.Lock()
			overflowed = append(overflowed, string(payload))
			mu.Unlock()
		}, nil)
		synctest.Wait()
		if w.written.Load() != 1 {
			t.Fatalf("%d frames written while the worker is busy, want the pong", w.written.Load())
		}
		close(busy)
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		c.Stop()
		// The worker took the first frame, or not, as the others came.
		if n := len(processed); n != fit && n != fit+1 || n+len(overflowed) != frames {
			t.Fatalf("%d frames processed, %d overflowed, of %d", n, len(overflowed), frames)
		}
		if !slices.IsSorted(processed) {
			t.Fatalf("processed %q, want them in order", processed)
		}
	})
}

// A client that sends many requests at once, each queueing two frames for
// it, is paced by how fast it reads, and keeps its connection, with every
// frame written, however small its queue; one that stops reading still
// falls behind on what others queue for it.
func TestServePacesOwnRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requests = 200
		w := &slowWriter{delay: time.Millisecond}
		var fellBehind atomic.Bool
		c := NewConn(w, Options{Queue: 8, Inbound: 1 << 20, WriteTimeout: time.Second, OnFellBehind: func() { fellBehind.Store(true) }})
		c.Start(false)
		sent := 0
		read := func() ([]byte, error) {
			if sent == requests {
				<-c.Done()
				return nil, context.Canceled
			}
			sent++
			return []byte(`{"method":"message"}`), nil
		}
		served := make(chan struct{})
		go func() {
			defer close(served)
			c.Serve(read, func([]byte) { c.Send([]byte(`{"result":{}}`), []byte(`{"method":"message"}`)) }, func([]byte) { t.Error("a frame overflowed") }, nil)
		}()
		for w.written.Load() < 2*requests && !c.Stopped() {
			time.Sleep(time.Millisecond)
		}
		if fellBehind.Load() || w.written.Load() != 2*requests {
			t.Fatalf("fell behind %v with %d of %d frames written", fellBehind.Load(), w.written.Load(), 2*requests)
		}

		// Others' frames, which Serve does not pace, overflow the queue of
		// a client that stopped reading.
		w.delay = -1
		for range 10 {
			c.SendFrame([]byte(`{}`))
		}
		<-c.Done()
		if !fellBehind.Load() {
			t.Fatal("a client that stopped reading did not fall behind")
		}
		<-served
	})
}
