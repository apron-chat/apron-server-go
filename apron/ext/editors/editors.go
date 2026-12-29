// Package editors is the extension ext:editors (apron's
// extensions/ext_editors.md): the sender of a message shares the editing
// of its text with the users it mentions, such as a list that the people
// in it keep up to date. The sender grants it in the message's
// ext.editors ([Key], an [Ext]); the server marks a snapshot that another
// user saved with that user's user_id ([WithEditedBy]), which a client
// shows with the message, such as "edited by Bob":
//
//	params.Ext = apron.Ext{}.With(editors.Key, editors.Ext{Text: editors.Mentioned})
//	...
//	if x, ok := editors.Of(m.Ext); ok && x.EditedBy != "" {
//		// show "edited by" x.EditedBy
//	}
//
// It imports nothing of apron/server, so that a client imports it.
package editors

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"maps"
	"slices"

	"github.com/apron-chat/apron-server-go/apron"
)

// Key is the ext key of ext:editors, under which a message's ext carries
// its grant.
const Key = "editors"

// Mentioned is the one value of a grant: each user in the message's
// current body.mentions may save the field.
const Mentioned = "mentioned"

// Ext is the object under Key in a message's ext (the spec's Editors).
// Each key but edited_by is the path of a client field of the message
// (§3.5), whose value says who else may save it; body.text, with
// Mentioned, is the only one that shares anything. A key or value that
// is not known shares nothing.
type Ext struct {
	// Text is the grant of body.text: Mentioned, or "" for none.
	Text string `json:"body.text,omitempty"`
	// EditedBy is set by the server alone: the user_id of who saved this
	// snapshot, when not the sender. The server ignores it in requests.
	EditedBy string `json:"edited_by,omitempty"`
}

// Of reads the object under Key in e, a message's ext, and reports
// whether there is one: false for none, and for one that is not an
// object of its fields.
func Of(e apron.Ext) (Ext, bool) {
	var x Ext
	if !e.Get(Key, &x) {
		return Ext{}, false
	}
	return x, true
}

// SharesText reports whether x lets userID, who is not the message's
// sender, save body.text of a message whose current body.mentions are
// mentions: x grants it to Mentioned, and mentions has userID. Such a
// save changes body.text alone: the server keeps every other field of the
// current snapshot, ext included.
func (x Ext) SharesText(mentions []string, userID string) bool {
	return x.Text == Mentioned && slices.Contains(mentions, userID)
}

// editedBy is EditedBy's JSON name.
const editedBy = "edited_by"

// WithEditedBy returns a message's ext e with ext.editors.edited_by set
// to userID, or removed when userID is "", as the server does: it sets it
// on a save by a user other than the sender, removes it on the sender's
// saves, and ignores it in requests. It keeps the editors object's other
// keys, those it does not know too, and leaves an ext without an editors
// object as it is; e is not modified. An editors object left with no key
// is removed, and an ext with none, nil.
func WithEditedBy(e apron.Ext, userID string) apron.Ext {
	var editors map[string]jsontext.Value
	if !e.Get(Key, &editors) || editors == nil {
		return e
	}
	if _, had := editors[editedBy]; !had && userID == "" {
		return e
	}
	delete(editors, editedBy)
	if userID != "" {
		editors[editedBy], _ = json.Marshal(userID)
	}
	e = maps.Clone(e)
	if len(editors) == 0 {
		delete(e, Key)
		if len(e) == 0 {
			return nil
		}
		return e
	}
	encoded, err := apron.Marshal(editors)
	if err != nil {
		return e
	}
	e[Key] = encoded
	return e
}
