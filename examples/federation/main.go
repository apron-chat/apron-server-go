// Command federation is a demo of trusted federation between two Apron
// servers, as aprond implements it (package aprond/federation, SERVER.md's
// "Trusted federation"). It runs two aprond servers in one process, A and
// B, each on a loopback port with its own SQLite store in a temporary
// directory, and does what their admins and people would:
//
//   - A's admin makes a room, Ops, and shares it with B: /remote invite;
//   - B's admin mirrors it with the invite: /remote connect;
//   - Carol, who signs in to A with email, posts in Ops; Bob, who signs in
//     to B with email, replies in the mirror room, mentioning her;
//
// and prints what each server shows: the rooms' and the messages'
// ext.remote, and the users' IDs on each side, in mentions too, while
// the text stays as its author wrote it. Everything goes through
// client connections, as an app's would.
//
//	go run ./examples/federation
//	go run ./examples/federation --keep --a localhost:8401 --b localhost:8402
//
// With --keep, the servers stay up until interrupted, and it prints links
// that open each in an Apron app, such as apron-web, signed in as its
// admin, and the codes of email sign-ins, such as Carol's and Bob's in an
// app.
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
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
	"github.com/apron-chat/apron-server-go/aprond/ext"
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
	fmt.Fprintf(out, "\nor at http://%s/ and http://%s/, as a guest, or with email, such as %s on A or %s on B,\nwhose codes are printed here:\n\n", a.host, b.host, carolEmail, bobEmail)
	a.mail.print(out)
	b.mail.print(out)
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
	// Remote is its trusted federation, the extension remote.
	Remote *federation.Federation

	host string
	http *http.Server
	mail *mailbox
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
	// Email sign-in, whose codes the demo's sign-ins get from the mailbox.
	mail := &mailbox{name: name, logger: config.Logger, waiting: make(map[string]chan string)}
	config.EmailSender = mail
	// aprond's defaults, with this federation in place of theirs.
	config.Extensions = append(ext.DefaultsWithout(federation.Name), remote)
	// An account, admin, which Token signs in as, as aprond's
	// --admin-token-file makes it.
	admin := &aproncmd.AdminToken{}
	admin.AddTo(&config)
	app, err := aprond.Open(config)
	if err != nil {
		listener.Close()
		return nil, err
	}
	s := &server{Name: name, Address: address, Token: admin.Token, App: app, Remote: remote, host: host, mail: mail}
	s.http = &http.Server{Handler: app.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go s.http.Serve(listener)
	return s, nil
}

// mailbox is a server's EmailSender: it hands the code of each sign-in
// email to the demo's sign-in that waits for it, and logs the others, or,
// once print is called, prints them, for a person signing in in an app.
type mailbox struct {
	name   string
	logger *slog.Logger

	mu      sync.Mutex
	waiting map[string]chan string
	out     io.Writer
}

func (m *mailbox) SendSignInCode(_ context.Context, message aprond.SignInEmail) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if code, ok := m.waiting[message.To]; ok {
		delete(m.waiting, message.To)
		code <- message.Code
		return nil
	}
	if m.out != nil {
		fmt.Fprintf(m.out, "  %s emails %s: %s\n", m.name, message.To, message.Code)
		return nil
	}
	m.logger.Info("email sign-in code", "to", message.To, "code", message.Code)
	return nil
}

// expect returns the code of the next email to address.
func (m *mailbox) expect(address string) <-chan string {
	code := make(chan string, 1)
	m.mu.Lock()
	m.waiting[address] = code
	m.mu.Unlock()
	return code
}

// print prints the codes of the emails that no sign-in of the demo's
// waits for to out from now on.
func (m *mailbox) print(out io.Writer) {
	m.mu.Lock()
	m.out = out
	m.mu.Unlock()
}

// Close shuts the server down.
func (s *server) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = s.App.Shutdown(ctx)
	_ = s.http.Shutdown(ctx)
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

	// Carol signs in to A with email, which makes her account, carol, and
	// joins Ops and posts.
	if d.Carol, err = signIn(ctx, a, apron.AuthParams{Email: carolEmail, Name: "Carol", UserID: "carol"}); err != nil {
		return fail(err)
	}
	if err := d.Carol.RoomJoin(ctx, apron.RoomJoinParams{RoomID: d.Ops}); err != nil {
		return fail(err)
	}
	posted, err := d.Carol.Post(ctx, apron.MessageParams{RoomID: d.Ops, Body: apron.Body{Text: "The deploy is out."}})
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(out, "Carol, signed in to A with email (%s), in Ops: The deploy is out.\n", carolEmail)

	// Bob signs in to B with email, joins the mirror room, which B passes
	// on to A, and waits for Carol's message, which B copies as A's
	// records arrive.
	if d.Bob, err = signIn(ctx, b, apron.AuthParams{Email: bobEmail, Name: "Bob", UserID: "bob"}); err != nil {
		return fail(err)
	}
	if err := d.Bob.RoomJoin(ctx, apron.RoomJoinParams{RoomID: d.Mirror}); err != nil {
		return fail(err)
	}
	copied, err := d.Bob.await(ctx, d.Mirror, func(m apron.Message) bool {
		origin, _ := remote.Of(m.Ext)
		return origin.MessageID == posted.MessageID.String()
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
	fmt.Fprintf(out, "Bob, signed in to B with email (%s), in the mirror room, replying: %s\n", bobEmail, text)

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
		roomRemote, _ := remote.Of(room.Ext)
		fmt.Fprintf(out, "\nOn %s, room %s (%q), as %s sees it:\n", side.s.Name, room.RoomID, room.Title, side.p.UserID())
		fmt.Fprintf(out, "  ext.remote %s: %s\n", jsonOf(roomRemote), sharedLabel(roomRemote))
		for _, m := range messages {
			fmt.Fprintf(out, "  %-24s %s\n", m.From.UserID, m.Body.Text)
			if len(m.Body.Mentions) > 0 {
				fmt.Fprintf(out, "  %-24s mentions %s\n", "", jsonOf(m.Body.Mentions))
			}
			if origin, ok := remote.Of(m.Ext); ok {
				fmt.Fprintf(out, "  %-24s ext.remote %s\n", "", jsonOf(origin))
			}
		}
	}

	// What each server shares and mirrors, and whether B is connected.
	fmt.Fprintln(out)
	for _, admin := range []struct {
		name string
		p    *person
	}{{"A", d.AdminA}, {"B", d.AdminB}} {
		notice, err := admin.p.command(ctx, "", "/remote list")
		if err != nil {
			return fail(err)
		}
		fmt.Fprintf(out, "%s's admin: /remote list\n%s\n", admin.name, indent(notice))
	}
	return d, nil
}

// sharedLabel is how a client labels a room by its ext.remote, in the
// recipe's suggested wording: a room another server hosts names its
// server, and one shared with other servers, or networks, their hosts.
func sharedLabel(r remote.Ext) string {
	var hosts []string
	for _, link := range r.Links {
		hosts = append(hosts, remote.DisplayHost(link))
	}
	switch {
	case r.Server != "" && len(hosts) > 0:
		return "Shared remote · hosted by " + remote.DisplayHost(r.Server) + ", also with " + strings.Join(hosts, ", ")
	case r.Server != "":
		return "Shared remote · hosted by " + remote.DisplayHost(r.Server)
	case len(hosts) > 0:
		return "Shared host · with " + strings.Join(hosts, ", ")
	}
	return "not shared"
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

// The addresses Carol and Bob sign in with.
const (
	carolEmail = "carol@example.com"
	bobEmail   = "bob@example.com"
)

// signIn connects to s and signs in with auth, or, with auth.Email, with
// email (§4.11), with the code s emails, which makes an account the first
// time, with auth's user_id and name.
func signIn(ctx context.Context, s *server, auth apron.AuthParams) (*person, error) {
	auth.Agent = "federation-demo"
	p := &person{}
	conn, err := client.Connect(ctx, s.Address, client.OnFrame(p.frame))
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", s.Name, err)
	}
	var result apron.AuthResult
	if auth.Email != "" {
		mailed := s.mail.expect(auth.Email)
		result, err = conn.AuthEmail(ctx, auth, func(ctx context.Context) (string, error) {
			select {
			case code := <-mailed:
				return code, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		})
	} else {
		result, err = conn.Auth(ctx, auth)
	}
	if err == nil && result.You.UserID == "" {
		err = errors.New("it signed nobody in")
	}
	if err != nil {
		conn.Close()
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
