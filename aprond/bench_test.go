// Benchmarks of the server's costs under conditions worth profiling: fan-out
// to one large room and to many small ones, storms of small notifications,
// history paging under writes, sign-in storms, slow consumers, and an
// extension that follows every event. They drive the server through package
// apron/server as clients do, over in-memory transports (benchTransport)
// that count what they are sent and drop it, so that what they measure is
// the server and the engine, not a network or WebSocket framing.
//
// Run them with, for example,
//
//	go test ./aprond -run '^$' -bench . -benchmem
//	go test ./aprond -run '^$' -bench 'RoomFanout/members=1000' -benchmem -cpuprofile cpu.out -memprofile mem.out
//
// Each reports allocs/op and B/op per operation, and where an operation
// fans out, frames/op and allocs per delivered frame.
package aprond

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/time/rate"

	"github.com/apron-chat/apron-server-go/apron/server"
	"github.com/apron-chat/apron-server-go/aprond/internal/presence"
	"github.com/apron-chat/apron-server-go/internal/auth/email"
	"github.com/apron-chat/apron-server-go/internal/authn"
	"github.com/apron-chat/apron-server-go/store"
)

// benchTransport is a server.Transport in memory: Read returns the frames a
// benchmark sends, and Write counts the frames the server writes, passes
// replies to the benchmark, and drops the rest.
type benchTransport struct {
	in   chan []byte
	done chan struct{}
	once sync.Once
	// replies receives the frames that answer a request (with an id), nil
	// to drop them too.
	replies chan []byte
	// counted counts the frames whose start is countPrefix, such as message
	// notifications, in a counter shared by many transports.
	counted     *atomic.Int64
	countPrefix []byte
	// stall, when closed... a stalled transport blocks every Write until
	// done, as a client that stopped reading.
	stall atomic.Bool
}

func newBenchTransport(replies bool) *benchTransport {
	t := &benchTransport{in: make(chan []byte, 16), done: make(chan struct{})}
	if replies {
		t.replies = make(chan []byte, 64)
	}
	return t
}

func (t *benchTransport) Read(ctx context.Context) ([]byte, error) {
	select {
	case frame := <-t.in:
		return frame, nil
	case <-t.done:
		return nil, io.EOF
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var (
	replyPrefix = []byte(`{"id":`)
	errorPrefix = []byte(`{"error":`)
)

func (t *benchTransport) Write(ctx context.Context, frame []byte) error {
	if t.stall.Load() {
		select {
		case <-t.done:
			return io.EOF
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if t.counted != nil && bytes.HasPrefix(frame, t.countPrefix) {
		t.counted.Add(1)
	}
	if t.replies != nil && (bytes.HasPrefix(frame, replyPrefix) || bytes.HasPrefix(frame, errorPrefix)) {
		select {
		case t.replies <- frame:
		case <-t.done:
			return io.EOF
		}
	}
	return nil
}

func (*benchTransport) Ping(context.Context) error { return nil }

func (t *benchTransport) Close() error {
	t.once.Do(func() { close(t.done) })
	return nil
}

// benchClient is one connection of a benchmark, which sends one request at
// a time and waits for its reply.
type benchClient struct {
	t        *benchTransport
	requests int
	userID   string
	token    string
}

// benchServer is a server for a benchmark, with its connections.
type benchServer struct {
	tb      testing.TB
	s       *Server
	ctx     context.Context
	clients []*benchClient
}

func newBenchServer(tb testing.TB, config Config) *benchServer {
	tb.Helper()
	if config.Logger == nil {
		// Warnings, such as of the slow consumers dropped, would break up
		// the benchmarks' lines.
		config.Logger = slog.New(slog.DiscardHandler)
	}
	s := openServer(tb, config, 30*time.Second)
	// Canceled before the server shuts down, as cleanups run last first.
	ctx, cancel := context.WithCancel(context.Background())
	tb.Cleanup(cancel)
	return &benchServer{tb: tb, s: s, ctx: ctx}
}

// sweep is the cases of a benchmark that sweeps a size: all of them, or
// with -short, as make bench-smoke runs every benchmark once in CI, the
// first, smallest, alone, so that the benchmark still builds and runs, in
// a fraction of the time. make bench runs them all.
func sweep[T any](cases ...T) []T {
	if testing.Short() {
		return cases[:1]
	}
	return cases
}

// benchWait bounds each wait of a benchmark on the server: a follower held
// up for good, such as a stalled partition never let go, fails the
// benchmark with what it waited for, rather than hanging it. go test's
// -timeout does not cover benchmarks.
const benchWait = 2 * time.Minute

// sync is Server.Sync, within benchWait.
func (bs *benchServer) sync() error {
	ctx, cancel := context.WithTimeout(bs.ctx, benchWait)
	defer cancel()
	return bs.s.Sync(ctx)
}

// settle is Server.settle, within benchWait: every follower has handled
// the log.
func (bs *benchServer) settle() error {
	ctx, cancel := context.WithTimeout(bs.ctx, benchWait)
	defer cancel()
	return bs.s.settle(ctx)
}

// connect opens a connection that is not signed in; with replies false, it
// reads none of its replies, and only counts frames.
func (bs *benchServer) connect(replies bool) *benchClient {
	t := newBenchTransport(replies)
	go bs.s.srv.ServeTransport(bs.ctx, server.OwnedFrames(t), nil, nil)
	c := &benchClient{t: t}
	bs.clients = append(bs.clients, c)
	return c
}

// guest opens a connection signed in as a new guest, who joins general.
func (bs *benchServer) guest() *benchClient {
	c := bs.connect(true)
	result := c.call(bs.tb, "auth", map[string]any{"scheme": "guest"})
	c.userID = stringField(result, "user_id")
	c.token = stringField(result, "token")
	return c
}

// member makes an account, who joins general and the rooms, and returns
// its user_id and a session token, without a connection.
func (bs *benchServer) member(n int, rooms ...string) (string, string) {
	id, token, err := bs.s.member(bs.ctx, InvitationOptions{Rooms: rooms}, fmt.Sprintf("member%d@example.com", n))
	if err != nil {
		bs.tb.Fatal(err)
	}
	return id, token
}

// unlimit lifts the limits on the clients' users' changes (actions) and
// status requests and announcements, which a benchmark of them would run
// into at a large b.N: what it measures is what each change costs at any
// b.N, not the limit, which would refuse or drop some of them.
func (bs *benchServer) unlimit(clients ...*benchClient) {
	s := bs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range clients {
		u := s.users.Get(c.userID)
		u.actions = rate.NewLimiter(rate.Inf, 1)
		u.Presence.SetRequestLimit(rate.NewLimiter(rate.Inf, 1))
		u.Presence.SetPublishLimit(rate.NewLimiter(rate.Inf, 1))
	}
}

// quietMembers makes n invisible accounts, as member makes each, but in
// one change, so that the room's entry, which lists every member, is
// stored once rather than for each, and returns their session tokens.
func (bs *benchServer) quietMembers(n int) []string {
	s := bs.s
	var tokens []string
	// At most so many invitations are outstanding at once.
	for len(tokens) < n {
		invited := make([]Invitation, min(500, n-len(tokens)))
		for i := range invited {
			var err error
			if invited[i], err = s.invite(bs.ctx, "", InvitationOptions{}); err != nil {
				bs.tb.Fatal(err)
			}
		}
		now := time.Now()
		s.mu.Lock()
		for _, inv := range invited {
			presented := s.invitations.Presented(inv.Token, now)
			id := authn.Identity{Scheme: email.Name, Subject: fmt.Sprintf("quiet%d@example.com", len(tokens))}
			u := s.enrollAccountLocked(presented, inv.Token, id, nil, authn.Proof{}, nil, now)
			u.Presence.Chosen = presence.Invisible
			s.joinDefaultRoomLocked(u)
			token, _ := s.sessions.Issue(u, "", true, now)
			tokens = append(tokens, token)
		}
		f := s.newFenceLocked()
		s.unlock()
		if err := f.Wait(bs.ctx); err != nil {
			bs.tb.Fatal(err)
		}
	}
	return tokens
}

// resume opens a connection signed in with a session token.
func (bs *benchServer) resume(token string, replies bool) *benchClient {
	c := bs.connect(true)
	result := c.call(bs.tb, "auth", map[string]any{"scheme": "token", "token": token})
	c.userID = stringField(result, "user_id")
	if !replies {
		// From now on the connection reads nothing but counts frames: a
		// recipient.
		c.t.replies = nil
	}
	return c
}

// stringField finds the first "name":"value" in a frame.
func stringField(frame []byte, name string) string {
	key := []byte(`"` + name + `":"`)
	i := bytes.Index(frame, key)
	if i < 0 {
		return ""
	}
	rest := frame[i+len(key):]
	end := bytes.IndexByte(rest, '"')
	if end < 0 {
		return ""
	}
	return string(rest[:end])
}

// send sends a request without waiting for its reply, and returns its id.
func (c *benchClient) send(method string, params any) string {
	c.requests++
	id := strconv.Itoa(c.requests)
	c.t.in <- encodeJSON(map[string]any{"id": id, "method": method, "params": params})
	return id
}

// notify sends a notification (no id).
func (c *benchClient) notify(method string, params any) {
	c.t.in <- encodeJSON(map[string]any{"method": method, "params": params})
}

// wait waits for the reply to the request id, failing on an error.
func (c *benchClient) wait(tb testing.TB, id string) []byte {
	timeout := time.NewTimer(30 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case frame := <-c.t.replies:
			if stringField(frame, "id") != id {
				continue
			}
			if bytes.HasPrefix(frame, errorPrefix) {
				tb.Fatalf("request %s: %s", id, frame)
			}
			return frame
		case <-c.t.done:
			tb.Fatalf("request %s: the connection closed", id)
		case <-timeout.C:
			tb.Fatalf("request %s: no reply", id)
		}
	}
}

func (c *benchClient) call(tb testing.TB, method string, params any) []byte {
	return c.wait(tb, c.send(method, params))
}

// waitCount waits until counter reaches want.
func waitCount(tb testing.TB, counter *atomic.Int64, want int64) {
	deadline := time.Now().Add(60 * time.Second)
	for counter.Load() < want {
		if time.Now().After(deadline) {
			tb.Fatalf("delivered %d frames of %d", counter.Load(), want)
		}
		time.Sleep(50 * time.Microsecond)
	}
}

// countFrames makes the clients count the frames that start with prefix in
// one counter.
func countFrames(prefix string, clients ...*benchClient) *atomic.Int64 {
	counter := new(atomic.Int64)
	for _, c := range clients {
		c.t.countPrefix = []byte(prefix)
		c.t.counted = counter
	}
	return counter
}

// benchStores are the stores a benchmark runs on.
func benchStores(b *testing.B, run func(b *testing.B, st store.Store)) {
	b.Run("store=memory", func(b *testing.B) { run(b, store.NewMemory()) })
	b.Run("store=sqlite", func(b *testing.B) {
		st, err := store.OpenSQLite(filepath.Join(b.TempDir(), "bench.db"))
		if err != nil {
			b.Fatal(err)
		}
		run(b, st)
	})
}

// bigRoom makes a server with a room of n members connected as recipients,
// besides a poster who has joined it too, and returns the poster and the
// recipients. The members are accounts made while nobody is connected, so
// that setting up costs O(n) rather than every join told to every member.
func bigRoom(b *testing.B, config Config, n int) (*benchServer, *benchClient, []*benchClient) {
	return room(b, config, n, false)
}

// quietRoom is bigRoom with members who are invisible, so that their
// sign-ins tell nobody of them and they are told of nobody's status: a
// room of thousands set up in O(n) frames, for what does not concern
// status.
func quietRoom(b *testing.B, config Config, n int) (*benchServer, *benchClient, []*benchClient) {
	return room(b, config, n, true)
}

func room(b *testing.B, config Config, n int, quiet bool) (*benchServer, *benchClient, []*benchClient) {
	bs := newBenchServer(b, config)
	var tokens []string
	if quiet {
		tokens = bs.quietMembers(n)
	} else {
		tokens = make([]string, n)
		for i := range n {
			_, tokens[i] = bs.member(i)
		}
	}
	_, posterToken := bs.member(n)
	recipients := make([]*benchClient, n)
	for i, token := range tokens {
		recipients[i] = bs.resume(token, false)
	}
	poster := bs.resume(posterToken, true)
	// Let the sign-ins' status announcements drain.
	if err := bs.sync(); err != nil {
		b.Fatal(err)
	}
	return bs, poster, recipients
}

// countingStore counts what a server hands its store.
type countingStore struct {
	store.Store
	batches, entries, bytes atomic.Int64
}

func (c *countingStore) Apply(ctx context.Context, batch store.Batch) error {
	c.batches.Add(1)
	c.entries.Add(int64(batchLen(batch)))
	for _, e := range batch.Entries {
		c.bytes.Add(int64(len(e.Kind) + len(e.ID) + len(e.Value)))
	}
	for _, r := range batch.Records {
		c.bytes.Add(int64(len(r.Raw)))
	}
	for _, m := range batch.Messages {
		c.bytes.Add(int64(len(m.MessageID) + len(m.Value)))
	}
	return c.Store.Apply(ctx, batch)
}

// batchLen counts the writes of a batch: entries, records, and messages.
func batchLen(batch store.Batch) int {
	return len(batch.Entries) + len(batch.Records) + len(batch.Messages)
}

// reportStore reports what the store was handed per operation since the
// counts were reset.
func (c *countingStore) report(b *testing.B) {
	b.ReportMetric(float64(c.bytes.Load())/float64(b.N), "storeB/op")
	b.ReportMetric(float64(c.batches.Load())/float64(b.N), "batches/op")
}

func (c *countingStore) reset() {
	c.batches.Store(0)
	c.entries.Store(0)
	c.bytes.Store(0)
}

// text200 is a message text of 200 bytes, as apron-hammer's flood posts.
var text200 = strings.Repeat("lorem ipsum dolor sit amet consectetur adipiscing elit sed do eiusmod tempor ", 3)[:200]

// discardStore is a store that keeps the history, which the server reads
// back, and no entry of the state.
type discardStore struct{ *store.Memory }

func (d discardStore) Apply(ctx context.Context, batch store.Batch) error {
	batch.Entries = nil
	return d.Memory.Apply(ctx, batch)
}

// batchStore is a countingStore that keeps the largest batch it applied.
type batchStore struct {
	countingStore
	max atomic.Int64
}

func (s *batchStore) Apply(ctx context.Context, batch store.Batch) error {
	if n := int64(batchLen(batch)); n > s.max.Load() {
		s.max.Store(n)
	}
	return s.countingStore.Apply(ctx, batch)
}

// longHistory is a store that holds n messages in general, made once for
// the benchmarks that open a copy of it (store.Copy).
func longHistory(b *testing.B, n int) store.Store {
	b.Helper()
	st := store.NewMemory()
	bs := newBenchServer(b, Config{Store: st, OutgoingQueue: 4096})
	poster := bs.guest()
	params := map[string]any{"body": map[string]any{"text": "a message of a long history"}}
	for done := 0; done < n; done += 100 {
		ids := make([]string, 100)
		for i := range ids {
			ids[i] = poster.send("message", params)
		}
		for _, id := range ids {
			poster.wait(b, id)
		}
	}
	if err := bs.sync(); err != nil {
		b.Fatal(err)
	}
	return st
}
