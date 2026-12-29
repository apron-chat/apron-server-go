package main

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/aprontest"
	"github.com/apron-chat/apron-server-go/apron/ext/remote"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
)

// ircServer is a fake IRC server: it welcomes the bridge, offers
// draft/relaymsg when relay is set, and account-tag, confirms its join
// once the test lets it, says lines in the channel, and hands back what
// the bridge sends.
type ircServer struct {
	addr          string
	sent, say     chan string
	joined, start chan struct{}
}

func newIRCServer(t *testing.T, relay bool, isupport ...string) *ircServer {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	irc := &ircServer{addr: listener.Addr().String(), sent: make(chan string, 64), say: make(chan string), joined: make(chan struct{}), start: make(chan struct{})}
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		lines := bufio.NewScanner(conn)
		for lines.Scan() {
			line := lines.Text()
			switch {
			case line == "CAP LS 302" && relay:
				conn.Write([]byte(":irc.test CAP * LS * :multi-prefix account-tag\r\n:irc.test CAP * LS :draft/relaymsg=/ sasl\r\n"))
			case line == "CAP LS 302":
				conn.Write([]byte(":irc.test CAP * LS :multi-prefix account-tag sasl\r\n"))
			case strings.HasPrefix(line, "CAP REQ "):
				conn.Write([]byte(":irc.test CAP * ACK :" + strings.TrimPrefix(strings.TrimPrefix(line, "CAP REQ "), ":") + "\r\n"))
			case line == "CAP END":
				// Registration ends once the capabilities are agreed.
				conn.Write([]byte(":irc.test 001 bridge :Welcome\r\n"))
				if len(isupport) > 0 {
					conn.Write([]byte(":irc.test 005 bridge " + strings.Join(isupport, " ") + " :are supported by this server\r\n"))
				}
			case strings.HasPrefix(line, "JOIN "):
				<-irc.start
				conn.Write([]byte(":bridge!b@test JOIN #apron\r\n"))
				close(irc.joined)
				go func() {
					for line := range irc.say {
						conn.Write([]byte(line + "\r\n"))
					}
				}()
			case strings.HasPrefix(line, "PRIVMSG "), strings.HasPrefix(line, "RELAYMSG "):
				irc.sent <- line
			}
		}
	}()
	return irc
}

// bridgeTo is a bridge to the fake server, with no flood limit to speak
// of.
func bridgeTo(irc *ircServer) *Bridge {
	b := &Bridge{}
	b.Settings.Network = "irc://irc.test"
	b.Settings.Server, b.Settings.Plaintext, b.Settings.Nick = irc.addr, true, "bridge"
	b.Settings.Channel, b.Settings.Every = "#apron", time.Millisecond
	return b
}

func TestBridge(t *testing.T) {
	irc := newIRCServer(t, false)
	sent, say := irc.sent, irc.say
	joined, letJoin := irc.joined, irc.start
	b := bridgeTo(irc)
	config := aprond.DefaultConfig()
	config.Delegation = []string{"irc-bridge"}
	server := aprondtest.Serve(t, config, b)
	ada := server.Member("ada")
	// The network's address names it, apart from the server dialed.
	address, host := "irc://irc.test", "irc.test"

	// What is posted while the bridge is not in the channel is relayed
	// once it is.
	if _, err := ada.Post("general", "while you were out"); err != nil {
		t.Fatal(err)
	}
	close(letJoin)
	<-joined
	expectSent(t, sent, "PRIVMSG #apron :<a\u200bda> while you were out")

	// An account posts as its remote user, named as the nick it speaks
	// as, a copy of the line in the channel; IRC compares accounts
	// ignoring case, so its exact ID is folded.
	say <- "@account=Alice :Alice!a@test PRIVMSG #apron :hello from irc"
	relayed := ada.Message(func(m apron.Message) bool { return m.From.UserID == "alice@"+host })
	if origin, _ := remote.Of(relayed.Ext); relayed.Body.Text != "hello from irc" || relayed.From.Name != "Alice" ||
		!origin.Equal(remote.Ext{Server: address, UserID: "alice", RoomID: "#apron"}) {
		t.Fatalf("relayed %+v, ext %s", relayed, relayed.Ext["remote"])
	}
	if origin, _ := remote.Of(relayed.From.Ext); !origin.Equal(remote.Ext{Server: address, UserID: "alice"}) {
		t.Fatalf("relayed from %+v", relayed.From)
	}
	// The same account, under another nick, is the same user.
	say <- "@time=2026-12-02T00:00:00.000Z;account=alice :ALICE_!a@test PRIVMSG #apron :hello again"
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "hello again" }); m.From.UserID != "alice@"+host {
		t.Fatalf("alice posted as %+v", m.From)
	}
	// A nick signed in to no account is a user of its own, which no
	// account is.
	say <- "@account=* :Bob!b@test PRIVMSG #apron :no account"
	say <- ":bob!b@test PRIVMSG #apron :still none"
	for _, text := range []string{"no account", "still none"} {
		m := ada.Message(func(m apron.Message) bool { return m.Body.Text == text })
		if origin, _ := remote.Of(m.From.Ext); m.From.UserID != "_bob-6gsqwe@"+host || origin.UserID != "!bob" {
			t.Fatalf("%q posted as %+v", text, m.From)
		}
	}
	// What the remote user posted is not sent back to IRC; what Ada
	// posts is, even when she writes the bridge's ext or a remote of the
	// network's, which the server drops.
	if _, err := ada.Post("general", "hi alice\nhow are you"); err != nil {
		t.Fatal(err)
	}
	expectSent(t, sent, "PRIVMSG #apron :<a\u200bda> hi alice")
	expectSent(t, sent, "PRIVMSG #apron :<a\u200bda> how are you")
	forged, err := ada.Post("general", "not from irc", aprond.WithRemote(remote.Ext{RoomID: "#apron"}), aprond.WithExt(map[string]any{"nick": "ada"}))
	if err != nil {
		t.Fatal(err)
	}
	if m := ada.Message(func(m apron.Message) bool { return m.MessageID == forged }); m.Ext["remote"] != nil {
		t.Fatalf("a forged remote was kept: %s", m.Ext["remote"])
	}
	expectSent(t, sent, "PRIVMSG #apron :<a\u200bda> not from irc")

	// Ada claims her account, and proves it on IRC, signed in to it: then
	// the server asks her to let the bridge act as her, and once she
	// does, what the account says posts as her account. A nick is not
	// claimed, nor does a nick signed in to no account prove a claim.
	if _, err := ada.Command("general", "/irc claim !bob"); err == nil {
		t.Fatal("claimed a nick's user")
	}
	notices, err := ada.Command("general", "/irc claim Ada_IRC")
	if err != nil || len(notices) != 1 {
		t.Fatalf("/irc claim: %v, %v", notices, err)
	}
	code := regexp.MustCompile("`!apron (\\w+)`").FindStringSubmatch(notices[0])
	if code == nil {
		t.Fatalf("no code in %q", notices[0])
	}
	say <- "@account=ada_irc :ada!a@test PRIVMSG #apron :posted before the proof"
	early := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted before the proof" })
	if early.From.UserID != "ada_irc@"+host || early.From.Name != "ada" {
		t.Fatalf("before the proof %+v", early)
	}
	say <- ":ada_irc!a@test PRIVMSG #apron :!apron " + code[1]
	if owner, ok := b.claims.Owner("ada_irc"); ok {
		t.Fatalf("a nick of no account proved the claim, for %s", owner)
	}
	say <- "@account=ada_irc :ada!a@test PRIVMSG #apron :!apron " + code[1]
	if asked := expectNotice(t, ada, "/delegate "+address); !strings.Contains(asked, "ada_irc") {
		t.Fatalf("the ask %q", asked)
	}
	say <- "@account=ada_irc :ada!a@test PRIVMSG #apron :posted before the grant"
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted before the grant" }); m.From.UserID != "ada_irc@"+host {
		t.Fatalf("before the grant %+v", m)
	}
	if _, err := ada.Command("general", "/delegate "+address); err != nil {
		t.Fatal(err)
	}
	say <- "@account=ada_irc :ada!a@test PRIVMSG #apron :posted as ada"
	puppeted := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted as ada" })
	if origin, _ := remote.Of(puppeted.Ext); puppeted.From.UserID != "ada" || !origin.Equal(remote.Ext{Server: address, RoomID: "#apron"}) {
		t.Fatalf("puppeted %+v, ext %s", puppeted, puppeted.Ext["remote"])
	}
	// The nick she uses, without the account, is not her.
	say <- ":ada!a@test PRIVMSG #apron :posted as a nick"
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted as a nick" }); m.From.UserID != "_ada-eqg4fn@"+host {
		t.Fatalf("the nick posted as %+v", m)
	}

	// Once she revokes it, the account posts as its remote user again;
	// and once she grants it again and unclaims the account, too.
	if _, err := ada.Command("general", "/undelegate "+address); err != nil {
		t.Fatal(err)
	}
	say <- "@account=ada_irc :ada!a@test PRIVMSG #apron :posted once revoked"
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted once revoked" }); m.From.UserID != "ada_irc@"+host {
		t.Fatalf("once revoked %+v", m)
	}
	if _, err := ada.Command("general", "/delegate "+address); err != nil {
		t.Fatal(err)
	}
	if _, err := ada.Command("general", "/irc unclaim ada_irc"); err != nil {
		t.Fatal(err)
	}
	if b.link.Delegated("ada") {
		t.Fatal("the grant stays once Ada claims no account")
	}
	say <- "@account=ada_irc :ada!a@test PRIVMSG #apron :posted as a remote user"
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted as a remote user" }); m.From.UserID != "ada_irc@"+host {
		t.Fatalf("after the unclaim %+v", m)
	}
	// None went back to IRC, nor did the code.
	bye, err := ada.Post("general", "bye")
	if err != nil {
		t.Fatal(err)
	}
	expectSent(t, sent, "PRIVMSG #apron :<a\u200bda> bye")

	// IRC has no edits: one that changes the text is a line of its own,
	// with EditSuffix; one that does not is none, nor is a deletion.
	if err := ada.Edit("general", bye, "bye"); err != nil {
		t.Fatal(err)
	}
	if err := ada.Edit("general", bye, "bye all"); err != nil {
		t.Fatal(err)
	}
	expectSent(t, sent, "PRIVMSG #apron :<a\u200bda> bye all (edited)")
	if err := ada.Delete("general", bye); err != nil {
		t.Fatal(err)
	}
	// Nor replies: one quotes what it replies to. A long line is sent in
	// parts, each within an IRC line.
	if _, err := ada.Post("general", "see you", aprond.ReplyTo(relayed.MessageID)); err != nil {
		t.Fatal(err)
	}
	expectSent(t, sent, "PRIVMSG #apron :<a\u200bda> > A\u200blice (irc.test): hello from irc")
	expectSent(t, sent, "PRIVMSG #apron :<a\u200bda> see you")
	long := strings.Repeat("word ", 100)
	if _, err := ada.Post("general", long); err != nil {
		t.Fatal(err)
	}
	var got []string
	for range 2 {
		line := <-sent
		if len(line) > 512 || !strings.HasPrefix(line, "PRIVMSG #apron :<a\u200bda> word") {
			t.Fatalf("a part %q", line)
		}
		got = append(got, strings.TrimPrefix(line, "PRIVMSG #apron :<a\u200bda> "))
	}
	if strings.Join(got, " ") != strings.TrimSpace(long) {
		t.Fatalf("the parts %q", got)
	}
	select {
	case line := <-sent:
		t.Fatalf("sent %q too", line)
	case <-time.After(50 * time.Millisecond):
	}
}

// With IRCv3's draft/relaymsg, each line is relayed as a nick of the
// person's name and the bridge's label, which the bridge does not post
// back when the server echoes it.
func TestRelayMsg(t *testing.T) {
	irc := newIRCServer(t, true)
	b := bridgeTo(irc)
	// Without --irc-bridge.network, the network is named by the host of
	// the server dialed.
	b.Settings.Network = ""
	server := aprondtest.Serve(t, aprond.DefaultConfig(), b)
	if b.link.Address() != "irc://127.0.0.1" {
		t.Fatalf("the network's address %q", b.link.Address())
	}
	ada := server.Member("ada")
	close(irc.start)
	<-irc.joined
	if _, err := ada.Post("general", "relayed"); err != nil {
		t.Fatal(err)
	}
	expectSent(t, irc.sent, "RELAYMSG #apron ada/apron relayed")
	irc.say <- ":ada/apron!b@test PRIVMSG #apron :relayed"
	irc.say <- ":bob!b@test PRIVMSG #apron :after the echo"
	m := ada.Message(func(m apron.Message) bool { return m.From.UserID != "ada" })
	if m.Body.Text != "after the echo" {
		t.Fatalf("posted %+v", m)
	}

	// Mentions: Ada's @id of Bob, who spoke lately, is his nick, which
	// highlights him; another stays text. A line that addresses the nick
	// Ada was relayed as stays as said, and mentions no one: IRC has no
	// markup for mentions.
	if _, err := ada.Post("general", "thanks @_bob-6gsqwe@127.0.0.1, and @carol", aprond.Mention("_bob-6gsqwe@127.0.0.1", "carol")); err != nil {
		t.Fatal(err)
	}
	expectSent(t, irc.sent, "RELAYMSG #apron ada/apron :thanks bob, and @carol")
	irc.say <- ":bob!b@test PRIVMSG #apron :ada/apron: you're welcome"
	m = ada.Message(func(m apron.Message) bool { return m.From.UserID != "ada" })
	if m.Body.Text != "ada/apron: you're welcome" || len(m.Body.Mentions) != 0 {
		t.Fatalf("addressed: %+v", m.Body)
	}
	// Once Bob leaves, his nick is anyone's: no longer his mention.
	irc.say <- ":bob!b@test QUIT :bye"
	irc.say <- ":carl!c@test PRIVMSG #apron :hi"
	ada.Message(func(m apron.Message) bool { return m.Body.Text == "hi" })
	if _, err := ada.Post("general", "@_bob-6gsqwe@127.0.0.1?", aprond.Mention("_bob-6gsqwe@127.0.0.1")); err != nil {
		t.Fatal(err)
	}
	expectSent(t, irc.sent, "RELAYMSG #apron ada/apron @_bob-6gsqwe@127.0.0.1?")
}

// expectNotice waits for a ~private notice to c that has want in its
// text, and returns the text.
func expectNotice(t *testing.T, c *aprondtest.Client, want string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var text string
	_, err := c.Conn.Expect(ctx, func(f aprontest.Frame) bool {
		var notice struct {
			From apron.User `json:"from"`
			Body apron.Body `json:"body"`
		}
		if f.Method != "message" || json.Unmarshal(f.Params, &notice) != nil || notice.From.UserID != "~private" {
			return false
		}
		text = notice.Body.Text
		return strings.Contains(text, want)
	})
	if err != nil {
		t.Fatalf("no notice with %q: %v", want, err)
	}
	return text
}

func expectSent(t *testing.T, sent chan string, want string) {
	t.Helper()
	select {
	case line := <-sent:
		if line != want {
			t.Fatalf("sent %q, want %q", line, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("nothing sent, want %q", want)
	}
}

func TestFold(t *testing.T) {
	for _, c := range []struct {
		casemapping casemapping
		folds       map[string]string
	}{
		{caseRFC1459, map[string]string{"Alice": "alice", "[Ada]": "{ada}", `A\b~`: "a|b^", "z|w`": "z|w`"}},
		{caseRFC1459Strict, map[string]string{"Alice": "alice", "[Ada]": "{ada}", `A\b~`: "a|b~"}},
		{caseASCII, map[string]string{"Alice": "alice", "[Ada]": "[ada]", `A\b~`: `a\b~`}},
	} {
		for name, want := range c.folds {
			if got := c.casemapping.fold(name); got != want {
				t.Errorf("%s: fold(%q) = %q, want %q", c.casemapping, name, got, want)
			}
		}
	}
	if id := (&Bridge{}).nickID("Bob"); id != "!bob" {
		t.Errorf("nickID(Bob) = %q", id)
	}
}

// The bridge folds accounts and nicks by the casemapping the server names
// in RPL_ISUPPORT.
func TestCasemapping(t *testing.T) {
	irc := newIRCServer(t, false, "CHANTYPES=#", "CASEMAPPING=ascii")
	b := bridgeTo(irc)
	server := aprondtest.Serve(t, aprond.DefaultConfig(), b)
	ada := server.Member("ada")
	close(irc.start)
	<-irc.joined
	irc.say <- "@account=[Carol] :Carol!c@test PRIVMSG #apron :brackets are no braces"
	m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "brackets are no braces" })
	if origin, _ := remote.Of(m.From.Ext); origin.UserID != "[carol]" {
		t.Fatalf("posted as %+v, %s", m.From, m.From.Ext["remote"])
	}
}
