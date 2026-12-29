// Package pronouns is ext:pronouns, a small custom extension: the
// pronouns people show beside their name, such as "she/her", under
// ext.pronouns of their user objects (§4.13). A client sets them with me,
// and reads anyone's with Of.
//
// It follows apron/ext's convention, as an extension of your own would:
// Key, Ext, and Of, and it imports apron alone, so that clients use it too.
package pronouns

import (
	"unicode/utf8"

	"github.com/apron-chat/apron-server-go/apron"
)

// Key is the ext key, and the capability is "ext:" + Key, which a server
// that offers the extension lists in its server frame (ServerInfo.Has).
const Key = "pronouns"

// MaxText is the most characters Text may have.
const MaxText = 40

// Ext is the object under Key in a user's ext. A client sets it with me,
// as apron.Ext{}.With(Key, Ext{Text: "she/her"}), and clears it with the
// zero Ext, which encodes as {} and so removes the key (§4.13).
type Ext struct {
	// Text is free text, 1 to MaxText characters.
	Text string `json:"text,omitempty"`
}

// Valid reports whether p follows the extension's rule: Text has 1 to
// MaxText characters.
func (p Ext) Valid() bool {
	n := utf8.RuneCountInString(p.Text)
	return 1 <= n && n <= MaxText
}

// Of reads the pronouns in a user's ext e, and reports whether there are
// any: false for none, and for a value that is not a valid Ext, which a
// client shows as none.
func Of(e apron.Ext) (Ext, bool) {
	var p Ext
	if !e.Get(Key, &p) || !p.Valid() {
		return Ext{}, false
	}
	return p, true
}
