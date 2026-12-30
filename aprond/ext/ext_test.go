package ext_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/ext"
)

func names(set aprond.Set) []string {
	var names []string
	for _, e := range set.Extensions() {
		names = append(names, e.Name())
	}
	return names
}

type named string

func (n named) Name() string               { return string(n) }
func (named) Init(*aprond.Registrar) error { return nil }

func TestDefaults(t *testing.T) {
	if got, want := names(ext.Defaults()), []string{"editors", "settings", "remote"}; !slices.Equal(got, want) {
		t.Fatalf("Defaults() = %v, want %v", got, want)
	}
	// Federation keeps state; the others keep none.
	if a, b := ext.Defaults().Extensions(), ext.Defaults().Extensions(); a[2] == b[2] {
		t.Fatal("Defaults shares its values between calls")
	}
	if set := ext.Minimal(); set.Err() != nil || len(set.Extensions()) != 0 {
		t.Fatalf("Minimal() = %v, %v", names(set), set.Err())
	}
}

// A Set's changes return new Sets, and keep their mistakes for Open.
func TestSet(t *testing.T) {
	base := ext.Defaults()
	for _, c := range []struct {
		set  aprond.Set
		want []string
		errs []string
	}{
		{base.Add(named("weather")), []string{"editors", "settings", "remote", "weather"}, nil},
		{base.Without("remote", "editors"), []string{"settings"}, nil},
		{base.Replace(named("settings")), []string{"editors", "settings", "remote"}, nil},
		{ext.Minimal().Add(named("a"), named("b")).Without("a"), []string{"b"}, nil},
		{base.Add(named("editors")), []string{"editors", "settings", "remote"}, []string{`Add("editors"): the set has an extension named "editors" already`}},
		{base.Without("remot"), []string{"editors", "settings", "remote"}, []string{`Without("remot"): the set has no extension of that name, only editors, settings, remote`}},
		{base.Replace(named("weather")), []string{"editors", "settings", "remote"}, []string{`Replace("weather"): the set has no extension of that name, only editors, settings, remote; Add adds one`}},
		{base.Without("emoji").Add(named("account")).Replace(named("emoji")), []string{"editors", "settings", "remote"}, []string{
			`Without("emoji"): extension "emoji" is fused with the core`, `Add("account"): extension "account" is fused with the core`, `Replace("emoji"): extension "emoji" is fused with the core`,
		}},
		{base.Add(nil), []string{"editors", "settings", "remote"}, []string{"Add: a nil extension"}},
		{aprond.Set{}.Add(named("weather")), []string{"weather"}, []string{"the zero Set, which is not valid: set it to ext.Defaults()"}},
	} {
		if got := names(c.set); !slices.Equal(got, c.want) {
			t.Errorf("names %v, want %v", got, c.want)
		}
		err := c.set.Err()
		if (err == nil) != (len(c.errs) == 0) {
			t.Errorf("%v: Err() = %v, want %q", c.want, err, c.errs)
			continue
		}
		for _, want := range c.errs {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("Err() = %v, without %q", err, want)
			}
		}
	}
	// The base is as it was.
	if got := names(base); !slices.Equal(got, []string{"editors", "settings", "remote"}) || base.Err() != nil {
		t.Fatalf("base changed: %v, %v", got, base.Err())
	}
}

// Open refuses the zero Set, and a Set's mistakes, all at once.
func TestOpenRefusesSet(t *testing.T) {
	config := aprond.DefaultConfig()
	if app, err := aprond.Open(config); err == nil || !strings.Contains(err.Error(), "ext.Minimal()") {
		if app != nil {
			_ = app.Shutdown(t.Context())
		}
		t.Fatalf("Open with the zero Set: %v", err)
	}
	config.Extensions = ext.Defaults().Without("nope").Add(named("editors"))
	if app, err := aprond.Open(config); err == nil || !strings.Contains(err.Error(), `Without("nope")`) || !strings.Contains(err.Error(), `Add("editors")`) {
		if app != nil {
			_ = app.Shutdown(t.Context())
		}
		t.Fatalf("Open with two mistakes: %v", err)
	}
}

// Stock aprond's capabilities, and one turned off.
func TestDefaultsServe(t *testing.T) {
	config := aprond.DefaultConfig()
	config.MaxPrivateRooms = 3
	config.Extensions = ext.Defaults()
	info := aprondtest.Serve(t, config).Guest("Ada").ServerInfo()
	for _, capability := range []string{"ext:editors", "ext:settings", "ext:emoji"} {
		if !info.Has(capability) {
			t.Errorf("capabilities = %v, without %s", info.Capabilities, capability)
		}
	}
	config.Extensions = ext.Defaults().Without("editors")
	info = aprondtest.Serve(t, config).Guest("Ada").ServerInfo()
	if info.Has("ext:editors") || !info.Has("ext:emoji") || !info.Has("ext:settings") {
		t.Errorf("capabilities without editors = %v", info.Capabilities)
	}
	config.Extensions = ext.Minimal()
	info = aprondtest.Serve(t, config).Guest("Ada").ServerInfo()
	if info.Has("ext:editors") || info.Has("ext:settings") || !info.Has("ext:emoji") {
		t.Errorf("capabilities of Minimal = %v", info.Capabilities)
	}
}
