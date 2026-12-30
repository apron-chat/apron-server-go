package settings_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/settings"
)

// The spec's example reads as its Ext, which encodes as the example does.
func TestSpecExample(t *testing.T) {
	const example = `{"settings": {"read_cursors": true, "read_receipts": "private", "private_rooms": 10}}`
	var ext apron.Ext
	if err := json.Unmarshal([]byte(example), &ext); err != nil {
		t.Fatal(err)
	}
	got, ok := settings.Of(ext)
	want := settings.Ext{ReadCursors: settings.ReadCursorsOn, ReadReceipts: settings.ReadReceiptsPrivate, PrivateRooms: 10}
	if !ok || got != want || !got.KeepsReadCursors() {
		t.Fatalf("Of = %+v, %v", got, ok)
	}
	if again := (apron.Ext{}).With(settings.Key, got); string(again[settings.Key]) != `{"read_cursors":true,"read_receipts":"private","private_rooms":10}` {
		t.Fatalf("encoded %s", again[settings.Key])
	}
}

// Each setting encodes as the spec writes it, its default left out, and
// reads back the same.
func TestRoundTrip(t *testing.T) {
	for want, encoded := range map[settings.Ext]string{
		{}:                `{}`,
		{PrivateRooms: 3}: `{"private_rooms":3}`,
		{ReadCursors: settings.ReadCursorsOff, ReadReceipts: settings.ReadReceiptsOff}: `{"read_cursors":false,"read_receipts":false}`,
	} {
		ext := apron.Ext{}.With(settings.Key, want)
		if string(ext[settings.Key]) != encoded {
			t.Errorf("%+v encoded as %s, want %s", want, ext[settings.Key], encoded)
		}
		if got, ok := settings.Of(ext); !ok || got != want {
			t.Errorf("%s read as %+v, %v", encoded, got, ok)
		}
	}
	if x, _ := settings.Of(apron.Ext{settings.Key: []byte(`{"read_cursors":false}`)}); x.KeepsReadCursors() {
		t.Error("read_cursors: false keeps them")
	}
	if x, ok := settings.Of(apron.Ext{settings.Key: []byte(`{"read_receipts":"public"}`)}); !ok || x.ReadReceipts != settings.ReadReceiptsDefault {
		t.Errorf("an unknown read_receipts read as %+v, %v", x, ok)
	}
	for _, raw := range []string{`"x"`, `{"read_cursors":"no"}`, `{"read_receipts":true}`, `{"private_rooms":"3"}`} {
		if x, ok := settings.Of(apron.Ext{settings.Key: []byte(raw)}); ok {
			t.Errorf("%s read as %+v", raw, x)
		}
	}
	if x, ok := settings.Of(nil); ok {
		t.Errorf("none read as %+v", x)
	}
}
