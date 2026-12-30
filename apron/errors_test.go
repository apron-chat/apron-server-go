package apron_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/apron-chat/apron-server-go/apron"
)

func TestRetryAfterRoundsUpToWholeSeconds(t *testing.T) {
	for wait, want := range map[time.Duration]int64{
		0:                       1,
		-time.Second:            1,
		time.Millisecond:        1,
		time.Second:             1,
		time.Second + 1:         2,
		30 * time.Second:        30,
		90*time.Second + 999999: 91,
	} {
		e := apron.RetryAfter("Slow down", wait)
		data, _ := e.Data.(map[string]any)
		if e.Code != apron.CodeRetryAfter || e.Message != "Slow down" || data["retry_after"] != want {
			t.Errorf("RetryAfter(%v) = %#v, want retry_after %d", wait, e, want)
		}
	}
}

func TestRetryDelay(t *testing.T) {
	for _, c := range []struct {
		name  string
		err   error
		delay time.Duration
		ok    bool
	}{
		{"constructed", apron.RetryAfter("Slow down", 3*time.Second), 3 * time.Second, true},
		{"wrapped", fmt.Errorf("posting: %w", apron.RetryAfter("Slow down", time.Second)), time.Second, true},
		{"decoded", decodeError(t, `{"code":-32002,"message":"Posting limit reached","data":{"retry_after":40,"ext":{"limits":"write"}}}`), 40 * time.Second, true},
		{"fraction", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":0.5}}`), time.Second / 2, true},
		{"ext of the wrong type", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":2,"ext":"write"}}`), 2 * time.Second, true},
		{"a day at most", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":1e9}}`), 24 * time.Hour, true},
		{"no delay", decodeError(t, `{"code":-32002,"message":"m"}`), 0, false},
		{"zero delay", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":0}}`), 0, false},
		{"another code", decodeError(t, `{"code":-32001,"message":"m","data":{"retry_after":2}}`), 0, false},
		{"not an apron error", errors.New("m"), 0, false},
		{"nil", nil, 0, false},
	} {
		delay, ok := apron.RetryDelay(c.err)
		if delay != c.delay || ok != c.ok {
			t.Errorf("%s: RetryDelay = %v, %v; want %v, %v", c.name, delay, ok, c.delay, c.ok)
		}
	}
}

// ErrorExt reads an error's data.ext, decoded or made in Go, wrapped too,
// and nothing else.
func TestErrorExt(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"decoded", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":40,"ext":{"limits":"write"}}}`), `{"limits":"write"}`},
		{"made in Go", fmt.Errorf("x: %w", &apron.Error{Code: apron.CodeDenied, Message: "m", Data: map[string]any{"ext": map[string]any{"access": map[string]string{"kind": "message"}}}}), `{"access":{"kind":"message"}}`},
		{"retry_after of the wrong type", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":"x","ext":{"limits":"read"}}}`), `{"limits":"read"}`},
		{"ext of the wrong type", decodeError(t, `{"code":-32002,"message":"m","data":{"ext":"write"}}`), ""},
		{"no ext", apron.RetryAfter("m", time.Second), ""},
		{"data of the wrong type", decodeError(t, `{"code":-32002,"message":"m","data":[1]}`), ""},
		{"not an apron error", errors.New("m"), ""},
		{"nil", nil, ""},
	} {
		ext := apron.ErrorExt(c.err)
		if got, _ := apron.Marshal(ext); c.want == "" && ext != nil || c.want != "" && string(got) != c.want {
			t.Errorf("%s: ErrorExt = %s, want %s", c.name, got, c.want)
		}
	}
}

func decodeError(t *testing.T, s string) error {
	t.Helper()
	var e apron.Error
	if err := json.Unmarshal([]byte(s), &e); err != nil {
		t.Fatal(err)
	}
	return &e
}

// What a frame carries free-form, an error's data, an auth result's
// extra fields, and the server frame's push, decodes as it arrived:
// numbers keep every digit, integers past 2^53 too, never read as float64.
func TestFreeFormNumbersExact(t *testing.T) {
	const n = `{"at":1724803312050123456,"id":9007199254740993,"x":1.0}`
	var e apron.Error
	if err := json.Unmarshal([]byte(`{"code":-32002,"message":"m","data":`+n+`}`), &e); err != nil {
		t.Fatal(err)
	}
	if data, _ := e.Data.(jsontext.Value); string(data) != n {
		t.Errorf("error data %#v", e.Data)
	}
	if again, _ := apron.Marshal(&e); string(again) != `{"code":-32002,"message":"m","data":`+n+`}` {
		t.Errorf("error encoded again as %s", again)
	}
	var result apron.AuthResult
	if err := json.Unmarshal([]byte(`{"you":{"user_id":"ada"},"options":`+n+`}`), &result); err != nil || string(result.Extra["options"]) != n {
		t.Errorf("auth extra %s, %v", result.Extra["options"], err)
	}
	var info apron.ServerInfo
	if err := json.Unmarshal([]byte(`{"apron":11,"push":{"webhook":`+n+`}}`), &info); err != nil || string(info.Push["webhook"]) != n {
		t.Errorf("push %s, %v", info.Push["webhook"], err)
	}
}

// An error is its code's sentinel to errors.Is, wrapped too, whatever its
// message, and a code has its name.
func TestErrorIs(t *testing.T) {
	err := fmt.Errorf("saving: %w", apron.Denied("Only the author may edit"))
	if !errors.Is(err, apron.ErrDenied) || errors.Is(err, apron.ErrInvalidParams) || errors.Is(errors.New("x"), apron.ErrDenied) {
		t.Error("errors.Is of an error's code")
	}
	if apron.CodeName(apron.CodeRetryAfter) != "retry_after" || apron.CodeName(-1) != "-1" {
		t.Error("CodeName")
	}
}

// DecodeData reads an error's data into a type of the caller's, as it
// arrived for one decoded, with every digit, and as it encodes for one
// made in Go; without data it is an error. A nil *Error is none of the
// sentinels.
func TestDecodeData(t *testing.T) {
	type data struct {
		Count int64  `json:"count"`
		Field string `json:"field"`
	}
	var decoded apron.Error
	if err := json.Unmarshal([]byte(`{"code":-32602,"message":"bad","data":{"count":9007199254740993,"field":"body"}}`), &decoded); err != nil {
		t.Fatal(err)
	}
	var got data
	if err := decoded.DecodeData(&got); err != nil || got != (data{Count: 9007199254740993, Field: "body"}) {
		t.Fatalf("decoded: %+v, %v", got, err)
	}
	made := &apron.Error{Code: apron.CodeInvalidParams, Data: map[string]any{"field": "room_id"}}
	if err := made.DecodeData(&got); err != nil || got.Field != "room_id" {
		t.Fatalf("made in Go: %+v, %v", got, err)
	}
	var none *apron.Error
	if (&apron.Error{}).DecodeData(&got) == nil || none.DecodeData(&got) == nil || errors.Is(none, apron.ErrDenied) {
		t.Fatal("an error without data, or nil")
	}
}

// The zero MessageRef, Mute, and IdleReport are none, as a request or a
// message without one has.
func TestOptionalStructsIsZero(t *testing.T) {
	var noRef, ref = apron.MessageRef{}, apron.MessageRef{MessageID: 1}
	if !noRef.IsZero() || ref.IsZero() {
		t.Error("MessageRef")
	}
	var noMute, mute = apron.Mute{}, apron.MuteFor(0)
	if !noMute.IsZero() || mute.IsZero() {
		t.Error("Mute")
	}
	var noIdle, idle = apron.IdleReport{}, apron.IdleReport{Attention: apron.Attended}
	if !noIdle.IsZero() || idle.IsZero() {
		t.Error("IdleReport")
	}
}
