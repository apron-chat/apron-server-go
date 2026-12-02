// Command irc-bridge is an Apron server whose room is bridged to an IRC
// channel, both ways, as a link to the IRC network (aprond.Link): each
// nick that speaks in the channel posts here as a remote user of the
// network, such as Alice@irc.libera.chat:6697, whose messages, like the
// rest of what the bridge posts, carry ext.remote with the network's
// address and the channel, which only the server writes (SERVER.md,
// "Bridging a network"); messages people post here are sent to the
// channel, unless they came from it, which the server tells the bridge
// (aprond.Link.Outbound). The bridge keeps the log_id of the last
// message it relayed, so it relays what was posted while it was down
// once it is back.
//
// IRC is a network of lines, and the bridge sends it lines
// (aprond/bridge): within the server's flood limit (Outbox, --burst,
// --every), each within an IRC line (Split); a reply quotes what it
// replies to (Quote); and an edit that changes the text is a line of
// its own, ending with " (edited)" (EditSuffix), as IRC has no edits, nor
// deletions, which are not sent. Each line is relayed as a nick of the
// person's name and the bridge's label, such as ada/apron, where the
// server has IRCv3's draft/relaymsg (RELAYMSG), and else starts with
// their name, <ada>, which highlights no one of that nick
// (Identities.Unhighlight). The bridge reconnects, waiting longer each
// time, until the server refuses it (Reconnect).
//
// IRC tells nicks apart ignoring case, by its casemapping, rfc1459 by
// default, in which [ ] \ ~ are { } | ^ in another case: Alice and alice
// are one person there. A user_id here keeps its case, and is refused in
// another case of one taken (aprond.Link.User), so the bridge folds nicks
// itself: it keeps the nick it first saw of each, in its store, and maps
// the later ones to it (canonical), so that Alice, then alice, posts as
// one remote user, Alice@irc.libera.chat:6697, whose ext.remote.user_id
// is Alice. Nicks that differ only in characters a user_id does not hold,
// which are _ here, such as [ and ], are one remote user too.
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
	"slices"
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
		Label     string `long:"label" default:"apron" description:"What names of people here end with on IRC, as RELAYMSG's nicks do, such as ada/apron"`
		// The flood limit: IRC servers disconnect a client that sends
		// faster than they allow.
		Burst int           `long:"burst" default:"5" description:"Lines sent at once before the flood limit applies"`
		Every time.Duration `long:"every" default:"2s" description:"The flood limit: a line each this long, after the burst"`
	}
	host   *aprond.Host
	link   *aprond.Link
	claims *bridge.Claims
	outbox *bridge.Outbox
	// names shows a name in front of a line, which highlights no nick of
	// the same name; nicks makes the nick that RELAYMSG relays as.
	names, nicks bridge.Identities

	mu   sync.Mutex
	conn *ircConn // nil while disconnected
	// sent are the texts last sent of recent messages, by message_id, so
	// that an edit that changes no text is not sent.
	sent      map[apron.LogID]string
	sentOrder []apron.LogID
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
	// The link acts in the room alone, which it bridges both ways. IRC
	// shows no reactions, typing, or deletions, so the server sends it
	// none; it has no edits either, but the bridge sends one as a line of
	// its own (EditSuffix), so it takes them, which no longer brings
	// deletions with them (CapDeletes).
	link, err := r.Remote(scheme+b.Settings.Server, aprond.LinkOptions{
		Rooms:        map[string]aprond.LinkRoom{b.Settings.Room: {Remote: b.Settings.Channel, Direction: aprond.LinkBoth}},
		Capabilities: aprond.CapEdits,
	})
	if err != nil {
		return err
	}
	b.host, b.link, b.claims = r.Host, link, bridge.New(r.Host, link)
	b.outbox = bridge.NewOutbox(r.Host, link, bridge.Limit{Every: b.Settings.Every, Burst: b.Settings.Burst})
	b.names = bridge.Identities{Unhighlight: true}
	b.nicks = bridge.Identities{Local: b.Settings.Label, Format: func(name, label string) string {
		return nickChars(name) + relaySeparator + nickChars(label)
	}}
	b.sent = make(map[apron.LogID]string)
	r.Command(aprond.Command{
		Name: "irc", Group: aprond.GroupMember,
		// Only people's accounts claim nicks.
		Available: func(u aprond.User, _ aprond.Room) bool { return u.Account && u.Owner == "" },
		Forms: []aprond.Form{
			{Name: "irc claim", Usage: "/irc claim <nick>", Help: "prove that <nick> is you, to have what you say on IRC posted as you, here", Run: b.claim},
			{Name: "irc unclaim", Usage: "/irc unclaim <nick>", Help: "post what <nick> says on IRC as its remote user again", Run: b.unclaim},
		},
	})
	// FollowBy keeps the bridge's place in the log, so what was posted
	// while the bridge was down is relayed once it is back, and the
	// link's Outbound sends it only the room's new messages, but those
	// its own link wrote, which came from IRC.
	r.FollowBy(link.Outbound, b.outbound)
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
	first, err := b.canonical(nick)
	if err != nil {
		return nil, err
	}
	code, err := b.claims.Start(call.User.ID, call.Room.ID, remoteID(first))
	if err != nil {
		return nil, err
	}
	call.Notice("To prove that **" + nick + "** is you, say `!apron " + code + "` in " + b.Settings.Channel +
		" as " + nick + " within ten minutes. The server then asks you to let the bridge post what you say there as you.")
	return nil, nil
}

// unclaim gives a nick the person claimed back to its remote user, and
// revokes the link's grant once they claim no nick.
func (b *Bridge) unclaim(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	first, err := b.canonical(call.Args)
	if err == nil {
		err = b.claims.Release(ctx, remoteID(first), call.User.ID)
	}
	if errors.Is(err, bridge.ErrNotClaimed) {
		return nil, aprond.InvalidParams("You have not claimed " + call.Args)
	}
	return nil, err
}

// outbound sends a message posted or edited in the room to the channel,
// which the link's Outbound picked: not one from IRC, which the bridge's
// link wrote (Event.Link). IRC has no edits, so an edit that changes the
// text is sent as a line of its own, with EditSuffix, and a deletion is
// not sent. Each line waits for the flood limit, and while the bridge is
// disconnected, it fails, and FollowBy sends the event again later.
func (b *Bridge) outbound(ctx context.Context, e aprond.Event) error {
	m, ok := aprond.DecodeMessage(e)
	if !ok || strings.HasPrefix(m.From.UserID, "~") || m.Deleted || b.link.Moved(e) {
		return nil
	}
	text := strings.TrimSpace(m.Body.Text)
	if m.PrevLogID != 0 && m.PrevRoomID == "" { // an edit, not a move in
		if b.unchanged(m.MessageID, text) {
			return nil
		}
		text += bridge.EditSuffix
	} else if !m.ReplyTo.IsZero() {
		// IRC has no replies: quote what it replies to.
		if parent, ok := b.link.Message(m.ReplyTo.MessageID); ok {
			text = bridge.Quote(parent, b.names.Of(parent.From).Name, text)
		}
	}
	b.mu.Lock()
	conn := b.conn
	b.mu.Unlock()
	if conn == nil {
		return errors.New("not connected to IRC")
	}
	nick, prefix := b.nicks.Of(m.From).Name, "<"+b.names.Of(m.From).Name+"> "
	if !conn.relay {
		nick = ""
	}
	for line := range strings.SplitSeq(text, "\n") {
		// A line of the message is a line on IRC, or several, as an IRC
		// line holds 512 bytes, the command and the bridge's prefix
		// included.
		parts := bridge.Split(strings.TrimSpace(line), maxLine-len(prefix)-len(nick))
		for _, part := range parts {
			if part == "" {
				continue
			}
			err := b.outbox.Send(ctx, b.Settings.Channel, func(context.Context) error {
				if nick != "" {
					return conn.send("RELAYMSG", b.Settings.Channel, nick, part)
				}
				return conn.send("PRIVMSG", b.Settings.Channel, prefix+part)
			})
			if err != nil {
				return err
			}
		}
	}
	b.remember(m.MessageID, strings.TrimSpace(m.Body.Text))
	return nil
}

// maxLine bounds the text of a line the bridge sends, which the IRC
// server relays with the bridge's nick, user, and host, and the channel,
// in 512 bytes.
const maxLine = 380

// unchanged reports whether text is the text last sent of the message
// id, as far as the bridge recalls.
func (b *Bridge) unchanged(id apron.LogID, text string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	sent, ok := b.sent[id]
	return ok && bridge.Unchanged(sent, text)
}

// remember keeps the text sent of the message id, for the recent ones.
func (b *Bridge) remember(id apron.LogID, text string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.sent[id]; !ok {
		b.sentOrder = append(b.sentOrder, id)
		if len(b.sentOrder) > recentMessages {
			delete(b.sent, b.sentOrder[0])
			b.sentOrder = b.sentOrder[1:]
		}
	}
	b.sent[id] = text
}

// recentMessages bounds the messages whose texts the bridge recalls.
const recentMessages = 256

// inbound posts what nick said in the channel, a copy of the IRC message
// from the channel: as the person who claimed the nick, while they let
// the link act as them, or else as the nick's remote user, which its
// first post joins to the room.
func (b *Bridge) inbound(ctx context.Context, nick, text string) error {
	first, err := b.canonical(nick)
	if err != nil {
		return err
	}
	actor, _, err := b.claims.Actor(ctx, remoteID(first), aprond.RemoteUserOptions{Name: first, RemoteID: first})
	if err != nil {
		return err
	}
	// IRC has no message IDs, but IRCv3's msgid tag: a bridge that asks
	// for it names it as MessageID.
	_, err = actor.Post(ctx, b.Settings.Room, text, aprond.WithRemote(apron.Remote{RoomID: b.Settings.Channel}))
	return err
}

// remoteID is a nick as a remote user's ID, in its case, with each
// character a remote user's ID has not (aprond.Link.User), such as IRC's
// [ ] \ ` ^ { | }, as _, and a leading - too, at most 64 bytes of it.
func remoteID(nick string) string {
	id := []byte(nick)
	id = id[:min(len(id), 64)]
	for i, c := range id {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || (c == '-' || c == '.') && i > 0) {
			id[i] = '_'
		}
	}
	return string(id)
}

// nickPrefix starts the store keys of the nicks the bridge saw, each
// nickPrefix and the nick's remoteID lowercased, whose value is the nick
// it first saw of those.
const nickPrefix = "nick "

// canonical is the nick the bridge first saw of those that are one with
// nick: the same on IRC, ignoring case by rfc1459's casemapping, or the
// same as a remote user's ID, ignoring case, whose user_ids are told
// apart ignoring case. It keeps nick as the first, if it saw none.
func (b *Bridge) canonical(nick string) (string, error) {
	key := nickPrefix + strings.ToLower(remoteID(nick))
	kv := b.host.Store()
	b.mu.Lock()
	defer b.mu.Unlock()
	var first string
	if ok, err := kv.Get(key, &first); err != nil || ok {
		return first, err
	}
	return nick, kv.Put(key, nick)
}

// prove proves the claim of nick whose code text says, and reports
// whether text was one, which is not relayed.
func (b *Bridge) prove(ctx context.Context, nick, text string) bool {
	code, ok := strings.CutPrefix(text, "!apron ")
	if !ok {
		return false
	}
	first, err := b.canonical(nick)
	if err == nil {
		_, _, err = b.claims.Prove(ctx, remoteID(first), code)
	}
	if err != nil {
		b.host.Logger().Warn("asking to act as the person who proved a nick", "nick", nick, "error", err)
	}
	return true
}

// connectLoop keeps a connection to IRC, waiting longer after each
// failure, until the server refuses the bridge.
func (b *Bridge) connectLoop(ctx context.Context) {
	_ = bridge.Reconnect(ctx, b.host.Logger(), time.Second, 5*time.Minute, b.session)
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

	// IRCv3's draft/relaymsg, if the server has it, relays a line as a
	// nick of the bridge's choosing, ada/apron, rather than its own.
	nick := b.Settings.Nick
	conn.send("CAP", "LS", "302")
	conn.send("NICK", nick)
	conn.send("USER", nick, "0", "*", "Apron bridge")
	lines := bufio.NewScanner(raw)
	for lines.Scan() {
		prefix, command, params := parseLine(lines.Text())
		switch command {
		case "CAP":
			if len(params) < 3 {
				continue
			}
			switch params[1] {
			case "LS":
				if offered := capabilities(params[len(params)-1]); params[2] != "*" && slices.Contains(offered, "draft/relaymsg="+relaySeparator) {
					conn.send("CAP", "REQ", "draft/relaymsg")
				} else if params[2] != "*" {
					conn.send("CAP", "END")
				}
			case "ACK":
				conn.relay = slices.Contains(capabilities(params[2]), "draft/relaymsg")
				conn.send("CAP", "END")
			case "NAK":
				conn.send("CAP", "END")
			}
		case "464", "465": // a wrong password, or banned
			return bridge.Unauthorized(errors.New("the IRC server refuses the bridge: " + strings.Join(params, " ")))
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
				if strings.HasSuffix(from, relaySeparator+nickChars(b.Settings.Label)) {
					continue // relayed by the bridge, from here
				}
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

// ircConn writes IRC lines, one at a time; relay is set once the server
// lets it use draft/relaymsg.
type ircConn struct {
	mu    sync.Mutex
	conn  net.Conn
	relay bool
}

// relaySeparator is what a nick RELAYMSG relays as holds, between the
// name and its label, which the server's draft/relaymsg value names:
// one the bridge does not ask for otherwise.
const relaySeparator = "/"

// capabilities lists the capabilities of a CAP reply's last param.
func capabilities(list string) []string { return strings.Fields(list) }

// nickChars is name as the characters a nick holds: letters, digits,
// and IRC's specials, each other as _, at most 20 of them.
func nickChars(name string) string {
	var b strings.Builder
	for _, r := range name {
		if b.Len() >= 20 {
			break
		}
		if 'a' <= r && r <= 'z' || 'A' <= r && r <= 'Z' || '0' <= r && r <= '9' || strings.ContainsRune("-_[]\\^{}|`", r) {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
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
