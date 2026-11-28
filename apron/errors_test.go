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
		name     string
		err      error
		delay    time.Duration
		category string
		ok       bool
	}{
		{"constructed", apron.RetryAfter("Slow down", 3*time.Second), 3 * time.Second, "", true},
		{"wrapped", fmt.Errorf("posting: %w", apron.RetryAfter("Slow down", time.Second)), time.Second, "", true},
		{"decoded", decodeError(t, `{"code":-32002,"message":"Posting limit reached","data":{"retry_after":40,"ext":{"limits":"write"}}}`), 40 * time.Second, apron.LimitWrite, true},
		{"fraction", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":0.5}}`), time.Second / 2, "", true},
		{"category of the wrong type", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":2,"ext":{"limits":7}}}`), 2 * time.Second, "", true},
		{"ext of the wrong type", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":2,"ext":"write"}}`), 2 * time.Second, "", true},
		{"no delay", decodeError(t, `{"code":-32002,"message":"m"}`), 0, "", false},
		{"zero delay", decodeError(t, `{"code":-32002,"message":"m","data":{"retry_after":0}}`), 0, "", false},
		{"another code", decodeError(t, `{"code":-32001,"message":"m","data":{"retry_after":2}}`), 0, "", false},
		{"not an apron error", errors.New("m"), 0, "", false},
		{"nil", nil, 0, "", false},
	} {
		delay, category, ok := apron.RetryDelay(c.err)
		if delay != c.delay || category != c.category || ok != c.ok {
			t.Errorf("%s: RetryDelay = %v, %q, %v; want %v, %q, %v", c.name, delay, category, ok, c.delay, c.category, c.ok)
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
	if err := json.Unmarshal([]byte(`{"apron":10,"push":{"relay":`+n+`}}`), &info); err != nil || string(info.Push["relay"]) != n {
		t.Errorf("push %s, %v", info.Push["relay"], err)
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
