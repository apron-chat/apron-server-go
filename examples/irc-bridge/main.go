// Command irc-bridge is an Apron server whose room is bridged to an IRC
// channel, both ways, as a link to the IRC network (aprond.Link): each
// user who speaks in the channel posts here as a remote user of the
// network, whose messages, like the rest of what the bridge posts, carry
// ext.remote with the network's address and the channel, which only the
// server writes (SERVER.md, "Bridging a network"); messages people post
// here are sent to the channel, unless they came from it, which the
// server tells the bridge (aprond.Link.Outbound). The bridge keeps the
// log_id of the last message it relayed, so it relays what was posted
// while it was down once it is back.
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
// (Identities.Unhighlight). An @id of someone who spoke in the channel
// lately, as its author's origin reads (apron.Message.Mentioned), is their
// nick, which highlights them; a line from IRC stays as said, and
// mentions whom it addresses, "bob: ...", of those nicks and the ones the
// bridge relayed people here as. The bridge reconnects, waiting longer
// each time, until the server refuses it (Reconnect).
//
// The network is named by its address, --irc-bridge.network, such as
// irc://libera.chat, which its users' user_ids end with here for good,
// and the bridge connects to the server --irc-bridge.server names, such
// as irc.libera.chat:6697, which may change without changing who anyone
// is here.
//
// A user here is who they are on IRC, not what they are called: a nick
// is anyone's to take once its holder leaves, so the bridge names a
// remote user by the account the speaker is signed in to, which IRCv3's
// account-tag gives with each line, where the server has it: alice's
// account is alice@libera.chat here, whatever nick she speaks as, which
// is her name. One who is signed in to no account, or on a server
// without account-tag, is a remote user of their nick, ~bob as its exact
// ID (aprond.Link.User), _bob@libera.chat, which no account's is, and
// which no one here can claim. IRC compares accounts and nicks ignoring
// case, by the casemapping the server names in RPL_ISUPPORT: rfc1459,
// the default, until it says, in which [ ] \ ~ are { } | ^ in another
// case, rfc1459-strict, without ~, or ascii, with letters alone; so the
// bridge folds them (fold) before they are IDs here: Alice and alice are
// one account. A server's casemapping the bridge does not know, such as
// rfc7613, it takes as rfc1459.
//
// Identities are IRC accounts since the bridge's address became the
// network's (--irc-bridge.network): a bridge from before named its users
// by their nicks, under the address of the server it dialed, such as
// ircs://irc.libera.chat:6697. An operator who upgrades one must not
// name the network by that old address, nor move it to the new one
// (aprond.Host.MoveLink): the old nick users' exact IDs, and the nicks
// people claimed (bridge.Claims), would be read as accounts, so whoever
// holds an account of a nick that someone claimed would post as them.
// Bind a new address, such as irc://libera.chat, without moving the old
// one: its people claim their accounts again. Nor does MoveLink move
// what the bridge keeps itself, under the link's address, in its own
// store (Host.Store): its claims, and its Outbox's sends under way, stay
// with the old address.
//
// Someone here who has an account on the network claims it with /irc
// claim <account>, which gives them a code to say in the channel while
// signed in to the account: once the bridge sees it, the account is
// theirs, and the server asks them to let the bridge's link act as them
// (/delegate), so that what they say on IRC shows here as theirs, a copy
// of the IRC message, not as the account's remote user. The operator
// lets the bridge ask with --delegation irc-bridge. /irc unclaim
// <account> gives the account back to its remote user, and their last
// account's unclaim revokes the link's grant; their own /undelegate does
// too.
//
//	go run ./examples/irc-bridge --irc-bridge.network irc://libera.chat \
//	  --irc-bridge.server irc.libera.chat:6697 \
//	  --irc-bridge.channel '#my-project' --irc-bridge.nick apron-bridge \
//	  --delegation irc-bridge
package main

import (
	"bufio"
	"cmp"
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
		// Network names the network here, for good; Server is where the
		// bridge connects to it, which may change.
		Network   string `long:"network" description:"The IRC network's address, which names it here for good, such as irc://libera.chat (default: irc:// and the host of --irc-bridge.server)"`
		Server    string `long:"server" description:"The IRC server to connect to, as host:port"`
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
	// casemapping is the server's (RPL_ISUPPORT), "" for rfc1459, the
	// default, until it says.
	casemapping casemapping
	// sent are the texts last sent of recent messages, by message_id, so
	// that an edit that changes no text is not sent.
	sent      map[apron.LogID]string
	sentOrder []apron.LogID
	// nicks are the nicks the bridge knows whom to mention by, by their
	// folded nick (fold): those who spoke in the channel lately, until
	// they change their nick or leave, and the nicks the bridge relayed
	// people here as (RELAYMSG); knownOrder is their order, oldest first.
	known      map[string]knownNick
	knownOrder []string
}

// knownNick is a nick the bridge knows: as spoken, the user_id here of
// whom it mentions, and whether the bridge relayed someone here as it,
// which highlights no one on IRC.
type knownNick struct {
	nick, userID string
	relayed      bool
}

func (*Bridge) Name() string { return "irc-bridge" }
func (b *Bridge) Flags() any { return &b.Settings }

func (b *Bridge) Init(r *aprond.Registrar) error {
	if b.Settings.Server == "" || !strings.HasPrefix(b.Settings.Channel, "#") {
		return errors.New("set --irc-bridge.server and --irc-bridge.channel")
	}
	// The network's address, its stable identity, which its remote
	// users' user_ids end with, and ext.remote.server names: the network,
	// without a port, not the server the bridge dials, so that dialing
	// another server of it, or another port, keeps its users here.
	network := b.Settings.Network
	if network == "" {
		host, _, err := net.SplitHostPort(b.Settings.Server)
		if err != nil {
			return errors.New("--irc-bridge.server is host:port")
		}
		network = "irc://" + host
	}
	// The link acts in the room alone, which it bridges both ways. IRC
	// shows no reactions, typing, or deletions, so the server sends it
	// none; it has no edits either, but the bridge sends one as a line of
	// its own (EditSuffix), so it takes them, which no longer brings
	// deletions with them (CapDeletes).
	link, err := r.Remote(network, aprond.LinkOptions{
		Rooms:        []aprond.LinkRoom{{Room: b.Settings.Room, Remote: b.Settings.Channel, Direction: aprond.LinkBoth}},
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
	b.known = make(map[string]knownNick)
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
	// its own link wrote, which came from IRC. A message that waits for
	// the flood limit before its first line waits out of the handler,
	// for FollowBy to hand it again (Outbox.Handle).
	r.FollowBy(link.Outbound, b.outbox.Handle(b.outbound))
	r.Go(b.connectLoop)
	return nil
}

// claim gives the code to say on IRC while signed in to the account,
// which proves it is the person's; only then does the server ask them to
// let the bridge act as them. Only an account is claimed, never a nick,
// which anyone may take (bridge.Claims).
func (b *Bridge) claim(_ context.Context, call *aprond.CommandCall) (map[string]any, error) {
	account := call.Args
	if !validAccount(account) {
		return nil, call.UsageError("")
	}
	code, err := b.claims.Start(call.User.ID, call.Room.ID, b.fold(account))
	if err != nil {
		return nil, err
	}
	call.Notice("To prove that the IRC account **" + account + "** is you, say `!apron " + code + "` in " + b.Settings.Channel +
		" while signed in to it, within ten minutes. The server then asks you to let the bridge post what you say there as you.")
	return nil, nil
}

// unclaim gives an account the person claimed back to its remote user,
// and revokes the link's grant once they claim no account.
func (b *Bridge) unclaim(ctx context.Context, call *aprond.CommandCall) (map[string]any, error) {
	err := b.claims.Release(ctx, b.fold(call.Args), call.User.ID)
	if errors.Is(err, bridge.ErrNotClaimed) {
		return nil, aprond.InvalidParams("You have not claimed " + call.Args)
	}
	return nil, err
}

// validAccount reports whether account may be an IRC account's name, as
// the services' names are nicks: not empty, without a space, !, @, or a
// leading ~, which the bridge's IDs of nicks start with, and short.
func validAccount(account string) bool {
	return account != "" && len(account) <= 64 && !strings.ContainsAny(account, " !@*") && !strings.HasPrefix(account, "~")
}

// outbound sends a message posted or edited in the room to the channel,
// which the link's Outbound picked, and names: not one from IRC, which
// the bridge's link wrote (Event.Link). IRC has no edits, so an edit that
// changes the text is sent as a line of its own, with EditSuffix, and a
// deletion is not sent. Each line waits for the flood limit, and while
// the bridge is disconnected, it fails, and FollowBy sends the event
// again later.
func (b *Bridge) outbound(ctx context.Context, channel string, e aprond.Event) error {
	m, ok := aprond.DecodeMessage(e)
	if !ok || strings.HasPrefix(m.From.UserID, "~") || m.Deleted || b.link.Moved(e, channel) {
		return nil
	}
	text := strings.TrimSpace(b.ircText(m))
	if m.PrevLogID != 0 && m.PrevRoomID == "" { // an edit, not a move in
		if b.unchanged(m.MessageID, strings.TrimSpace(m.Body.Text)) {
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
	} else {
		b.know(nick, m.From.UserID, true)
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
			err := b.outbox.Send(ctx, channel, func(context.Context) error {
				if nick != "" {
					return conn.send("RELAYMSG", channel, nick, part)
				}
				return conn.send("PRIVMSG", channel, prefix+part)
			})
			if err != nil {
				return err
			}
		}
	}
	b.remember(m.MessageID, strings.TrimSpace(m.Body.Text))
	return nil
}

// ircText is the text of the message m on IRC: each @id that mentions
// someone who spoke in the channel lately, by the reading of text by its
// author's origin (apron.Message.Mentioned), is their nick, which
// highlights them; any other @id stays text.
func (b *Bridge) ircText(m apron.Message) string {
	return bridge.MapMentions(m.Body.Text, m.Body.Format == apron.Markdown, func(id string) (string, bool) {
		userID, ok := m.Mentioned(id)
		if !ok {
			return "", false
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		for i := len(b.knownOrder) - 1; i >= 0; i-- {
			if k := b.known[b.knownOrder[i]]; k.userID == userID && !k.relayed {
				return k.nick, true
			}
		}
		return "", false
	})
}

// know keeps that nick mentions userID here, a nick the bridge relayed as
// (relayed), or one that spoke in the channel: the recent ones.
func (b *Bridge) know(nick, userID string, relayed bool) {
	key := b.fold(nick)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.known[key]; ok {
		b.knownOrder = slices.DeleteFunc(b.knownOrder, func(k string) bool { return k == key })
	} else if len(b.knownOrder) >= recentMessages {
		delete(b.known, b.knownOrder[0])
		b.knownOrder = b.knownOrder[1:]
	}
	b.known[key] = knownNick{nick: nick, userID: userID, relayed: relayed}
	b.knownOrder = append(b.knownOrder, key)
}

// forget forgets nick, which another may take now: its holder changed
// their nick, or left.
func (b *Bridge) forget(nick string) {
	key := b.fold(nick)
	b.mu.Lock()
	defer b.mu.Unlock()
	if k, ok := b.known[key]; ok && !k.relayed {
		delete(b.known, key)
		b.knownOrder = slices.DeleteFunc(b.knownOrder, func(k string) bool { return k == key })
	}
}

// addressed is whom a line addresses, as IRC's people do, with a nick the
// bridge knows and a colon or a comma, "bob: ...", by their user_id here,
// "" for none.
func (b *Bridge) addressed(text string) string {
	end := strings.IndexAny(text, ":, ")
	if end <= 0 || text[end] == ' ' {
		return ""
	}
	key := b.fold(text[:end])
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.known[key].userID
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
// from the channel: as the person who claimed the account the speaker is
// signed in to, while they let the link act as them, or else as the
// account's remote user, named as the nick; and as the nick's remote user
// when the speaker is signed in to none, account "". A remote user's first
// post joins it to the room. Its text is as said, and mentions whom the
// line addresses ("bob: ..."), of the nicks that spoke lately, and those
// the bridge relayed people here as.
func (b *Bridge) inbound(ctx context.Context, nick, account, text string) error {
	options := aprond.RemoteUserOptions{Name: nick}
	var actor *aprond.Actor
	var err error
	if account != "" {
		actor, _, err = b.claims.Actor(ctx, b.fold(account), options)
	} else {
		actor, err = b.link.User(ctx, aprond.RemoteUserKey{ID: b.nickID(nick)}, options)
	}
	if err != nil {
		return err
	}
	// IRC has no message IDs, but IRCv3's msgid tag: a bridge that asks
	// for it names it as MessageID. The text is as it was said; a line
	// that addresses a nick the bridge knows mentions whom it is.
	post := []aprond.PostOption{aprond.WithRemote(apron.Remote{RoomID: b.Settings.Channel})}
	if userID := b.addressed(text); userID != "" && userID != actor.UserID() {
		post = append(post, aprond.Mention(userID))
	}
	b.know(nick, actor.UserID(), false)
	_, err = actor.Post(ctx, b.Settings.Room, text, post...)
	return err
}

// casemapping is how an IRC server compares nicks and accounts
// ignoring case, as RPL_ISUPPORT's CASEMAPPING names it: ascii folds A
// to Z alone; rfc1459, the default, also [ ] \ ~ to { } | ^; and
// rfc1459-strict [ ] \ to { } |, but not ~.
type casemapping string

const (
	caseASCII         casemapping = "ascii"
	caseRFC1459       casemapping = "rfc1459"
	caseRFC1459Strict casemapping = "rfc1459-strict"
)

// fold is an account or a nick in IRC's lower case, by the casemapping:
// what IRC tells apart, an exact ID tells apart (aprond.Link.User).
func (c casemapping) fold(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case 'A' <= r && r <= 'Z':
			return r + 'a' - 'A'
		case c == caseASCII:
		case r == '[':
			return '{'
		case r == ']':
			return '}'
		case r == '\\':
			return '|'
		case r == '~' && c != caseRFC1459Strict:
			return '^'
		}
		return r
	}, name)
}

// fold is an account or a nick in IRC's lower case, by the server's
// casemapping (casemapping.fold).
func (b *Bridge) fold(name string) string {
	b.mu.Lock()
	c := b.casemapping
	b.mu.Unlock()
	return cmp.Or(c, caseRFC1459).fold(name)
}

// setCasemapping takes the casemapping the server names in RPL_ISUPPORT:
// one the bridge does not know, such as rfc7613, is taken as rfc1459,
// the default.
func (b *Bridge) setCasemapping(name string) {
	c := casemapping(strings.ToLower(name))
	switch c {
	case caseASCII, caseRFC1459, caseRFC1459Strict:
	default:
		b.host.Logger().Warn("an IRC casemapping the bridge does not know, taken as rfc1459", "casemapping", name)
		c = caseRFC1459
	}
	b.mu.Lock()
	b.casemapping = c
	b.mu.Unlock()
}

// nickID is the exact ID of the remote user of a nick signed in to no
// account: ~ and the nick, folded, which no account's ID is, as an
// account's name holds no ~, and which no one claims (claim).
func (b *Bridge) nickID(nick string) string { return "~" + b.fold(nick) }

// prove proves the claim of the account whose code text says, and
// reports whether text was one, which is not relayed. A code said by a
// nick signed in to no account proves nothing.
func (b *Bridge) prove(ctx context.Context, nick, account, text string) bool {
	code, ok := strings.CutPrefix(text, "!apron ")
	if !ok {
		return false
	}
	if account == "" {
		b.host.Logger().Info("a code said by a nick signed in to no account proves nothing", "nick", nick)
		return true
	}
	if _, _, err := b.claims.Prove(ctx, b.fold(account), code); err != nil {
		b.host.Logger().Warn("asking to act as the person who proved an account", "account", account, "error", err)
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
	// nick of the bridge's choosing, ada/apron, rather than its own; and
	// account-tag tags each line with the account its speaker is signed
	// in to, which names the speaker here.
	nick := b.Settings.Nick
	conn.send("CAP", "LS", "302")
	conn.send("NICK", nick)
	conn.send("USER", nick, "0", "*", "Apron bridge")
	lines := bufio.NewScanner(raw)
	var offered []string
	for lines.Scan() {
		tags, prefix, command, params := parseLine(lines.Text())
		switch command {
		case "CAP":
			if len(params) < 3 {
				continue
			}
			switch params[1] {
			case "LS":
				// A multiline LS ends with a line without *.
				offered = append(offered, capabilities(params[len(params)-1])...)
				if params[2] == "*" {
					continue
				}
				var want []string
				if slices.Contains(offered, "draft/relaymsg="+relaySeparator) {
					want = append(want, "draft/relaymsg")
				}
				if slices.Contains(offered, "account-tag") {
					want = append(want, "account-tag")
				}
				if len(want) > 0 {
					conn.send("CAP", "REQ", strings.Join(want, " "))
				} else {
					conn.send("CAP", "END")
				}
			case "ACK":
				acked := capabilities(params[len(params)-1])
				conn.relay = slices.Contains(acked, "draft/relaymsg")
				conn.accounts = slices.Contains(acked, "account-tag")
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
		case "005": // RPL_ISUPPORT: the nick, tokens, and a text
			if len(params) < 3 {
				continue
			}
			for _, token := range params[1 : len(params)-1] {
				if name, ok := strings.CutPrefix(token, "CASEMAPPING="); ok {
					b.setCasemapping(name)
				}
			}
		case "JOIN":
			if strings.EqualFold(nickOf(prefix), nick) {
				b.mu.Lock()
				b.conn = conn
				b.mu.Unlock()
				b.host.Logger().Info("bridging", "channel", b.Settings.Channel, "room", b.Settings.Room)
			}
		case "NICK", "PART", "QUIT":
			// Another may take the nick now.
			b.forget(nickOf(prefix))
		case "KICK":
			if len(params) >= 2 {
				b.forget(params[1])
			}
		case "PRIVMSG":
			if len(params) == 2 && strings.EqualFold(params[0], b.Settings.Channel) {
				from, text := nickOf(prefix), params[1]
				if strings.HasSuffix(from, relaySeparator+nickChars(b.Settings.Label)) {
					continue // relayed by the bridge, from here
				}
				// The account the speaker is signed in to, which only a
				// server with account-tag says, and * for none.
				account := ""
				if conn.accounts && tags["account"] != "*" {
					account = tags["account"]
				}
				if b.prove(ctx, from, account, text) {
					continue
				}
				if action, ok := strings.CutPrefix(text, "\x01ACTION "); ok {
					text = "_" + strings.TrimSuffix(action, "\x01") + "_"
				}
				if err := b.inbound(ctx, from, account, text); err != nil {
					b.host.Logger().Error("posting from IRC", "nick", from, "error", err)
				}
			}
		}
	}
	return lines.Err()
}

// ircConn writes IRC lines, one at a time; relay is set once the server
// lets it use draft/relaymsg, and accounts once its lines carry
// account-tag.
type ircConn struct {
	mu       sync.Mutex
	conn     net.Conn
	relay    bool
	accounts bool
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

// parseLine splits an IRC line into its IRCv3 tags, its prefix,
// command, and params, the trailing one included.
func parseLine(line string) (tags map[string]string, prefix, command string, params []string) {
	if rest, ok := strings.CutPrefix(line, "@"); ok {
		var raw string
		raw, line, _ = strings.Cut(rest, " ")
		tags = make(map[string]string)
		for tag := range strings.SplitSeq(raw, ";") {
			key, value, _ := strings.Cut(tag, "=")
			tags[key] = unescapeTag(value)
		}
	}
	if rest, ok := strings.CutPrefix(line, ":"); ok {
		prefix, line, _ = strings.Cut(rest, " ")
	}
	line, trailing, hasTrailing := strings.Cut(line, " :")
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return tags, prefix, "", nil
	}
	command, params = fields[0], fields[1:]
	if hasTrailing {
		params = append(params, trailing)
	}
	return tags, prefix, command, params
}

// unescapeTag is an IRCv3 tag's value as written, unescaped.
func unescapeTag(value string) string {
	return strings.NewReplacer(`\:`, ";", `\s`, " ", `\\`, `\`, `\r`, "\r", `\n`, "\n").Replace(value)
}

func nickOf(prefix string) string {
	nick, _, _ := strings.Cut(prefix, "!")
	return nick
}
