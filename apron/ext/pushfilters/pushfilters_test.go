package pushfilters_test

import (
	"encoding/json/v2"
	"reflect"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/pushfilters"
)

// The spec's push_register reads as its Ext, which encodes as the same
// JSON, its keys in the order apron.Marshal writes them.
func TestSpecExample(t *testing.T) {
	const params = `{
		"kind": "webhook", "url": "https://bot.example/apron", "triggers": ["reactions"],
		"ext": {"push_filters": {"reactions": {"emojis": ["📣"], "emojis_on_mine": ["👍", "👎", "🥷"], "all_public_rooms": true}}}
	}`
	var p struct {
		Ext apron.Ext `json:"ext"`
	}
	if err := json.Unmarshal([]byte(params), &p); err != nil {
		t.Fatal(err)
	}
	got, ok := pushfilters.Of(p.Ext)
	want := pushfilters.Ext{Reactions: pushfilters.Reactions{Emojis: []string{"📣"}, EmojisOnMine: []string{"👍", "👎", "🥷"}, AllPublicRooms: true}}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("Of = %+v, %v", got, ok)
	}
	if again := (apron.Ext{}).With(pushfilters.Key, got); string(again[pushfilters.Key]) != `{"reactions":{"all_public_rooms":true,"emojis":["📣"],"emojis_on_mine":["👍","👎","🥷"]}}` {
		t.Fatalf("encoded %s", again[pushfilters.Key])
	}
	if none := (apron.Ext{}).With(pushfilters.Key, pushfilters.Ext{}); string(none[pushfilters.Key]) != `{}` {
		t.Fatalf("no filter encoded as %s", none[pushfilters.Key])
	}
	for _, ext := range []apron.Ext{nil, apron.Ext{}.With(pushfilters.Key, "x"), apron.Ext{}.With(pushfilters.Key, map[string]any{"reactions": map[string]any{"emojis": "📣"}})} {
		if got, ok := pushfilters.Of(ext); ok {
			t.Errorf("Of(%s) = %+v", ext[pushfilters.Key], got)
		}
	}
}
