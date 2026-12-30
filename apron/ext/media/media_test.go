package media_test

import (
	"encoding/json/v2"
	"reflect"
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/media"
)

const example = `{"media": {
  "origins": ["https://media.chat.example"],
  "upload": {"image/*": {"max_bytes": 5242880, "max_side": 2048}, "audio/*": {"max_bytes": 10485760}},
  "avatar": {"image/*": {"max_bytes": 262144, "max_side": 512}},
  "emoji": {"image/png": {"max_bytes": 262144}, "image/gif": {"max_bytes": 262144}}
}}`

// The spec's example reads as its Ext, which encodes as the same JSON.
func TestSpecExample(t *testing.T) {
	var ext apron.Ext
	if err := json.Unmarshal([]byte(example), &ext); err != nil {
		t.Fatal(err)
	}
	got, ok := media.Of(ext)
	want := media.Ext{
		Origins: []string{"https://media.chat.example"},
		Upload:  media.Files{"image/*": {MaxBytes: 5242880, MaxSide: 2048}, "audio/*": {MaxBytes: 10485760}},
		Avatar:  media.Files{"image/*": {MaxBytes: 262144, MaxSide: 512}},
		Emoji:   media.Files{"image/png": {MaxBytes: 262144}, "image/gif": {MaxBytes: 262144}},
	}
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("Of = %+v, %v", got, ok)
	}
	encoded, _ := apron.Marshal(apron.Ext{}.With(media.Key, want))
	var a, b any
	_ = json.Unmarshal(encoded, &a)
	_ = json.Unmarshal([]byte(example), &b)
	if !reflect.DeepEqual(a, b) {
		t.Fatalf("encoded %s", encoded)
	}
}

// For takes the most specific pattern alone, without regard to case, and
// nil Files limit nothing.
func TestFor(t *testing.T) {
	files := media.Files{"image/*": {MaxBytes: 100, MaxSide: 10}, "IMAGE/GIF": {MaxBytes: 50}, "*/*": {MaxBytes: 1000}, "text/plain": {}}
	for _, c := range []struct {
		contentType string
		want        media.Limits
		ok          bool
	}{
		{"image/png", media.Limits{MaxBytes: 100, MaxSide: 10}, true},
		{"image/gif", media.Limits{MaxBytes: 50}, true},
		{"Image/GIF", media.Limits{MaxBytes: 50}, true},
		{"audio/ogg", media.Limits{MaxBytes: 1000}, true},
		{"text/plain; charset=utf-8", media.Limits{}, true},
		{"not a type", media.Limits{}, false},
	} {
		if got, ok := files.For(c.contentType); got != c.want || ok != c.ok {
			t.Errorf("For(%q) = %+v, %v", c.contentType, got, ok)
		}
	}
	if _, ok := (media.Files{"image/*": {}}).For("audio/ogg"); ok {
		t.Error("a type no pattern matches is accepted")
	}
	if got, ok := media.Files(nil).For("audio/ogg"); !ok || got != (media.Limits{}) {
		t.Errorf("nil Files: %+v, %v", got, ok)
	}
}

// Of keeps the valid origins alone, and reads nothing that is no object.
func TestOf(t *testing.T) {
	ext := apron.Ext{media.Key: []byte(`{"origins":["https://a.example","http://localhost:8080","http://b.example",7,"https://c.example/path","https://d.example:8443"]}`)}
	if got, ok := media.Of(ext); !ok || !slices.Equal(got.Origins, []string{"https://a.example", "http://localhost:8080", "https://d.example:8443"}) {
		t.Fatalf("Of = %+v, %v", got, ok)
	}
	for _, ext := range []apron.Ext{nil, apron.Ext{}.With(media.Key, "x"), apron.Ext{}.With(media.Key, map[string]any{"upload": []int{1}})} {
		if got, ok := media.Of(ext); ok {
			t.Errorf("Of(%s) = %+v", ext[media.Key], got)
		}
	}
}

func TestValidOrigin(t *testing.T) {
	for origin, want := range map[string]bool{
		"https://media.chat.example": true, "https://media.chat.example:8443": true, "http://127.0.0.1:8080": true, "http://[::1]": true, "http://media.localhost": true,
		"http://media.chat.example": false, "https://media.chat.example/": false, "https://media.chat.example/x": false, "https://media.chat.example?": false,
		"https://media.chat.example#": false, "https://u@media.chat.example": false, "ftp://media.chat.example": false, "media.chat.example": false, "": false,
	} {
		if got := media.ValidOrigin(origin); got != want {
			t.Errorf("ValidOrigin(%q) = %v", origin, got)
		}
	}
}
