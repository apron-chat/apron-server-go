// Package emoji is the extension ext:emoji (apron's
// extensions/ext_emoji.md): custom emoji, images that the server defines,
// and that users write as :name: in reactions and text. The server frame
// carries, under ext.emoji ([Key]), the URL of the catalog ([Ext], read
// with [Of]), which a client fetches when it first needs it: a JSON object
// of each key's [Emoji], a [Catalog]. [ValidKey] is the form of a key.
//
// It imports nothing of apron/server, so that a client imports it.
package emoji

import (
	"net/url"
	"regexp"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// Key is the ext key of ext:emoji, under which the server frame's ext
// carries the catalog's URL.
const Key = "emoji"

// Ext is the object under Key in the server frame's ext (the spec's
// EmojiExt). A server that keeps its emoji private sends it only after
// sign-in, with a catalog URL no one guesses.
type Ext struct {
	// CatalogURL is the catalog, a Catalog: an https: URL, an http: URL
	// on a loopback host, or a data:application/json URL. The server
	// changes it when the catalog changes, and sends a new server frame;
	// a client may keep a catalog for as long as it stays the same.
	CatalogURL string `json:"catalog_url"`
}

// Of reads the object under Key in e, a server frame's ext, and reports
// whether there is one: false for none, and for one whose catalog_url is
// none a client loads (the spec's Catalog), whose keys a client then shows
// as without the extension.
func Of(e apron.Ext) (Ext, bool) {
	var x Ext
	if !e.Get(Key, &x) || !validCatalogURL(x.CatalogURL) {
		return Ext{}, false
	}
	return x, true
}

// validCatalogURL reports whether s is a catalog URL a client loads: https:,
// http: on a loopback host, or data:application/json.
func validCatalogURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return u.Host != ""
	case "http":
		return core.LoopbackHost(u.Hostname())
	case "data":
		mediaType, _, _ := strings.Cut(u.Opaque, ",")
		mediaType, _, _ = strings.Cut(mediaType, ";")
		return strings.EqualFold(mediaType, "application/json")
	}
	return false
}

// Catalog is the catalog at Ext.CatalogURL: the Emoji of each key, such as
// ":partyparrot:". Keys are case-sensitive.
type Catalog map[string]Emoji

// Emoji is a custom emoji in a Catalog (the spec's Emoji). Its fields are
// in the order of their JSON names, as apron.Marshal encodes an object's
// keys, so that a catalog encodes as a map of its members would.
type Emoji struct {
	// Alt is the hover and screen reader text; "" is the key.
	Alt string `json:"alt,omitempty"`
	// Category groups the picker.
	Category string `json:"category,omitempty"`
	// Width and Height, both or neither, are the image's aspect ratio:
	// without both, the emoji is square.
	Height int `json:"height,omitzero"`
	// Hidden is an emoji that is rendered, but not offered in the picker,
	// such as a removed or renamed key that earlier reactions and text
	// still show.
	Hidden bool `json:"hidden,omitzero"`
	// StaticURL is a still copy of an animated image, which a client may
	// show in place of URL, such as when the user prefers reduced motion.
	StaticURL string `json:"static_url,omitempty"`
	// Tags are more words to search by, in any language.
	Tags []string `json:"tags,omitempty"`
	// URL is the image, which follows the rules of avatars (§4.8.7).
	URL   string `json:"url"`
	Width int    `json:"width,omitzero"`
}

// keyPattern is a key's form: ":", a name of one or more of
// [A-Za-z0-9_+-], and ":".
var keyPattern = regexp.MustCompile(`^:[A-Za-z0-9_+-]+:$`)

// ValidKey reports whether key has the form of a custom emoji's key: ":",
// a name of one or more of [A-Za-z0-9_+-], and ":", such as
// ":partyparrot:". A reactions entry of that form refers to the custom
// emoji of that key (the spec's Reactions).
func ValidKey(key string) bool { return keyPattern.MatchString(key) }
