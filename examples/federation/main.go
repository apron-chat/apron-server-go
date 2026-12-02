// Command federation is a demo of trusted federation between two Apron
// servers, as aprond implements it (package aprond/federation, SERVER.md's
// "Trusted federation"). It runs two aprond servers in one process, A and
// B, each on a loopback port with its own SQLite store in a temporary
// directory, and does what their admins and people would:
//
//   - A's admin makes a room, Ops, and shares it with B: /remote invite;
//   - B's admin mirrors it with the invite: /remote connect;
//   - Carol, a guest of A's, posts in Ops; Bob, a guest of B's, replies in
//     the mirror room, mentioning her;
//
// and prints what each server shows: the rooms' and the messages'
// ext.remote, and the users' IDs on each side. Everything goes through
// client connections, as an app's would.
//
//	go run ./examples/federation
//	go run ./examples/federation --keep --a localhost:8401 --b localhost:8402
//
// With --keep, the servers stay up until interrupted, and it prints links
// that open each in an Apron app, such as apron-web, signed in as its
// admin.
package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/client"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
	"github.com/apron-chat/apron-server-go/aprond/federation"
	"github.com/apron-chat/apron-server-go/store"
)

func main() {
	log.SetFlags(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Fatalf("federation: %v", err)
	}
}

// run starts the two servers as the flags in args say, shares a room
// between them, prints what each shows to out, and, with --keep, serves
// until ctx is done.
func run(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("federation", flag.ContinueOnError)
	listenA := flags.String("a", "localhost:0", "where A listens; its address is ws://<this>/ws")
	listenB := flags.String("b", "localhost:0", "where B listens")
	linger := flags.Duration("linger", 30*time.Second, "how long B's connection to A stays open with nothing to do, before A's webhook wakes it (--remote.linger)")
	keep := flags.Bool("keep", false, "keep the servers running until interrupted, and print links to open them in an app")
	verbose := flags.Bool("v", false, "print the servers' logs")
	if err := flags.Parse(args); err != nil {
		return err
	}
	logger := slog.New(slog.DiscardHandler)
	if *verbose {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	dir, err := os.MkdirTemp("", "apron-federation-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	a, err := start("A", *listenA, filepath.Join(dir, "a"), *linger, logger)
	if err != nil {
		return err
	}
	defer a.Close()
	b, err := start("B", *listenB, filepath.Join(dir, "b"), *linger, logger)
	if err != nil {
		return err
	}
	defer b.Close()

	demo, err := share(ctx, a, b, out)
	if err != nil {
		return err
	}
	demo.Close()
	if !*keep {
		return nil
	}
	fmt.Fprintf(out, "\nServing until interrupted. Open each server signed in as its admin:\n\n")
	for _, s := range []struct {
		*server
		room string
	}{{a, demo.Ops}, {b, demo.Mirror}} {
		fmt.Fprintf(out, "  %s  https://link.apron.chat/#server=%s&room=%s&token=%s\n",
			s.Name, bridge.LinkValue(s.Address), bridge.LinkValue(s.room), bridge.LinkValue(s.Token))
	}
	fmt.Fprintf(out, "\nor as a guest at http://%s/ and http://%s/.\n", a.host, b.host)
	<-ctx.Done()
	return nil
}

// ---- The servers ----

// server is one of the demo's aprond servers.
type server struct {
	// Name is A or B; Address its --remote.self, where it listens, such as
	// ws://localhost:8401/ws; Token signs in as its admin.
	Name, Address, Token string
	App                  *aprond.Server

	host string
	http *http.Server
}

// start starts the server name, listening on listen, with its store in
// dir: aprond with trusted federation on, which is what --remote.self
// does, and an admin.
func start(name, listen, dir string, linger time.Duration, logger *slog.Logger) (*server, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, err
	}
	// The address names the server for good: its users are user@<host>
	// on the other server. With a port 0, it takes the port listened on.
	host, _, _ := net.SplitHostPort(listen)
	host = net.JoinHostPort(cmp.Or(host, "localhost"), strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
	address := "ws://" + host + "/ws"

	remote := federation.New()
	remote.Settings.Self = address
	remote.Settings.Linger = linger
	admin := &admin{}
	db, err := store.Open("sqlite:" + filepath.Join(dir, "aprond.db"))
	if err != nil {
		listener.Close()
		return nil, err
	}
	config := aprond.DefaultConfig()
	config.Title = "Server " + name
	config.Store = db
	config.UploadDir = filepath.Join(dir, "uploads")
	config.Logger = logger.With("server", name)
	config.Roles = map[string][]string{aprond.RoleAdmin: {adminUser}}
	config.Extensions = []aprond.Extension{admin, remote}
	app, err := aprond.Open(config)
	if err != nil {
		listener.Close()
		return nil, err
	}
	s := &server{Name: name, Address: address, Token: admin.token, App: app, host: host}
	s.http = &http.Server{Handler: app.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go s.http.Serve(listener)
	return s, nil
}

// Close shuts the server down.
func (s *server) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.App.Shutdown(ctx)
	_ = s.http.Shutdown(ctx)
}

// adminUser is the user_id of each server's admin.
const adminUser = "admin"

// admin is an extension that makes the account each server's admin signs
// in as, as aprond's --admin-token-file does: a bot, which Config.Roles
// makes an admin, with a service token.
type admin struct{ token string }

func (*admin) Name() string { return "demo" }

func (a *admin) Init(r *aprond.Registrar) error {
	bot, err := r.Bot(adminUser, aprond.BotOptions{Name: "Admin"})
	if err != nil {
		return err
	}
	token, err := bot.IssueToken(r.Context(), aprond.ServiceTokenOptions{Name: "the federation demo"})
	a.token = token.Token
	return err
}

// ---- The demo ----

// demo is the room shared, and the people's connections.
type demo struct {
	// Ops is A's room, and Mirror B's mirror room of it.
	Ops, Mirror string
	// The admins and people, each signed in to their own server.
	AdminA, AdminB, Carol, Bob *person
}

// Close closes the connections.
func (d *demo) Close() {
	for _, p := range []*person{d.AdminA, d.AdminB, d.Carol, d.Bob} {
		if p != nil {
			p.Close()
		}
	}
}

// share shares a room of A's with B, has a person on each side post, and
// prints what each server shows to out.
func share(ctx context.Context, a, b *server, out io.Writer) (*demo, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	d := &demo{}
	fail := func(err error) (*demo, error) {
		d.Close()
		return nil, err
	}
	fmt.Fprintf(out, "A is %s\nB is %s\n\n", a.Address, b.Address)
	var err error
	auth := func(token string) apron.AuthParams { return apron.AuthParams{Scheme: "token", Token: token} }
	if d.AdminA, err = signIn(ctx, a, auth(a.Token)); err != nil {
		return fail(err)
	}
	if d.AdminB, err = signIn(ctx, b, auth(b.Token)); err != nil {
		return fail(err)
	}

	// A's admin makes Ops, and shares it with B. The invite is a link
	// that carries a token of A's link account for B, link-<B's host>.
	var made apron.RoomSetResult
	if err := d.AdminA.call(ctx, "room_set", map[string]any{"title": "Ops", "description": "Where ops happen"}, &made); err != nil {
		return fail(err)
	}
	d.Ops = made.RoomID
	notice, err := d.AdminA.command(ctx, d.Ops, "/remote invite "+b.Address)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "A's admin, in Ops: /remote invite %s\n%s\n\n", b.Address, indent(notice))
	invite := regexp.MustCompile("`(https://link\\.apron\\.chat/#[^`]+)`").FindStringSubmatch(notice)
	if invite == nil {
		return fail(fmt.Errorf("no invite in %q", notice))
	}

	// B's admin connects it, in any room: B signs in to A as the link,
	// and makes the mirror room.
	notice, err = d.AdminB.command(ctx, "", "/remote connect "+invite[1])
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "B's admin: /remote connect <the invite>\n%s\n\n", indent(notice))
	mirror := regexp.MustCompile("room `([^`]+)`").FindStringSubmatch(notice)
	if mirror == nil {
		return fail(fmt.Errorf("no mirror room in %q", notice))
	}
	d.Mirror = mirror[1]

	// Carol, a guest of A's, joins Ops and posts.
	if d.Carol, err = signIn(ctx, a, apron.AuthParams{Scheme: "guest", Name: "Carol", UserID: "carol"}); err != nil {
		return fail(err)
	}
	if err := d.Carol.RoomJoin(ctx, apron.RoomJoinParams{RoomID: d.Ops}); err != nil {
		return fail(err)
	}
	posted, err := d.Carol.Post(ctx, apron.MessageParams{RoomID: d.Ops, Body: apron.Body{Text: "The deploy is out."}})
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "Carol, on A, in Ops: The deploy is out.\n")

	// Bob, a guest of B's, joins the mirror room, which B passes on to A,
	// and waits for Carol's message, which B copies as A's records
	// arrive.
	if d.Bob, err = signIn(ctx, b, apron.AuthParams{Scheme: "guest", Name: "Bob", UserID: "bob"}); err != nil {
		return fail(err)
	}
	if err := d.Bob.RoomJoin(ctx, apron.RoomJoinParams{RoomID: d.Mirror}); err != nil {
		return fail(err)
	}
	copied, err := d.Bob.await(ctx, d.Mirror, func(m apron.Message) bool {
		remote, _ := m.Ext.Remote()
		return remote.MessageID == posted.MessageID.String()
	})
	if err != nil {
		return fail(fmt.Errorf("the copy of Carol's message on B: %w", err))
	}

	// Bob replies, mentioning her by her ID on B. B takes his message
	// over, sends it to A as the link, as bob, and answers him with the
	// copy that A's record of it becomes.
	text := "Thanks @" + copied.From.UserID + ", it looks good here."
	if _, err := d.Bob.Post(ctx, apron.MessageParams{
		RoomID: d.Mirror, ReplyTo: apron.MessageRef{MessageID: copied.MessageID},
		Body: apron.Body{Text: text, Mentions: []string{copied.From.UserID}},
	}); err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "Bob, on B, in the mirror room, replying: %s\n", text)

	// Both rooms now hold both messages, as each server's users see them.
	if _, err := d.Carol.await(ctx, d.Ops, func(m apron.Message) bool { return strings.HasPrefix(m.Body.Text, "Thanks") }); err != nil {
		return fail(fmt.Errorf("the record of Bob's message on A: %w", err))
	}
	for _, side := range []struct {
		s     *server
		p     *person
		room  string
		other *server
	}{{a, d.Carol, d.Ops, b}, {b, d.Bob, d.Mirror, a}} {
		room, err := side.p.room(ctx, side.room)
		if err != nil {
			return fail(err)
		}
		messages, err := side.p.messages(ctx, side.room)
		if err != nil {
			return fail(err)
		}
		// A room's ext.remote may have links alone, which Remote does not
		// take for an origin.
		remote, ok := room.Ext.Remote()
		if !ok {
			remote.Links = room.Ext.RemoteLinks()
		}
		fmt.Fprintf(out, "\nOn %s, room %s (%q), as %s sees it:\n", side.s.Name, room.RoomID, room.Title, side.p.UserID())
		fmt.Fprintf(out, "  ext.remote %s: %s\n", jsonOf(remote), sharedLabel(remote))
		for _, m := range messages {
			fmt.Fprintf(out, "  %-24s %s\n", m.From.UserID, m.Body.Text)
			if remote, ok := m.Ext.Remote(); ok {
				fmt.Fprintf(out, "  %-24s ext.remote %s\n", "", jsonOf(remote))
			}
		}
	}
	return d, nil
}

// sharedLabel is how a client labels a room by its ext.remote: a room
// another server hosts names its server, and one shared with other
// servers, or networks, their hosts.
func sharedLabel(remote apron.Remote) string {
	switch {
	case remote.Server != "":
		return "Shared remote · hosted by " + hostOf(remote.Server)
	case len(remote.Links) > 0:
		var hosts []string
		for _, link := range remote.Links {
			hosts = append(hosts, hostOf(link))
		}
		return "Shared host · with " + strings.Join(hosts, ", ")
	}
	return "not shared"
}

// hostOf is the host and port of an address.
func hostOf(address string) string {
	_, rest, _ := strings.Cut(address, "://")
	host, _, _ := strings.Cut(rest, "/")
	return host
}

// jsonOf is v as JSON.
func jsonOf(v any) string {
	encoded, err := json.Marshal(v)
	if err != nil {
		return err.Error()
	}
	return string(encoded)
}

// indent indents each line of text.
func indent(text string) string {
	return strings.ReplaceAll("  > "+strings.ReplaceAll(text, "\n", "\n  > "), "> \n", ">\n")
}

// ---- People ----

// person is a client connection to one of the servers, signed in, which
// keeps the notices its commands get.
type person struct {
	*client.Conn

	mu      sync.Mutex
	notices []string
}

// signIn connects to s and signs in with auth.
func signIn(ctx context.Context, s *server, auth apron.AuthParams) (*person, error) {
	auth.Agent = "federation-demo"
	p := &person{}
	conn, err := client.Dial(ctx, s.Address, auth, client.OnFrame(p.frame))
	if err != nil {
		return nil, fmt.Errorf("signing in to %s: %w", s.Name, err)
	}
	p.Conn = conn
	return p, nil
}

// frame keeps the text of each notice that comes, a message from
// ~private.
func (p *person) frame(f apron.Frame) {
	var frame struct {
		Method string        `json:"method"`
		Params apron.Message `json:"params"`
	}
	if json.Unmarshal(f, &frame) != nil || frame.Method != "message" || frame.Params.From.UserID != apron.PrivateIdentity.UserID {
		return
	}
	p.mu.Lock()
	p.notices = append(p.notices, frame.Params.Body.Text)
	p.mu.Unlock()
}

// command runs a command line in a room, and returns the notices it sent,
// which arrive before its result: CallOrdered returns once OnFrame has
// had them.
func (p *person) command(ctx context.Context, roomID, line string) (string, error) {
	p.mu.Lock()
	p.notices = nil
	p.mu.Unlock()
	if _, err := p.CallOrdered(ctx, "", "command", apron.CommandParams{RoomID: roomID, Body: apron.Body{Text: line}}); err != nil {
		return "", fmt.Errorf("%s: %w", line, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.notices, "\n"), nil
}

// call sends a request, and decodes its result into result.
func (p *person) call(ctx context.Context, method string, params, result any) error {
	raw, err := p.Call(ctx, method, params)
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return json.Unmarshal(raw, result)
}

// room is the room record of roomID, as the person sees it.
func (p *person) room(ctx context.Context, roomID string) (apron.RoomView, error) {
	listed, err := p.RoomList(ctx, apron.RoomListParams{RoomID: roomID})
	if err != nil {
		return apron.RoomView{}, err
	}
	if rooms := slices.Concat(listed.Joined, listed.NotJoined); len(rooms) > 0 {
		return rooms[0], nil
	}
	return apron.RoomView{}, fmt.Errorf("no room %s", roomID)
}

// messages are the room's messages, the latest snapshot of each, oldest
// first.
func (p *person) messages(ctx context.Context, roomID string) ([]apron.Message, error) {
	page, err := p.History(ctx, apron.HistoryParams{RoomID: roomID, Limit: 100})
	if err != nil {
		return nil, err
	}
	var list []apron.Message
	for _, m := range page.Messages {
		if i := slices.IndexFunc(list, func(seen apron.Message) bool { return seen.MessageID == m.MessageID }); i >= 0 {
			list[i] = m
		} else {
			list = append(list, m)
		}
	}
	slices.SortFunc(list, func(x, y apron.Message) int { return cmp.Compare(x.MessageID, y.MessageID) })
	return list, nil
}

// await waits for a message of the room that match is true of, reading
// its history again until there is one, or ctx is done.
func (p *person) await(ctx context.Context, roomID string, match func(apron.Message) bool) (apron.Message, error) {
	for {
		messages, err := p.messages(ctx, roomID)
		if err != nil {
			return apron.Message{}, err
		}
		if i := slices.IndexFunc(messages, match); i >= 0 {
			return messages[i], nil
		}
		select {
		case <-ctx.Done():
			return apron.Message{}, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
