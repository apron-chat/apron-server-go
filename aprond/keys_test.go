package aprond

import "testing"

// The keys the server keeps for extensions are what earlier versions
// kept, so that a server finds them after an upgrade.
func TestKeyFormats(t *testing.T) {
	for _, k := range [][2]string{
		{extKind("bridge"), "ext/bridge"},
		{grantKey("g1"), "apron:grant/g1"},
		{grantID("wss://owner.example", "ann", "r1"), "M0p5bx0QXUzWXqFPqGSWGX_W"},
		{sentKey("wss://owner.example", "r1"), "apron:sent/kzmPjTsbX22q4GhtCJiaOJJU"},
		{followPartitionKey("rooms"), "apron:follow/rooms"},
		{secretKey("token ada"), "apron:secret/token ada"},
	} {
		if got, want := k[0], k[1]; got != want {
			t.Errorf("key %q, want %q", got, want)
		}
	}
}
