package server

import (
	"context"
	"encoding/json/jsontext"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// What this package's external tests (package server_test) use that its API
// leaves out.

// Conns returns the open connections, Local ones included.
func (s *Server) Conns() []*Conn { return s.openConns() }

// EncodeRaw renders a notification frame of any method and params.
func EncodeRaw(method string, params any) (apron.Frame, error) {
	return core.Marshal(map[string]any{"method": method, "params": params})
}

// NotifyRaw queues a notification of any method and params.
func (c *Conn) NotifyRaw(method string, params any) bool {
	frame, err := EncodeRaw(method, params)
	return err == nil && c.Send(frame)
}

// Resend sends the connection's request number n again, acting as the
// user as, if not "", as a client resends a request with its id (§1.2).
func (l *Local) Resend(ctx context.Context, n uint64, as, method string, params any) (jsontext.Value, error) {
	return l.callNumbered(ctx, n, as, method, params)
}

// SharePrefix makes the ids of l's requests those of other's, as two
// connections of one client resending a request with its id would.
func (l *Local) SharePrefix(other *Local) { l.prefix = other.prefix }

// SetLinkRetry sets the waits between a link's connections that DialLink
// opens, until the test ends.
func SetLinkRetry(t interface{ Cleanup(func()) }, first time.Duration) {
	saved := [...]time.Duration{linkRetryFirst, linkRetryMax, linkRetryReset}
	linkRetryFirst, linkRetryMax = first, 4*first
	t.Cleanup(func() { linkRetryFirst, linkRetryMax, linkRetryReset = saved[0], saved[1], saved[2] })
}
