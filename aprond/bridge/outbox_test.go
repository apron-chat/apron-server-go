package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
)

// outboxing is an extension that links to a network, and sends to it
// through an outbox.
type outboxing struct {
	host   *aprond.Host
	link   *aprond.Link
	outbox *Outbox
}

func (*outboxing) Name() string { return "outboxing" }

func (o *outboxing) Init(r *aprond.Registrar) error {
	var err error
	o.link, err = r.Remote("https://chat.example", aprond.LinkOptions{Rooms: []aprond.LinkRoom{{Room: "general", Remote: "C1", Direction: aprond.LinkBoth}}})
	o.host, o.outbox = r.Host, NewOutbox(r.Host, o.link, Limit{Every: 40 * time.Millisecond, Burst: 1})
	return err
}

// Post sends each part once, records each, and sends no part again that
// may have been sent before a restart; Send throttles, and waits as long
// as the network asks, or under Handle hands its event back for then.
func TestOutbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	o := &outboxing{}
	server := aprondtest.Serve(t, aprond.DefaultConfig(), o)
	ada := server.Member("ada")
	id, err := ada.Post("general", "three parts")
	if err != nil {
		t.Fatal(err)
	}
	var sent []string
	send := func(fail int) func(ctx context.Context, i int, part string) (string, error) {
		return func(_ context.Context, i int, part string) (string, error) {
			if i == fail {
				return "", errors.New("the network is down")
			}
			sent = append(sent, part)
			return fmt.Sprintf("ts%d", i), nil
		}
	}
	parts := []string{"a", "b", "c"}
	if err := o.outbox.Post(ctx, "C1", id, parts, send(1)); err == nil {
		t.Fatal("a failed part")
	}
	if err := o.outbox.Post(ctx, "C1", id, parts, send(-1)); err != nil {
		t.Fatal(err)
	}
	// Handed again: nothing more is sent.
	if err := o.outbox.Post(ctx, "C1", id, parts, send(-1)); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(sent) != "[a b c]" {
		t.Fatalf("sent %q", sent)
	}
	var recorded []string
	for _, remote := range o.link.Remotes(id) {
		recorded = append(recorded, fmt.Sprintf("%s %s %d", remote.Room, remote.Message, remote.Part))
	}
	if fmt.Sprint(recorded) != "[C1 ts0 0 C1 ts1 1 C1 ts2 2]" {
		t.Fatalf("recorded %q", recorded)
	}

	// The bridge stopped after sending a part, and before recording it:
	// its intent stays, and the part is not sent again.
	other, err := ada.Post("general", "crashed")
	if err != nil {
		t.Fatal(err)
	}
	if err := o.host.Store().Put(fmt.Sprintf("outbox %s %s 0", o.link.Address(), other), "C1"); err != nil {
		t.Fatal(err)
	}
	sent = nil
	if err := o.outbox.Post(ctx, "C1", other, []string{"crashed"}, send(-1)); err != nil || len(sent) != 0 {
		t.Fatalf("after a crash: sent %q, %v", sent, err)
	}
	if keys := o.host.Store().Keys("outbox "); len(keys) != 0 {
		t.Fatalf("intents left: %q", keys)
	}
	if err := o.outbox.Post(ctx, "C1", id, parts, send(-1)); err != nil || len(sent) != 0 {
		t.Fatalf("sent again: %q, %v", sent, err)
	}

	// The throttle: one each 40ms; the network's wait, a second at least.
	started := time.Now()
	for range 3 {
		if err := o.outbox.Send(ctx, "C2", func(context.Context) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if elapsed := time.Since(started); elapsed < 80*time.Millisecond {
		t.Fatalf("three sends in %s", elapsed)
	}
	tries := 0
	started = time.Now()
	err = o.outbox.Send(ctx, "C3", func(context.Context) error {
		if tries++; tries == 1 {
			return RetryAfter(0, errors.New("ratelimited"))
		}
		return nil
	})
	if err != nil || tries != 2 || time.Since(started) < minRetryAfter {
		t.Fatalf("Retry-After: %v, %d tries in %s", err, tries, time.Since(started))
	}
	refused := errors.New("refused")
	if err := o.outbox.Send(ctx, "C3", func(context.Context) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("a refusal: %v", err)
	}

	// Under Handle, an event waits out of fn: for the limit before its
	// first send, which it hands back, and after it in fn, so that what
	// it sent is not sent again; for the network's wait, handed back.
	var sends []string
	handle := o.outbox.Handle(func(ctx context.Context, room string, _ aprond.Event) error {
		for _, line := range []string{"one", "two"} {
			if err := o.outbox.Send(ctx, room, func(context.Context) error {
				sends = append(sends, line)
				return nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err := handle(ctx, "C4", aprond.Event{}); err != nil || fmt.Sprint(sends) != "[one two]" {
		t.Fatalf("sent %q: %v", sends, err)
	}
	if err := handle(ctx, "C4", aprond.Event{}); !errors.Is(err, errThrottled) || fmt.Sprint(sends) != "[one two]" {
		t.Fatalf("throttled: sent %q: %v", sends, err)
	}
	time.Sleep(40 * time.Millisecond)
	if err := handle(ctx, "C4", aprond.Event{}); err != nil || fmt.Sprint(sends) != "[one two one two]" {
		t.Fatalf("sent %q: %v", sends, err)
	}
	ratelimited := errors.New("ratelimited")
	tries = 0
	err = o.outbox.Handle(func(ctx context.Context, room string, _ aprond.Event) error {
		return o.outbox.Send(ctx, room, func(context.Context) error {
			tries++
			return RetryAfter(0, ratelimited)
		})
	})(ctx, "C5", aprond.Event{})
	if !errors.Is(err, ratelimited) || tries != 1 {
		t.Fatalf("Retry-After under Handle: %v, %d tries", err, tries)
	}
}

// Reconnect waits longer after each end, and stops on a refusal of the
// bridge's credentials.
func TestReconnect(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var ends []time.Time
	denied := errors.New("401")
	err := Reconnect(ctx, logger, 10*time.Millisecond, 40*time.Millisecond, func(context.Context) error {
		ends = append(ends, time.Now())
		if len(ends) == 4 {
			return Unauthorized(denied)
		}
		return io.EOF
	})
	if !errors.Is(err, denied) || len(ends) != 4 {
		t.Fatalf("Reconnect = %v after %d", err, len(ends))
	}
	for i, least := range []time.Duration{10, 20, 40} {
		if gap := ends[i+1].Sub(ends[i]); gap < least*time.Millisecond {
			t.Fatalf("wait %d: %s", i, gap)
		}
	}
	cancel()
	if err := Reconnect(ctx, logger, time.Millisecond, time.Millisecond, func(context.Context) error { return io.EOF }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
}
