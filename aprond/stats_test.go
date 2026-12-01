package aprond

import (
	"encoding/json"
	"testing"
)

// Stats counts the users and connections signed in now, each user once,
// the connections not, the bots' Sessions, the rooms, and the push
// deliveries by kind, with the engine's counts.
func TestStats(t *testing.T) {
	var bot *Bot
	config := extensionConfig(testExtension{"helper", func(r *Registrar) error {
		var err error
		bot, err = r.Bot("helper", BotOptions{Name: "Helper"})
		return err
	}})
	config.AllowInsecurePush = true
	app, httpServer := newTestServer(t, config)
	relay := newMemoryRelay(t, app)

	a := dialTestClient(t, httpServer)
	dialRaw(t, httpServer)
	// Two Sessions of one bot are one user.
	if _, err := bot.Conn(); err != nil {
		t.Fatal(err)
	}
	if _, err := bot.Connect(SessionOptions{}); err != nil {
		t.Fatal(err)
	}
	carol := addAccount(t, app, "carol", a)
	addPush(app, carol, pushRegistration{URL: relay.URL + "/ok", Triggers: triggerJoined})
	addPush(app, carol, pushRegistration{URL: relay.URL + "/gone", Triggers: triggerJoined})
	save(t, a, "first", map[string]any{"body": map[string]any{"text": "one"}})
	if got := relay.pushes(t, app, a); len(got) != 2 {
		t.Fatalf("pushes %v", got)
	}

	got := app.Stats()
	if got.Users != 2 || got.SignedIn != 3 || got.NotSignedIn != 1 || got.Sessions != 2 || got.Rooms != app.rooms.Len() || got.Rooms == 0 {
		t.Fatalf("got %+v", got)
	}
	if want := (PushStats{Sent: 1, Failed: 1}); got.Pushes["webpush"] != want || got.Pushes["webhook"] != (PushStats{}) || len(got.Pushes) != 2 {
		t.Fatalf("pushes %+v, want webpush %+v", got.Pushes, want)
	}
	// The engine counts the network connections, and the Sessions as
	// Local ones.
	if e := got.Engine; e.Network != 2 || e.Local != 2 || e.Opened != 4 || e.Requests == 0 {
		t.Fatalf("engine %+v", e)
	}
	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	_ = json.Unmarshal(encoded, &fields)
	for _, name := range []string{"users", "signed_in", "not_signed_in", "sessions", "remote_users", "rooms", "pushes", "engine"} {
		if _, ok := fields[name]; !ok {
			t.Errorf("%s has no %s", encoded, name)
		}
	}

	userID := a.userID
	_ = a.ws.CloseNow()
	waitDisconnected(t, app, userID)
	if got := app.Stats(); got.Users != 1 || got.SignedIn != 2 || got.NotSignedIn != 1 {
		t.Fatalf("once the guest left got %+v", got)
	}
}
