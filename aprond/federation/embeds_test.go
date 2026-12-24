package federation

import (
	"bytes"
	"encoding/json/v2"
	"image"
	"image/png"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
)

// embeds are a message's embeds, decoded.
func embeds(t *testing.T, m apron.Message) []map[string]any {
	t.Helper()
	list := make([]map[string]any, len(m.Body.Embeds))
	for i, raw := range m.Body.Embeds {
		if err := json.Unmarshal(raw, &list[i]); err != nil {
			t.Fatal(err)
		}
	}
	return list
}

// without is embed without the keys.
func without(embed map[string]any, keys ...string) map[string]any {
	out := make(map[string]any, len(embed))
	for k, v := range embed {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// put PUTs content to a write URL, as a client writes an embed (§4.8.3).
func put(t *testing.T, url, contentType string, content []byte) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode/100 != 2 {
		t.Fatalf("PUT %s: %s", url, response.Status)
	}
}

// post sends a message request of c's with body to room, and returns its
// result.
func post(t *testing.T, c *aprondtest.Client, room string, body map[string]any) apron.MessageResult {
	t.Helper()
	var result apron.MessageResult
	if err := c.Call("message", map[string]any{"room_id": room, "body": body}, &result); err != nil {
		t.Fatal(err)
	}
	return result
}

// The mirror carries each embed of the owner's message as an embed of
// the copy, as the owner sent it, og and the owner's upload url included,
// with embed_ids of its own, and never as text; a save of the owner's
// keeps and removes the same embeds; live text waits until it ends.
func TestEmbedsAreCopied(t *testing.T) {
	t.Parallel()
	w := setUp(t, false)
	result := post(t, w.carol, w.ownerRoom, map[string]any{"text": "Before the fix:", "embeds": []any{
		map[string]any{"kind": "upload", "title": "dots.png"},
		map[string]any{"kind": "iframe", "url": "https://backend.example/term", "height": 300},
		map[string]any{"kind": "html", "html": "<table><tr><td>1</td></tr></table>"},
	}})
	if len(result.Embeds) != 1 {
		t.Fatalf("writes: %+v", result.Embeds)
	}
	var image bytes.Buffer
	if err := png.Encode(&image, imageOf(3, 2)); err != nil {
		t.Fatal(err)
	}
	put(t, result.Embeds[0].WriteURL, "image/png", image.Bytes())
	owner := find(t, w.carol, w.ownerRoom, func(m apron.Message) bool {
		e := embeds(t, m)
		return m.MessageID == result.MessageID && len(e) == 3 && e[0]["url"] != nil
	})
	ownerEmbeds := embeds(t, owner)
	if og, _ := ownerEmbeds[0]["og"].(map[string]any); og["image"] == nil {
		t.Fatalf("the owner's upload has no og.image: %#v", ownerEmbeds[0])
	}
	copied := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool {
		return remoteOf(m.Ext).MessageID == result.MessageID.String() && len(m.Body.Embeds) == 3
	})
	if copied.Body.Text != "Before the fix:" {
		t.Fatalf("the copy's text: %q", copied.Body.Text)
	}
	copyEmbeds := embeds(t, copied)
	for i := range copyEmbeds {
		if copyEmbeds[i]["embed_id"] == nil || !reflect.DeepEqual(without(copyEmbeds[i], "embed_id"), without(ownerEmbeds[i], "embed_id")) {
			t.Fatalf("embed %d: on the owner %#v, on the copy %#v", i, ownerEmbeds[i], copyEmbeds[i])
		}
	}
	if url, _ := copyEmbeds[0]["url"].(string); !strings.HasPrefix(url, w.a.URL) {
		t.Fatalf("the copy's upload is not the owner's file: %q", url)
	}

	// The owner's save that removes the iframe removes it on the copy,
	// which keeps the other two by their embed_ids.
	if err := w.carol.Call("message", map[string]any{"room_id": w.ownerRoom, "message_id": result.MessageID, "body": map[string]any{
		"text": "Before the fix (saved):", "embeds": []any{
			map[string]any{"embed_id": ownerEmbeds[0]["embed_id"], "kind": "upload"},
			map[string]any{"embed_id": ownerEmbeds[2]["embed_id"], "kind": "html", "html": "<p>2</p>"},
		},
	}}, nil); err != nil {
		t.Fatal(err)
	}
	saved := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool {
		return m.MessageID == copied.MessageID && m.Body.Text == "Before the fix (saved):"
	})
	savedEmbeds := embeds(t, saved)
	if len(savedEmbeds) != 2 || savedEmbeds[0]["embed_id"] != copyEmbeds[0]["embed_id"] || savedEmbeds[1]["embed_id"] != copyEmbeds[2]["embed_id"] ||
		savedEmbeds[0]["url"] != copyEmbeds[0]["url"] || savedEmbeds[1]["html"] != "<p>2</p>" {
		t.Fatalf("the saved copy's embeds: %#v, before %#v", savedEmbeds, copyEmbeds)
	}

	// A terminal is carried once its output ends, in output, never its
	// live text's URL.
	result = post(t, w.carol, w.ownerRoom, map[string]any{"text": "Running the tests:", "embeds": []any{
		map[string]any{"kind": "terminal", "title": "make test"},
	}})
	running := find(t, w.bob, w.mirrorRoom, withText("Running the tests:"))
	if len(running.Body.Embeds) != 0 {
		t.Fatalf("the copy carries live text: %#v", embeds(t, running))
	}
	put(t, result.Embeds[0].WriteURL, "", []byte("ok  42 tests\r\n"))
	ended := find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool {
		return m.MessageID == running.MessageID && len(m.Body.Embeds) == 1
	})
	terminal := embeds(t, ended)[0]
	if terminal["kind"] != "terminal" || terminal["title"] != "make test" || terminal["output"] != "ok  42 tests\r\n" || terminal["url"] != nil {
		t.Fatalf("the copy's terminal: %#v", terminal)
	}

	// An append's text reaches the copy in its body, once it ends.
	result = post(t, w.carol, w.ownerRoom, map[string]any{"text": "Plan: ", "embeds": []any{map[string]any{"kind": "append"}}})
	planned := find(t, w.bob, w.mirrorRoom, withText("Plan: "))
	if len(planned.Body.Embeds) != 0 {
		t.Fatalf("the copy carries an append: %#v", embeds(t, planned))
	}
	put(t, result.Embeds[0].WriteURL, "", []byte("roll back."))
	find(t, w.bob, w.mirrorRoom, func(m apron.Message) bool {
		return m.MessageID == planned.MessageID && m.Body.Text == "Plan: roll back." && len(m.Body.Embeds) == 0
	})
}

// imageOf is a blank image w by h.
func imageOf(w, h int) image.Image { return image.NewRGBA(image.Rect(0, 0, w, h)) }
