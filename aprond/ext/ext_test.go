package ext_test

import (
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/ext"
)

func names(extensions []aprond.Extension) []string {
	var names []string
	for _, e := range extensions {
		names = append(names, e.Name())
	}
	return names
}

func TestDefaults(t *testing.T) {
	all := []string{"account", "editors", "emoji", "settings", "remote"}
	if got := names(ext.Defaults()); !slices.Equal(got, all) {
		t.Fatalf("Defaults() = %v, want %v", got, all)
	}
	// Federation keeps state; the others keep none.
	if a, b := ext.Defaults(), ext.Defaults(); a[4] == b[4] {
		t.Fatal("Defaults shares its values between calls")
	}
	for _, c := range []struct {
		without, want []string
	}{
		{nil, all},
		{[]string{"remote"}, []string{"account", "editors", "emoji", "settings"}},
		{[]string{"emoji", "account", "unknown"}, []string{"editors", "settings", "remote"}},
		{all, nil},
	} {
		if got := names(ext.DefaultsWithout(c.without...)); !slices.Equal(got, c.want) {
			t.Errorf("DefaultsWithout(%v) = %v, want %v", c.without, got, c.want)
		}
	}
}

// Stock aprond's capabilities, and one turned off.
func TestDefaultsServe(t *testing.T) {
	config := aprond.DefaultConfig()
	config.MaxPrivateRooms = 3
	info := aprondtest.Serve(t, config, ext.Defaults()...).Guest("Ada").ServerInfo()
	for _, capability := range []string{"ext:editors", "ext:settings", "ext:emoji"} {
		if !info.Has(capability) {
			t.Errorf("capabilities = %v, without %s", info.Capabilities, capability)
		}
	}
	info = aprondtest.Serve(t, config, ext.DefaultsWithout("editors", "emoji")...).Guest("Ada").ServerInfo()
	if info.Has("ext:editors") || info.Has("ext:emoji") || !info.Has("ext:settings") {
		t.Errorf("capabilities without editors and emoji = %v", info.Capabilities)
	}
}
