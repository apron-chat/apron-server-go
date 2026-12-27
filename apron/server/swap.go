package server

import (
	"context"
	"io"

	"github.com/apron-chat/apron-server-go/apron"
)

// swapReadLimit is the read limit of a connection turned around (Swap):
// a client's, as the frames it reads are results, such as a page of
// history, well above the 256 KiB a request may be (§1).
const swapReadLimit = 32 << 20

// swapped is a connection turned around (Conn.Swap): the frames it reads,
// for its Transport.
type swapped struct {
	c      *Conn
	frames chan []byte
}

// Swap turns the connection around, as the mirror of trusted federation
// does when the owner of its rooms connects to it (shazow/apron
// recipes/trusted_federation.md, "Link connections"): the owner signs in,
// the mirror answers, and the owner is then the server on the connection.
// From the next frame the connection reads, the Server serves nothing on
// it: it hands every frame it reads to the returned Transport, whose
// Writes it sends, so that the backend is the client on it, such as with
// package apron/client's Open.
//
// The backend calls Swap in the Auth that answers the owner's sign-in,
// before it replies: auth is a barrier (§3.2.2), so every frame after it
// is the Transport's, and its reply, as every frame queued before, is
// sent before the Transport's Writes. The connection is not signed in:
// what else the backend sends it from then on, with Send, Notify,
// SendServerInfo, or Broadcast, is dropped. Its read limit is a client's,
// 32 MiB. Closing the Transport closes the connection, whose end ends the
// Transport's Read with io.EOF. Swap returns the same Transport each
// time.
func (c *Conn) Swap() Transport {
	p := &swapped{c: c, frames: make(chan []byte, 64)}
	if !c.swapped.CompareAndSwap(nil, p) {
		p = c.swapped.Load()
	} else if c.readLimit != nil {
		c.readLimit(swapReadLimit)
	}
	return p
}

// deliver hands a frame the connection read to the Transport, waiting for
// it to take its frames as a client's read does.
func (p *swapped) deliver(payload []byte) {
	select {
	case p.frames <- payload:
	case <-p.c.Done():
	}
}

func (p *swapped) Read(ctx context.Context) ([]byte, error) {
	select {
	case frame := <-p.frames:
		return frame, nil
	case <-p.c.Done():
		// The frames read before the end are still the Transport's.
		select {
		case frame := <-p.frames:
			return frame, nil
		default:
			return nil, io.EOF
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (p *swapped) Write(_ context.Context, frame []byte) error {
	if !p.c.rt.SendFrame(apron.Frame(frame)) {
		return apron.ErrClosed
	}
	return nil
}

func (p *swapped) Ping(context.Context) error { return nil }

func (p *swapped) Close() error {
	p.c.Close()
	return nil
}
