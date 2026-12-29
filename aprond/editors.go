package aprond

import (
	"context"
	"encoding/json/jsontext"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/editors"
	"github.com/apron-chat/apron-server-go/aprond/internal/roomlog"
)

// ext:editors (apron's extensions/ext_editors.md, package apron/ext/editors)
// lets a message's sender share the editing of its text with the users it
// mentions. The sender sets ext.editors {"body.text": "mentioned"}; each
// user in the current body.mentions may then save body.text, and only
// that. The server keeps every other field of the current snapshot, ext
// included, and marks such a snapshot with ext.editors.edited_by
// (editors.WithEditedBy).

// shareEditors is ext:editors' save hook (Registrar.PrepareSave): it
// shares the text of another's message whose grant names the saver, and
// stamps edited_by on such a save; requests do not set edited_by, and the
// sender's save removes it.
func shareEditors(_ context.Context, s *Save) {
	if s.Sender != s.By.ID {
		if grant, _ := editors.Of(s.Ext); grant.SharesText(s.Mentions, s.By.ID) {
			s.Share()
			setEditors(s, editors.WithEditedBy(s.Ext, s.By.ID))
		}
		return
	}
	ext := s.Ext
	if write := s.Write(); write != nil {
		ext = apron.Ext{editors.Key: write}
	}
	var value map[string]jsontext.Value
	if ext.Get(editors.Key, &value) && value["edited_by"] != nil {
		setEditors(s, editors.WithEditedBy(ext, ""))
	}
}

// setEditors writes ext.editors of ext, clearing it where ext has none.
func setEditors(s *Save, ext apron.Ext) {
	if value := ext[editors.Key]; value != nil {
		_ = s.SetExt(value)
	} else {
		_ = s.SetExt(nil)
	}
}

// sharedTextBody is the body of a save of only body.text: the current
// snapshot's body, with the text that the request carries, or none when it
// carries none.
func sharedTextBody(current *roomlog.Message, request apron.Body) apron.Body {
	var body apron.Body
	if current.Body != nil {
		body = cloneBody(current.Body.Body)
	}
	if request.Has(apron.BodyText) {
		body.Text = request.Text
		body.Include(apron.BodyText)
	} else {
		body.Omit(apron.BodyText)
	}
	return body
}
