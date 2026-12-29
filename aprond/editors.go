package aprond

import (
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

// sharesText reports whether userID, who is not its sender, may save the
// body.text of the message whose current snapshot is snapshot: never
// where an extension replaces ext:editors.
func (s *Server) sharesText(snapshot *roomlog.Message, userID string) bool {
	if snapshot.Deleted || !s.builtin(editors.Key) {
		return false
	}
	grant, _ := editors.Of(snapshot.Ext)
	return grant.SharesText(snapshot.Mentions(), userID)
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
