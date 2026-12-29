// Package editors is ext:editors (apron's extensions/ext_editors.md,
// package apron/ext/editors) as an aprond extension: a message's sender
// shares the editing of its text with the users it mentions by setting
// ext.editors {"body.text": "mentioned"}. Each user in the current
// body.mentions may then save body.text, and only that: the server keeps
// every other field of the message (aprond.Save.Share), and the extension
// marks such a snapshot with ext.editors.edited_by. Requests do not set
// edited_by, and the sender's save removes it. It is one of aprond's
// defaults (package aprond/ext).
package editors

import (
	"context"
	"encoding/json/jsontext"

	"github.com/apron-chat/apron-server-go/apron"
	editorsext "github.com/apron-chat/apron-server-go/apron/ext/editors"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Extension is ext:editors.
type Extension struct{}

// Name is ext:editors' key.
func (*Extension) Name() string { return editorsext.Key }

// Init advertises ext:editors, which has no value, to every connection,
// and adds the save hook that shares the text.
func (*Extension) Init(r *aprond.Registrar) error {
	r.PrepareSave(prepare)
	return r.AdvertisePublic(nil)
}

// prepare shares the text of another's message whose grant names the
// saver, and stamps edited_by on such a save; it removes edited_by from
// what the sender saves.
func prepare(_ context.Context, s *aprond.Save) {
	if s.Sender != s.By.ID {
		if grant, _ := editorsext.Of(s.Ext); grant.SharesText(s.Mentions, s.By.ID) {
			s.Share()
			set(s, editorsext.WithEditedBy(s.Ext, s.By.ID))
		}
		return
	}
	ext := s.Ext
	if write := s.Write(); write != nil {
		ext = apron.Ext{editorsext.Key: write}
	}
	var value map[string]jsontext.Value
	if ext.Get(editorsext.Key, &value) && value["edited_by"] != nil {
		set(s, editorsext.WithEditedBy(ext, ""))
	}
}

// set writes ext.editors of ext, clearing it where ext has none.
func set(s *aprond.Save, ext apron.Ext) {
	if value := ext[editorsext.Key]; value != nil {
		_ = s.SetExt(value)
	} else {
		_ = s.SetExt(nil)
	}
}
