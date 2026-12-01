// Command irc-bridge is an Apron server whose room is bridged to an IRC
// channel, both ways. Each nick that speaks in the channel posts here as a
// ghost of its own (aprond.Host.Ghost), the user irc-bridge:<nick>, with
// the channel and the nick in the message's ext under irc-bridge
// (PROTOCOL.md §4.13); messages people post here are sent to the channel.
// The bridge keeps the log_id of the last message it relayed, so it relays
// what was posted while it was down once it is back.
//
// Someone here who is also on IRC claims their nick with /irc claim
// <nick>, which lets the bridge post as their account (double puppeting,
// aprond.Host.DoublePuppet), so that what they say on IRC shows here as
// theirs, not a ghost's. The operator lets the bridge do that with
// --double-puppet irc-bridge, and each person with the command, which
// gives them a code to say in the channel as that nick: once the bridge
// sees it, the nick is theirs. The code is the simplest proof that they
// speak as the nick; a real bridge would ask the network instead, such as
// NickServ for the account the nick is identified to (WHOIS 330, or the
// account-tag of IRCv3). /irc unclaim <nick> gives it back to its ghost,
// and their last nick's unclaim revokes the bridge's double puppet; so
// does the account's own account.double_puppet_revoke.
//
//	go run ./examples/irc-bridge --irc-bridge.server irc.libera.chat:6697 \
//	  --irc-bridge.channel '#my-project' --irc-bridge.nick apron-bridge \
//	  --double-puppet irc-bridge
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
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
	host *aprond.Host

	mu   sync.Mutex
	conn *ircConn // nil while disconnected
	// joined are the ghosts that joined the room, by user_id, and pending
	// the claims of nicks whose code has not been said yet, by nick
	// lowercased.
	joined  map[string]bool
	pending map[string]claim
}

// claim is someone's claim of a nick, which its code, said on IRC as the
// nick, confirms before expires.
type claim struct {
	userID, code string
	expires      time.Time
}

// claimKey keeps the user_id of the account that claimed a nick, by the
// nick lowercased, in the extension's store.
const claimKey = "claim:"

func (*Bridge) Name() string { return "irc-bridge" }
func (b *Bridge) Flags() any { return &b.Settings }

func (b *Bridge) Init(r *aprond.Registrar) error {
	if b.Settings.Server == "" || !strings.HasPrefix(b.Settings.Channel, "#") {
		return errors.New("set --irc-bridge.server and --irc-bridge.channel")
	}
	b.host = r.Host
	b.joined, b.pending = make(map[string]bool), make(map[string]claim)
	r.Command(aprond.Command{
		Name: "irc", Group: aprond.GroupMember,
		// Only people's accounts may let the bridge post as them.
		Available: func(u aprond.User, _ aprond.Room) bool { return u.Account && !u.Bot && !u.Ghost },
		Forms: []aprond.Form{
			{Name: "irc claim", Usage: "/irc claim <nick>", Help: "post what you say on IRC as <nick> as you, here", Run: b.claim},
			{Name: "irc unclaim", Usage: "/irc unclaim <nick>", Help: "post what <nick> says on IRC as its ghost again", Run: b.unclaim},
		},
	})
	// Follow keeps the bridge's place in the log, so what was posted while
	// the bridge was down is relayed once it is back.
	r.Follow(b.outbound)
	r.Go(b.connectLoop)
	return nil
}

// claim lets the bridge post as the account that runs it, and gives the
// code to say on IRC as the nick to confirm it is theirs.
func (b *Bridge) claim(_ context.Context, call *aprond.CommandCall) (map[string]any, error) {
	nick := call.Args
	if nick == "" || strings.ContainsAny(nick, " !@") {
		return nil, call.UsageError("")
	}
	// The grant is made in the person's own request, which only this
	// command's run can do.
	if err := call.AllowDoublePuppet(); errors.Is(err, aprond.ErrDoublePuppetDisabled) {
		return nil, aprond.Denied("This server does not let the bridge post as you")
	} else if err != nil {
		return nil, err
	}
	code := rand.Text()[:8]
	b.mu.Lock()
	b.pending[strings.ToLower(nick)] = claim{userID: call.User.ID, code: code, expires: time.Now().Add(10 * time.Minute)}
	b.mu.Unlock()
	call.Notice("To confirm that **" + nick + "** is you, say `!apron " + code + "` in " + b.Settings.Channel +
		" as " + nick + " within ten minutes. Then what you say there is posted here as you.")
	return nil, nil
}

// unclaim gives a nick the account claimed back to its ghost, and revokes
// the bridge's double puppet of the account once it claims no nick.
func (b *Bridge) unclaim(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	key := claimKey + strings.ToLower(call.Args)
	var owner string
	if ok, err := b.host.Store().Get(key, &owner); err != nil || !ok || owner != call.User.ID {
		return nil, aprond.InvalidParams("You have not claimed " + call.Args)
	}
	if err := b.host.Store().Delete(key); err != nil {
		return nil, err
	}
	for _, other := range b.host.Store().Keys(claimKey) {
		if ok, _ := b.host.Store().Get(other, &owner); ok && owner == call.User.ID {
			return nil, nil
		}
	}
	return nil, b.host.RevokeDoublePuppet(ctx, call.User.ID)
}

// outbound sends a message posted in the room to the channel, unless it
// came from IRC: what the bridge posts carries its ext. While the bridge is
// disconnected it fails, and Follow sends the event again later.
func (b *Bridge) outbound(_ context.Context, e aprond.Event) error {
	m, ok := aprond.DecodeMessage(e)
	if !ok || m.PrevLogID != 0 || m.Deleted || m.RoomID != b.Settings.Room || m.Ext[b.host.Name()] != nil || strings.HasPrefix(m.From.UserID, "~") {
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

// inbound posts what nick said in the channel: as the account that claimed
// the nick, while it lets the bridge, or else as the nick's ghost.
func (b *Bridge) inbound(ctx context.Context, nick, text string) error {
	ext := aprond.WithExt(map[string]any{"channel": b.Settings.Channel, "nick": nick})
	var owner string
	if ok, _ := b.host.Store().Get(claimKey+strings.ToLower(nick), &owner); ok {
		if puppet, err := b.host.DoublePuppet(ctx, owner); err == nil {
			_, err = puppet.Post(ctx, b.Settings.Room, text, ext)
			if !errors.Is(err, aprond.ErrDoublePuppetNotAllowed) {
				return err
			}
		}
		// The account no longer lets the bridge post as it, such as once
		// it revoked that: the nick posts as its ghost.
	}
	ghost, err := b.ghost(ctx, nick)
	if err != nil {
		return err
	}
	_, err = ghost.Post(ctx, b.Settings.Room, text, ext)
	return err
}

// ghost is the nick's ghost, made the first time the nick speaks, which
// joins the room so that it is listed among its members.
func (b *Bridge) ghost(ctx context.Context, nick string) (*aprond.Actor, error) {
	ghost, err := b.host.Ghost(ctx, ghostID(nick), aprond.GhostOptions{Name: nick})
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	joined := b.joined[ghost.UserID()]
	b.mu.Unlock()
	if !joined {
		if err := ghost.Join(ctx, b.Settings.Room); err != nil {
			return nil, err
		}
		b.mu.Lock()
		b.joined[ghost.UserID()] = true
		b.mu.Unlock()
	}
	return ghost, nil
}

// ghostID is a nick as a ghost's id: lowercased, with each character a
// ghost's id has not, such as IRC's [ ] \ ` ^ { | }, as _.
func ghostID(nick string) string {
	id := []byte(strings.ToLower(nick))
	id = id[:min(len(id), 64)]
	for i, c := range id {
		if !('a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '_' || (c == '-' || c == '.') && i > 0 && i < len(id)-1) {
			id[i] = '_'
		}
	}
	return string(id)
}

// confirm confirms the pending claim of nick whose code text says, and
// reports whether text was one.
func (b *Bridge) confirm(nick, text string) bool {
	code, ok := strings.CutPrefix(text, "!apron ")
	if !ok {
		return false
	}
	key := strings.ToLower(nick)
	b.mu.Lock()
	c, pending := b.pending[key]
	confirmed := pending && c.code == strings.TrimSpace(code) && time.Now().Before(c.expires)
	if confirmed {
		delete(b.pending, key)
	}
	b.mu.Unlock()
	if confirmed {
		if err := b.host.Store().Put(claimKey+key, c.userID); err != nil {
			b.host.Logger().Error("keeping a claim", "nick", nick, "error", err)
		}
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
				if b.confirm(from, text) {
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
