// Package media is the extension ext:media (apron's
// extensions/ext_media.md): the server's media origins and file limits,
// in the server frame's ext.media ([Key]), so that a client loads media
// from those origins, and fits a file before it uploads it. A client reads
// them with [Of], and asks a kind of file's [Files] for a type's [Limits]:
//
//	if m, ok := media.Of(info.Ext); ok && info.Has("ext:"+media.Key) {
//		limits, accepted := m.Upload.For("image/png")
//	}
//
// It imports nothing of apron/server, so that a client imports it.
package media

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"mime"
	"net/url"
	"strings"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/internal/core"
)

// Key is the ext key of ext:media, under which the server frame's ext
// carries its media origins and file limits.
const Key = "media"

// Ext is the object under Key in the server frame's ext (the spec's
// Media).
type Ext struct {
	// Origins are the other origins that serve the server's media, each
	// scheme://host[:port], https:, or http: on a loopback host
	// (ValidOrigin). A client may load the og media (§4.8.1) of the
	// server's content from them too; without the extension, it loads
	// media only from the server's origin.
	Origins []string `json:"origins,omitempty"`
	// Upload are the files for upload embeds (§4.8.4), Avatar the images
	// for avatars (§4.8.7), and Emoji the images for custom emoji
	// (ext:emoji). Each nil applies no limit.
	Upload Files `json:"upload,omitempty"`
	Avatar Files `json:"avatar,omitempty"`
	Emoji  Files `json:"emoji,omitempty"`
}

// Files are the limits of a kind of file, by pattern: a MIME type, such
// as "image/png", "type/*", or "*/*", which match without regard to
// case. The server accepts only the types that match a pattern.
type Files map[string]Limits

// Limits are the limits of a file whose type matches a pattern of Files.
// The zero Limits accepts its types without a limit.
type Limits struct {
	// MaxBytes is the largest file, in bytes, past which the server
	// refuses a write with HTTP 413; 0 is no limit.
	MaxBytes int64 `json:"max_bytes,omitzero"`
	// MaxSide is the longest image side, in pixels, after the server
	// scales a larger image down to it, as a client may before it uploads
	// it; 0 is no limit.
	MaxSide int `json:"max_side,omitzero"`
}

// For returns the Limits of a file of contentType, the Content-Type of
// its write (§4.8.3), its parameters ignored: those of the most specific
// pattern that matches it, the type, then type/*, then */*, as limits do
// not combine across patterns. It reports false for a type that no
// pattern matches, which the server refuses with HTTP 415. Nil Files,
// such as a kind of file the server frame gives no limits for, accepts
// every type without a limit.
func (f Files) For(contentType string) (Limits, bool) {
	if f == nil {
		return Limits{}, true
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return Limits{}, false
	}
	kind, _, _ := strings.Cut(mediaType, "/")
	for _, want := range []string{mediaType, kind + "/*", "*/*"} {
		for pattern, limits := range f {
			if strings.EqualFold(pattern, want) {
				return limits, true
			}
		}
	}
	return Limits{}, false
}

// Of reads the object under Key in e, a server frame's ext, and reports
// whether there is one: false for none, and for one that is not an object
// of its fields. Its Origins are only those that are valid (ValidOrigin):
// a client ignores the other entries.
func Of(e apron.Ext) (Ext, bool) {
	var in struct {
		Origins []jsontext.Value `json:"origins"`
		Upload  Files            `json:"upload"`
		Avatar  Files            `json:"avatar"`
		Emoji   Files            `json:"emoji"`
	}
	if !e.Get(Key, &in) {
		return Ext{}, false
	}
	x := Ext{Upload: in.Upload, Avatar: in.Avatar, Emoji: in.Emoji}
	for _, raw := range in.Origins {
		var origin string
		if json.Unmarshal(raw, &origin) == nil && ValidOrigin(origin) {
			x.Origins = append(x.Origins, origin)
		}
	}
	return x, true
}

// ValidOrigin reports whether s is an origin of Ext.Origins:
// scheme://host[:port], https:, or http: on a loopback host.
func ValidOrigin(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || s != u.Scheme+"://"+u.Host {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return core.LoopbackHost(u.Hostname())
	}
	return false
}
