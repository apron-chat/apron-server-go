// Command irc-bridge is an Apron server whose room is bridged to an IRC
// channel, both ways, as a link to the IRC network (aprond.Link): each
// nick that speaks in the channel posts here as a remote user of the
// network, such as alice@irc.libera.chat:6697, whose messages, like the
// rest of what the bridge posts, carry ext.remote with the network's
// address and the channel, which only the server writes (SERVER.md,
// "Bridging a network"); messages people post here are sent to the
// channel, unless they came from it, as ext.remote.server says. The
// bridge keeps the log_id of the last message it relayed, so it relays
// what was posted while it was down once it is back.
//
// Someone here who is also on IRC claims their nick with /irc claim
// <nick>, which gives them a code to say in the channel as that nick:
// once the bridge sees it, the nick is theirs, and the server asks them
// to let the bridge's link act as them (/delegate), so that what they
// say on IRC shows here as theirs, a copy of the IRC message, not as the
// nick's remote user. The operator lets the bridge ask with --delegation
// irc-bridge. The code is the simplest proof that they speak as the
// nick; a real bridge would ask the network instead, such as NickServ for
// the account the nick is identified to (WHOIS 330), or IRCv3's
// account-tag (bridge.Claims.Confirm). /irc unclaim <nick> gives the nick
// back to its remote user, and their last nick's unclaim revokes the
// link's grant; their own /undelegate does too.
//
//	go run ./examples/irc-bridge --irc-bridge.server irc.libera.chat:6697 \
//	  --irc-bridge.channel '#my-project' --irc-bridge.nick apron-bridge \
//	  --delegation irc-bridge
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/bridge"
)

func main() { aproncmd.Main(&Bridge{}) }

// Bridge relays between a room and an IRC channel.
type Bridge struct {
	Settings struct {
		Server    string `long:"server" description:"The IRC server, as host:port"`
		Plaintext bool   `long:"plaintext" description:"Connect without TLS"`
		Nick      string `long:"nick" default:"apron-bridge" description:"The bridge's nick"`
		Channel   string `long:"channel" description:"The IRC channel, such as #my-project"`
		Room      string `long:"room" default:"general" description:"The Apron room bridged to the channel"`
	}
	host   *aprond.Host
	link   *aprond.Link
	claims *bridge.Claims

	mu   sync.Mutex
	conn *ircConn // nil while disconnected
	// joined are the remote users that joined the room, by user_id.
	joined map[string]bool
}

func (*Bridge) Name() string { return "irc-bridge" }
func (b *Bridge) Flags() any { return &b.Settings }

func (b *Bridge) Init(r *aprond.Registrar) error {
	if b.Settings.Server == "" || !strings.HasPrefix(b.Settings.Channel, "#") {
		return errors.New("set --irc-bridge.server and --irc-bridge.channel")
	}
	// The network's address, which its remote users' user_ids end with,
	// and ext.remote.server names.
	scheme := "ircs://"
	if b.Settings.Plaintext {
		scheme = "irc://"
	}
	link, err := r.Remote(scheme + b.Settings.Server)
	if err != nil {
		return err
	}
	b.host, b.link, b.claims = r.Host, link, bridge.New(r.Host, link)
	b.joined = make(map[string]bool)
	r.Command(aprond.Command{
		Name: "irc", Group: aprond.GroupMember,
		// Only people's accounts claim nicks.
		Available: func(u aprond.User, _ aprond.Room) bool { return u.Account && u.Owner == "" },
		Forms: []aprond.Form{
			{Name: "irc claim", Usage: "/irc claim <nick>", Help: "prove that <nick> is you, to have what you say on IRC posted as you, here", Run: b.claim},
			{Name: "irc unclaim", Usage: "/irc unclaim <nick>", Help: "post what <nick> says on IRC as its remote user again", Run: b.unclaim},
		},
	})
	// Follow keeps the bridge's place in the log, so what was posted while
	// the bridge was down is relayed once it is back.
	r.Follow(b.outbound)
	r.Go(b.connectLoop)
	return nil
}

// claim gives the code to say on IRC as the nick, which proves it is the
// person's; only then does the server ask them to let the bridge act as
// them.
func (b *Bridge) claim(_ context.Context, call *aprond.CommandCall) (map[string]any, error) {
	nick := call.Args
	if nick == "" || strings.ContainsAny(nick, " !@") {
		return nil, call.UsageError("")
	}
	code := b.claims.Start(call.User.ID, call.Room.ID, remoteID(nick))
	call.Notice("To prove that **" + nick + "** is you, say `!apron " + code + "` in " + b.Settings.Channel +
		" as " + nick + " within ten minutes. The server then asks you to let the bridge post what you say there as you.")
	return nil, nil
}

// unclaim gives a nick the person claimed back to its remote user, and
// revokes the link's grant once they claim no nick.
func (b *Bridge) unclaim(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	err := b.claims.Release(ctx, remoteID(call.Args), call.User.ID)
	if errors.Is(err, bridge.ErrNotClaimed) {
		return nil, aprond.InvalidParams("You have not claimed " + call.Args)
	}
	return nil, err
}

// outbound sends a message posted in the room to the channel, unless it
// came from IRC: what the bridge's link posts carries ext.remote with the
// network's address, which no one else can write. While the bridge is
// disconnected it fails, and Follow sends the event again later.
func (b *Bridge) outbound(_ context.Context, e aprond.Event) error {
	m, ok := aprond.DecodeMessage(e)
	if !ok || m.PrevLogID != 0 || m.Deleted || m.RoomID != b.Settings.Room || strings.HasPrefix(m.From.UserID, "~") {
		return nil
	}
	if remote, ok := m.Ext.Remote(); ok && remote.Server == b.link.Address() {
		return nil
	}
	b.mu.Lock()
	conn := b.conn
	b.mu.Unlock()
	if conn == nil {
		return errors.New("not connected to IRC")
	}
	name := m.From.Name
	if name == "" {
		name = m.From.UserID
	}
	for line := range strings.SplitSeq(strings.TrimSpace(m.Body.Text), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if err := conn.send("PRIVMSG", b.Settings.Channel, truncate("<"+name+"> "+line, 400)); err != nil {
				return err
			}
		}
	}
	return nil
}

// inbound posts what nick said in the channel, a copy of the IRC message
// from the channel: as the person who claimed the nick, while they let
// the link act as them, or else as the nick's remote user.
func (b *Bridge) inbound(ctx context.Context, nick, text string) error {
	actor, person, err := b.claims.Actor(ctx, remoteID(nick), aprond.RemoteUserOptions{Name: nick})
	if err != nil {
		return err
	}
	if !person {
		if err := b.join(ctx, actor); err != nil {
			return err
		}
	}
	// IRC has no message IDs, but IRCv3's msgid tag: a bridge that asks
	// for it names it as MessageID.
	_, err = actor.Post(ctx, b.Settings.Room, text, aprond.WithRemote(apron.Remote{RoomID: b.Settings.Channel}))
	return err
}

// join joins a nick's remote user to the room the first time it speaks,
// so that it is listed among its members.
func (b *Bridge) join(ctx context.Context, remote *aprond.Actor) error {
	b.mu.Lock()
	joined := b.joined[remote.UserID()]
	b.mu.Unlock()
	if joined {
		return nil
	}
	if err := remote.Join(ctx, b.Settings.Room); err != nil {
		return err
	}
	b.mu.Lock()
	b.joined[remote.UserID()] = true
	b.mu.Unlock()
	return nil
}

// remoteID is a nick as a remote user's ID: lowercased, as IRC tells
// nicks apart ignoring case, with each character a remote user's ID has
// not (aprond.Link.User), such as IRC's [ ] \ ` ^ { | }, as _, and a
// leading - too. Two nicks that differ only in those are one user here.
func remoteID(nick string) string {
	id := []byte(strings.ToLower(nick))
	id = id[:min(len(id), 64)]
	for i, c := range id {
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '_' || (c == '-' || c == '.') && i > 0) {
			id[i] = '_'
		}
	}
	return string(id)
}

// prove proves the claim of nick whose code text says, and reports
// whether text was one, which is not relayed.
func (b *Bridge) prove(ctx context.Context, nick, text string) bool {
	code, ok := strings.CutPrefix(text, "!apron ")
	if !ok {
		return false
	}
	if _, _, err := b.claims.Prove(ctx, remoteID(nick), code); err != nil {
		b.host.Logger().Warn("asking to act as the person who proved a nick", "nick", nick, "error", err)
	}
	return true
}

// connectLoop keeps a connection to IRC, waiting longer after each failure.
func (b *Bridge) connectLoop(ctx context.Context) {
	for delay := time.Second; ctx.Err() == nil; delay = min(2*delay, 5*time.Minute) {
		err := b.session(ctx)
		b.host.Logger().Warn("IRC connection ended", "error", err, "retry_in", delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
		}
	}
}

// session connects, joins the channel, and posts what the channel says
// until the connection fails.
func (b *Bridge) session(ctx context.Context) error {
	dialer := &net.Dialer{Timeout: 30 * time.Second}
	var raw net.Conn
	var err error
	if b.Settings.Plaintext {
		raw, err = dialer.DialContext(ctx, "tcp", b.Settings.Server)
	} else {
		raw, err = (&tls.Dialer{NetDialer: dialer}).DialContext(ctx, "tcp", b.Settings.Server)
	}
	if err != nil {
		return err
	}
	conn := &ircConn{conn: raw}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	defer raw.Close()
	defer func() {
		b.mu.Lock()
		b.conn = nil
		b.mu.Unlock()
	}()

	nick := b.Settings.Nick
	conn.send("NICK", nick)
	conn.send("USER", nick, "0", "*", "Apron bridge")
	lines := bufio.NewScanner(raw)
	for lines.Scan() {
		prefix, command, params := parseLine(lines.Text())
		switch command {
		case "PING":
			conn.send("PONG", params...)
		case "433": // the nick is taken
			nick += "_"
			conn.send("NICK", nick)
		case "001": // welcome: registered
			conn.send("JOIN", b.Settings.Channel)
		case "JOIN":
			if strings.EqualFold(nickOf(prefix), nick) {
				b.mu.Lock()
				b.conn = conn
				b.mu.Unlock()
				b.host.Logger().Info("bridging", "channel", b.Settings.Channel, "room", b.Settings.Room)
			}
		case "PRIVMSG":
			if len(params) == 2 && strings.EqualFold(params[0], b.Settings.Channel) {
				from, text := nickOf(prefix), params[1]
				if b.prove(ctx, from, text) {
					continue
				}
				if action, ok := strings.CutPrefix(text, "\x01ACTION "); ok {
					text = "_" + strings.TrimSuffix(action, "\x01") + "_"
				}
				if err := b.inbound(ctx, from, text); err != nil {
					b.host.Logger().Error("posting from IRC", "nick", from, "error", err)
				}
			}
		}
	}
	return lines.Err()
}

// ircConn writes IRC lines, one at a time.
type ircConn struct {
	mu   sync.Mutex
	conn net.Conn
}

func (c *ircConn) send(command string, params ...string) error {
	line := command
	for i, param := range params {
		param = strings.NewReplacer("\r", " ", "\n", " ").Replace(param)
		if i == len(params)-1 && (param == "" || strings.ContainsAny(param, " :") || param[0] == ':') {
			param = ":" + param
		}
		line += " " + param
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, err := c.conn.Write([]byte(line + "\r\n"))
	return err
}

// parseLine splits an IRC line into its prefix, command, and params, the
// trailing one included.
func parseLine(line string) (prefix, command string, params []string) {
	if rest, ok := strings.CutPrefix(line, ":"); ok {
		prefix, line, _ = strings.Cut(rest, " ")
	}
	line, trailing, hasTrailing := strings.Cut(line, " :")
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return prefix, "", nil
	}
	command, params = fields[0], fields[1:]
	if hasTrailing {
		params = append(params, trailing)
	}
	return prefix, command, params
}

func nickOf(prefix string) string {
	nick, _, _ := strings.Cut(prefix, "!")
	return nick
}

// truncate cuts text to at most n bytes, at a rune boundary.
func truncate(text string, n int) string {
	if len(text) <= n {
		return text
	}
	for n > 0 && !isRuneStart(text[n]) {
		n--
	}
	return text[:n] + "…"
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
