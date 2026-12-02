package bridge

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Sending out. A bridge sends the room's records to its network as the
// server hands them to it, a remote room at a time, in order
// (aprond.Registrar.FollowBy with aprond.Link.Outbound), and at least
// once: an event is handed again until it is handled, after a restart
// too. An Outbox is what it sends them through:
//
//   - Each remote room has a throttle, the network's limit on what is
//     sent there (Limit), and a send the network refuses for now, such
//     as Slack's HTTP 429, waits as long as its Retry-After says
//     (RetryAfter), and is sent again, holding up the room's later ones.
//     Nothing is dropped: a send that fails otherwise fails its event,
//     which FollowBy hands again later, and a room that waits holds its
//     events in the log, not in memory (FollowBy's bound).
//   - A new message is sent once (Post): the bridge records each part's
//     ID on the network as it is sent (aprond.Link.Record), which a
//     resend finds, and an intent before it, in the store, which a
//     restart finds when the bridge stopped between the send and the
//     record. Such a part may have been sent, or not: the Outbox sends
//     it no more, and logs it, as a message lost is better than one
//     sent twice for each crash. An edit, a deletion, or a reaction is
//     the same when sent twice, and goes through Send.

// Limit is a network's limit on what a bridge sends to one of its rooms:
// one send each Every, after a Burst of them at once, such as Slack's
// one message a second for each channel, or an IRC server's flood limit.
// The zero Limit is none.
type Limit struct {
	Every time.Duration
	Burst int
}

// RetryAfter wraps err, of a send that the network refused for now and
// said to send again after d, such as an HTTP 429 with Retry-After:
// Outbox.Send waits d, holding up the room's later sends, and sends it
// again.
func RetryAfter(d time.Duration, err error) error { return &retryAfter{d: d, err: err} }

type retryAfter struct {
	d   time.Duration
	err error
}

func (e *retryAfter) Error() string { return fmt.Sprintf("%v (retry after %s)", e.err, e.d) }
func (e *retryAfter) Unwrap() error { return e.err }

// maxRetryAfter bounds a wait RetryAfter asks for, and minRetryAfter is
// the least one: a network that says 0 is asked again no sooner.
const (
	maxRetryAfter = 10 * time.Minute
	minRetryAfter = time.Second
)

// Outbox sends a link's records to its network: each remote room in turn,
// throttled, and each new message once. An Outbox is safe for concurrent
// use.
type Outbox struct {
	host  *aprond.Host
	link  *aprond.Link
	limit Limit

	mu    sync.Mutex
	rooms map[string]*rate.Limiter
}

// NewOutbox returns the outbox of the link, which the extension of host
// holds, with the network's limit on each of its rooms.
func NewOutbox(host *aprond.Host, link *aprond.Link, limit Limit) *Outbox {
	return &Outbox{host: host, link: link, limit: limit, rooms: make(map[string]*rate.Limiter)}
}

// throttle is the remote room's limiter.
func (o *Outbox) throttle(remoteRoom string) *rate.Limiter {
	o.mu.Lock()
	defer o.mu.Unlock()
	l := o.rooms[remoteRoom]
	if l == nil {
		l = rate.NewLimiter(rate.Inf, 0)
		if o.limit.Every > 0 {
			l = rate.NewLimiter(rate.Every(o.limit.Every), max(o.limit.Burst, 1))
		}
		o.rooms[remoteRoom] = l
	}
	return l
}

// Send calls send, which sends something to the remote room, once the
// room's limit allows it, and again after the wait a RetryAfter error of
// its asks for, until it succeeds, fails otherwise, which Send returns,
// or ctx is done. It waits meanwhile, as the bridge's other sends to the
// room do, which is how a room the network slows holds up its events,
// not memory.
func (o *Outbox) Send(ctx context.Context, remoteRoom string, send func(ctx context.Context) error) error {
	throttle := o.throttle(remoteRoom)
	for {
		if err := throttle.Wait(ctx); err != nil {
			return err
		}
		err := send(ctx)
		later, ok := errors.AsType[*retryAfter](err)
		if !ok {
			return err
		}
		wait := min(max(later.d, minRetryAfter), maxRetryAfter)
		o.host.Logger().Warn("the network asks to send again later", "room", remoteRoom, "retry_in", wait, "error", later.err)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Post sends the new message id to the remote room, a part of its text
// at a time (Split), each once: send sends part i, which is parts[i], and
// returns its ID on the network, which Post records against the message
// as its part i (aprond.Link.Record), so that a later edit or deletion
// finds each part (aprond.Link.Remotes), and an event handed again sends
// only the parts not recorded. Before each send, Post keeps an intent in the store,
// which it lets go of once the part is recorded: one found from before a
// restart is of a part that may have been sent, which is not sent again,
// nor the parts after it, and is logged. Each send goes through Send,
// with its limit and waits.
func (o *Outbox) Post(ctx context.Context, remoteRoom string, id apron.LogID, parts []string, send func(ctx context.Context, i int, part string) (remoteID string, err error)) error {
	sent := 0
	for _, remote := range o.link.Remotes(id) {
		if remote.Room == remoteRoom && remote.Kind == "" {
			sent++
		}
	}
	kv := o.host.Store()
	for i := sent; i < len(parts); i++ {
		intent := fmt.Sprintf("outbox %s %s %d", o.link.Address(), id, i)
		var was string
		if found, _ := kv.Get(intent, &was); found {
			o.host.Logger().Warn("a part of a message may have been sent before a restart; it is not sent again",
				"message_id", id.String(), "part", i, "room", remoteRoom)
			return kv.Delete(intent)
		}
		if err := kv.Put(intent, remoteRoom); err != nil {
			return err
		}
		if err := o.host.Sync(ctx); err != nil {
			return err
		}
		var remoteID string
		err := o.Send(ctx, remoteRoom, func(ctx context.Context) error {
			var err error
			remoteID, err = send(ctx, i, parts[i])
			return err
		})
		if err != nil {
			// Not sent: the event's next try sends it.
			if deleted := kv.Delete(intent); deleted != nil {
				return errors.Join(err, deleted)
			}
			return err
		}
		if err := o.link.Record(ctx, id, aprond.RemoteMessage{Room: remoteRoom, Message: remoteID, Part: i}); err != nil {
			return err // the intent stays: sent, not recorded
		}
		if err := kv.Delete(intent); err != nil {
			return err
		}
	}
	return nil
}

// Unauthorized wraps err, of a connection or a request the network
// refused for its credentials, such as HTTP 401, Slack's invalid_auth or
// token_revoked, or IRC's 464: trying again does not mend it, and
// Reconnect stops on it.
func Unauthorized(err error) error { return unauthorized{err} }

type unauthorized struct{ error }

func (e unauthorized) Unwrap() error { return e.error }

// IsUnauthorized reports whether err is one Unauthorized wraps.
func IsUnauthorized(err error) bool {
	_, ok := errors.AsType[unauthorized](err)
	return ok
}

// Reconnect keeps a connection to the network: it calls connect, which
// connects and serves the connection until it ends, again and again
// until ctx is done, which it returns, or connect returns an error that
// Unauthorized wraps, such as for a password or token the network
// refuses, which it returns, as connecting again would not mend it, and
// would hammer the network. Between two calls it waits from least,
// doubling after each end up to most, with up to a fifth more at random,
// so that bridges that lost their network together do not come back
// together; a connection that lasted most or more starts again from
// least. Each end is logged.
func Reconnect(ctx context.Context, logger *slog.Logger, least, most time.Duration, connect func(ctx context.Context) error) error {
	delay := least
	for {
		started := time.Now()
		err := connect(ctx)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case IsUnauthorized(err):
			logger.Error("the network refuses the bridge's credentials; not connecting again", "error", err)
			return err
		case time.Since(started) >= most:
			delay = least
		}
		wait := delay + rand.N(delay/5+1)
		logger.Warn("the connection to the network ended", "error", err, "retry_in", wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		delay = min(2*delay, most)
	}
}
