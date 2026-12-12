package server

import (
	"bufio"
	"context"
	"io"
	"slices"
	"sync"

	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// Transport carries whole frames both ways (§1): a WebSocket, a line of
// newline-delimited JSON on a byte stream, or anything else.
type Transport interface {
	// Read returns the next frame from the client. The Server reads a copy
	// of it, so Read may reuse its buffer, as a bufio.Scanner does, unless
	// the Transport is one OwnedFrames returns.
	Read(ctx context.Context) ([]byte, error)
	// Write sends one frame to the client.
	Write(ctx context.Context, frame []byte) error
	// Ping checks that the client is still there; a transport that cannot
	// tell returns nil.
	Ping(ctx context.Context) error
	// Close ends the transport at once.
	Close() error
}

// OwnedFrames returns t as a Transport whose frames the Server keeps as Read
// returns them, rather than a copy: for one whose Read returns a slice of
// its own for each frame, and never changes it after. A request's params,
// as a handler reads them (Request.Fields), are then parts of the frame.
// The Server's own transports, its WebSocket, LineTransport, and Local
// connections, are such.
func OwnedFrames(t Transport) Transport { return ownedFrames{t} }

// ownedFrames is a Transport whose frames the Server keeps (OwnedFrames).
type ownedFrames struct{ Transport }

// CloseStatus closes a transport that can with a status
// (core.StatusCloser), as a WebSocket can; any other the connection closes
// as it stops.
func (t ownedFrames) CloseStatus(code int, reason string) error {
	if closer, ok := t.Transport.(core.StatusCloser); ok {
		return closer.CloseStatus(code, reason)
	}
	return nil
}

// LineTransport carries newline-delimited JSON frames on a byte stream, such
// as a TCP connection, a pipe, or stdin and stdout (§1).
func LineTransport(rw io.ReadWriteCloser, maxFrame int) Transport {
	scanner := bufio.NewScanner(rw)
	// The scanner's limit is the larger of maxFrame and the buffer's
	// capacity.
	scanner.Buffer(make([]byte, 0, min(4096, maxFrame)), maxFrame)
	// Each frame is a copy of the scanner's line.
	return OwnedFrames(&lineTransport{rw: rw, lines: scanner})
}

type lineTransport struct {
	rw    io.ReadWriteCloser
	lines *bufio.Scanner
	mu    sync.Mutex
}

func (t *lineTransport) Read(context.Context) ([]byte, error) {
	for t.lines.Scan() {
		if line := t.lines.Bytes(); len(line) > 0 {
			return slices.Clone(line), nil
		}
	}
	if err := t.lines.Err(); err != nil {
		return nil, err
	}
	return nil, io.EOF
}

func (t *lineTransport) Write(_ context.Context, frame []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, err := t.rw.Write(append(slices.Clip(frame), '\n'))
	return err
}

func (t *lineTransport) Ping(context.Context) error { return nil }
func (t *lineTransport) Close() error               { return t.rw.Close() }
