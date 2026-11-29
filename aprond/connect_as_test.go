package aprond

import (
	"context"
	"testing"
	"time"
)

// An extension connects as an account, and what the session posts is the
// account's; it connects as no guest, bot, or unknown user_id.
func TestConnectAs(t *testing.T) {
	var host *Host
	config := extensionConfig(testExtension{"bridge", func(r *Registrar) error {
		host = r.Host
		_, err := r.Bot("helper", BotOptions{})
		return err
	}})
	config.WebAuthn = testWebAuthn(t)
	_, httpServer := newTestServer(t, config)
	person, _ := dialOrigin(t, httpServer, testPasskeyOrigin)
	registered := registerTestPasskey(t, person, newTestAuthenticator(t))
	userID := registered["you"].(map[string]any)["user_id"].(string)
	person.drain(t)
	guest := dialTestClient(t, httpServer)
	person.drain(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	session, err := host.ConnectAs(userID, SessionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if session.UserID() != userID {
		t.Fatalf("connected as %q", session.UserID())
	}
	id, err := session.Post(ctx, "general", "from elsewhere", WithExt(map[string]any{"ts": "1"}))
	if err != nil {
		t.Fatal(err)
	}
	got := person.notification(t, "message")
	from, _ := got["from"].(map[string]any)
	ext, _ := got["ext"].(map[string]any)
	if got["message_id"] != id.String() || from["user_id"] != userID || ext["bridge"] == nil {
		t.Fatalf("the person got %#v", got)
	}

	for _, other := range []string{guest.userID, "helper", "nobody"} {
		if s, err := host.ConnectAs(other, SessionOptions{}); err == nil {
			s.Close()
			t.Fatalf("connected as %s", other)
		}
	}
}
