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
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
)

func TestBridge(t *testing.T) {
	// A fake IRC server: it welcomes the bridge, confirms its join once
	// the test lets it, says lines in the channel, and hands back what the
	// bridge sends.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	sent, say := make(chan string, 16), make(chan string)
	joined, letJoin := make(chan struct{}), make(chan struct{})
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
			case strings.HasPrefix(line, "USER "):
				conn.Write([]byte(":irc.test 001 bridge :Welcome\r\n"))
			case strings.HasPrefix(line, "JOIN "):
				<-letJoin
				conn.Write([]byte(":bridge!b@test JOIN #apron\r\n"))
				close(joined)
				go func() {
					for line := range say {
						conn.Write([]byte(line + "\r\n"))
					}
				}()
			case strings.HasPrefix(line, "PRIVMSG "):
				sent <- line
			}
		}
	}()

	b := &Bridge{}
	b.Settings.Server, b.Settings.Plaintext, b.Settings.Nick = listener.Addr().String(), true, "bridge"
	b.Settings.Channel = "#apron"
	config := aprond.DefaultConfig()
	config.Delegation = []string{"irc-bridge"}
	server := aprondtest.Serve(t, config, b)
	ada := server.Member("ada")
	address, host := "irc://"+listener.Addr().String(), listener.Addr().String()

	// What is posted while the bridge is not in the channel is relayed
	// once it is.
	if _, err := ada.Post("general", "while you were out"); err != nil {
		t.Fatal(err)
	}
	close(letJoin)
	<-joined
	expectSent(t, sent, "PRIVMSG #apron :<ada> while you were out")

	// A nick posts as its remote user, a copy of the line in the channel.
	say <- ":Alice!a@test PRIVMSG #apron :hello from irc"
	relayed := ada.Message(func(m apron.Message) bool { return m.From.UserID == "alice@"+host })
	if remote, _ := relayed.Ext.Remote(); relayed.Body.Text != "hello from irc" || relayed.From.Name != "Alice" ||
		remote != (apron.Remote{Server: address, UserID: "alice", RoomID: "#apron"}) {
		t.Fatalf("relayed %+v, ext %s", relayed, relayed.Ext["remote"])
	}
	if remote, _ := relayed.From.Ext.Remote(); remote != (apron.Remote{Server: address, UserID: "alice"}) {
		t.Fatalf("relayed from %+v", relayed.From)
	}
	// What the remote user posted is not sent back to IRC; what Ada
	// posts is, even when she writes the bridge's ext or a remote of the
	// network's, which the server drops.
	if _, err := ada.Post("general", "hi alice\nhow are you"); err != nil {
		t.Fatal(err)
	}
	expectSent(t, sent, "PRIVMSG #apron :<ada> hi alice")
	expectSent(t, sent, "PRIVMSG #apron :<ada> how are you")
	forged, err := ada.Post("general", "not from irc", aprond.WithRemote(apron.Remote{RoomID: "#apron"}), aprond.WithExt(map[string]any{"nick": "ada"}))
	if err != nil {
		t.Fatal(err)
	}
	if m := ada.Message(func(m apron.Message) bool { return m.MessageID == forged }); m.Ext["remote"] != nil {
		t.Fatalf("a forged remote was kept: %s", m.Ext["remote"])
	}
	expectSent(t, sent, "PRIVMSG #apron :<ada> not from irc")

	// Ada claims her nick, and proves it on IRC: then the server asks her
	// to let the bridge act as her, and once she does, what the nick
	// says posts as her account.
	notices, err := ada.Command("general", "/irc claim ada_irc")
	if err != nil || len(notices) != 1 {
		t.Fatalf("/irc claim: %v, %v", notices, err)
	}
	code := regexp.MustCompile("`!apron (\\w+)`").FindStringSubmatch(notices[0])
	if code == nil {
		t.Fatalf("no code in %q", notices[0])
	}
	say <- ":ada_irc!a@test PRIVMSG #apron :posted before the proof"
	early := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted before the proof" })
	if early.From.UserID != "ada_irc@"+host {
		t.Fatalf("before the proof %+v", early)
	}
	say <- ":ada_irc!a@test PRIVMSG #apron :!apron " + code[1]
	if asked := expectNotice(t, ada, "/delegate "+address); !strings.Contains(asked, "ada_irc") {
		t.Fatalf("the ask %q", asked)
	}
	say <- ":ada_irc!a@test PRIVMSG #apron :posted before the grant"
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted before the grant" }); m.From.UserID != "ada_irc@"+host {
		t.Fatalf("before the grant %+v", m)
	}
	if _, err := ada.Command("general", "/delegate "+address); err != nil {
		t.Fatal(err)
	}
	say <- ":ada_irc!a@test PRIVMSG #apron :posted as ada"
	puppeted := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted as ada" })
	if remote, _ := puppeted.Ext.Remote(); puppeted.From.UserID != "ada" || remote != (apron.Remote{Server: address, RoomID: "#apron"}) {
		t.Fatalf("puppeted %+v, ext %s", puppeted, puppeted.Ext["remote"])
	}

	// Once she revokes it, the nick posts as its remote user again; and
	// once she grants it again and unclaims the nick, too.
	if _, err := ada.Command("general", "/undelegate "+address); err != nil {
		t.Fatal(err)
	}
	say <- ":ada_irc!a@test PRIVMSG #apron :posted once revoked"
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
		t.Fatal("the grant stays once Ada claims no nick")
	}
	say <- ":ada_irc!a@test PRIVMSG #apron :posted as a remote user"
	if m := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted as a remote user" }); m.From.UserID != "ada_irc@"+host {
		t.Fatalf("after the unclaim %+v", m)
	}
	// None went back to IRC, nor did the code.
	if _, err := ada.Post("general", "bye"); err != nil {
		t.Fatal(err)
	}
	expectSent(t, sent, "PRIVMSG #apron :<ada> bye")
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

func TestRemoteID(t *testing.T) {
	for nick, want := range map[string]string{"Alice": "alice", "[Ada]": "_ada_", "a.b-c": "a.b-c", "-x-": "_x-", "z|w`": "z_w_", "1st": "1st"} {
		if got := remoteID(nick); got != want {
			t.Errorf("remoteID(%q) = %q, want %q", nick, got, want)
		}
		if _, err := apron.RemoteUserID(remoteID(nick), "ircs://irc.example:6697"); err != nil {
			t.Errorf("remoteID(%q): %v", nick, err)
		}
	}
}
