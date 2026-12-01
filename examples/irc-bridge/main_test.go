package main

import (
	"bufio"
	"encoding/json/v2"
	"net"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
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
	config.DoublePuppet = []string{"irc-bridge"}
	server := aprondtest.Serve(t, config, b)
	ada := server.Member("ada")

	// What is posted while the bridge is not in the channel is relayed
	// once it is.
	if _, err := ada.Post("general", "while you were out"); err != nil {
		t.Fatal(err)
	}
	close(letJoin)
	<-joined
	expectSent(t, sent, "PRIVMSG #apron :<ada> while you were out")

	// A nick posts as its ghost, with the nick in the bridge's ext.
	say <- ":Alice!a@test PRIVMSG #apron :hello from irc"
	relayed := ada.Message(func(m apron.Message) bool { return m.From.UserID == "irc-bridge:alice" })
	if relayed.Body.Text != "hello from irc" || relayed.From.Name != "Alice" || nickOfExt(t, relayed) != "Alice" {
		t.Fatalf("relayed %+v, ext %s", relayed, relayed.Ext["irc-bridge"])
	}
	// What the ghost posted is not sent back to IRC; what Ada posts is.
	if _, err := ada.Post("general", "hi alice\nhow are you"); err != nil {
		t.Fatal(err)
	}
	expectSent(t, sent, "PRIVMSG #apron :<ada> hi alice")
	expectSent(t, sent, "PRIVMSG #apron :<ada> how are you")

	// Ada claims her nick, and confirms it on IRC: then what the nick
	// says posts as her account.
	notices, err := ada.Command("general", "/irc claim ada_irc")
	if err != nil || len(notices) != 1 {
		t.Fatalf("/irc claim: %v, %v", notices, err)
	}
	code := regexp.MustCompile("`!apron (\\w+)`").FindStringSubmatch(notices[0])
	if code == nil {
		t.Fatalf("no code in %q", notices[0])
	}
	say <- ":ada_irc!a@test PRIVMSG #apron :!apron " + code[1]
	say <- ":ada_irc!a@test PRIVMSG #apron :posted as ada"
	puppeted := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted as ada" })
	if puppeted.From.UserID != "ada" || nickOfExt(t, puppeted) != "ada_irc" {
		t.Fatalf("puppeted %+v, ext %s", puppeted, puppeted.Ext["irc-bridge"])
	}

	// Once she unclaims it, the nick posts as its ghost again.
	if _, err := ada.Command("general", "/irc unclaim ada_irc"); err != nil {
		t.Fatal(err)
	}
	say <- ":ada_irc!a@test PRIVMSG #apron :posted as a ghost"
	ghosted := ada.Message(func(m apron.Message) bool { return m.Body.Text == "posted as a ghost" })
	if ghosted.From.UserID != "irc-bridge:ada_irc" {
		t.Fatalf("after the unclaim %+v", ghosted)
	}
	// Neither went back to IRC, nor did the code.
	if _, err := ada.Post("general", "bye"); err != nil {
		t.Fatal(err)
	}
	expectSent(t, sent, "PRIVMSG #apron :<ada> bye")
}

// nickOfExt is the nick in the bridge's ext of a message.
func nickOfExt(t *testing.T, m apron.Message) string {
	t.Helper()
	var ext struct {
		Nick string `json:"nick"`
	}
	if err := json.Unmarshal(m.Ext["irc-bridge"], &ext); err != nil {
		t.Fatalf("ext %s: %v", m.Ext["irc-bridge"], err)
	}
	return ext.Nick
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

func TestGhostID(t *testing.T) {
	for nick, want := range map[string]string{"Alice": "alice", "[Ada]": "_ada_", "a.b-c": "a.b-c", "-x-": "_x_", "z|w`": "z_w_"} {
		if got := ghostID(nick); got != want {
			t.Errorf("ghostID(%q) = %q, want %q", nick, got, want)
		}
	}
}
