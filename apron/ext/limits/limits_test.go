package limits_test

import (
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/limits"
)

// The spec's example decodes to its delay and category, and the error a
// server makes with them encodes as the example does.
func TestSpecExample(t *testing.T) {
	const reply = `{"id":"c42","error":{"code":-32002,"message":"Posting limit reached","data":{"retry_after":40,"ext":{"limits":"write"}}}}`
	var frame struct {
		ID    string      `json:"id"`
		Error apron.Error `json:"error"`
	}
	if err := json.Unmarshal([]byte(reply), &frame); err != nil {
		t.Fatal(err)
	}
	if delay, ok := apron.RetryDelay(&frame.Error); !ok || delay != 40*time.Second {
		t.Fatalf("RetryDelay = %v, %v", delay, ok)
	}
	if category, ok := limits.Of(apron.ErrorExt(&frame.Error)); !ok || category != limits.Write {
		t.Fatalf("Of = %q, %v", category, ok)
	}
	frame.Error = apron.Error{Code: apron.CodeRetryAfter, Message: "Posting limit reached", Data: struct {
		RetryAfter int       `json:"retry_after"`
		Ext        apron.Ext `json:"ext"`
	}{40, apron.Ext{}.With(limits.Key, limits.Write)}}
	if got, err := apron.Marshal(frame); err != nil || string(got) != reply {
		t.Fatalf("encoded %s, %v", got, err)
	}
}

// Of knows the three categories alone.
func TestOf(t *testing.T) {
	for _, c := range []limits.Ext{limits.Read, limits.Write, limits.Upload} {
		if got, ok := limits.Of(apron.Ext{}.With(limits.Key, c)); !ok || got != c {
			t.Errorf("Of(%q) = %q, %v", c, got, ok)
		}
	}
	for _, ext := range []apron.Ext{nil, apron.Ext{}.With(limits.Key, "Write"), apron.Ext{}.With(limits.Key, "rooms"), apron.Ext{}.With(limits.Key, 7)} {
		if got, ok := limits.Of(ext); ok {
			t.Errorf("Of(%s) = %q", ext[limits.Key], got)
		}
	}
}

// Counts is the spec's table: write leaves out command, and upload counts
// message and command only with a new upload embed.
func TestCounts(t *testing.T) {
	for _, c := range []struct {
		category limits.Ext
		method   string
		upload   bool
		want     bool
	}{
		{limits.Read, "history", false, true},
		{limits.Read, "room_list", false, true},
		{limits.Read, "message", false, false},
		{limits.Write, "message", false, true},
		{limits.Write, "reactions", false, true},
		{limits.Write, "room_join", false, true},
		{limits.Write, "room_leave", false, true},
		{limits.Write, "room_set", false, true},
		{limits.Write, "command", true, false},
		{limits.Write, "history", false, false},
		{limits.Upload, "message", true, true},
		{limits.Upload, "command", true, true},
		{limits.Upload, "message", false, false},
		{limits.Upload, "reactions", true, false},
		{"other", "message", true, false},
	} {
		if got := c.category.Counts(c.method, c.upload); got != c.want {
			t.Errorf("%q.Counts(%s, %v) = %v", c.category, c.method, c.upload, got)
		}
	}
}
