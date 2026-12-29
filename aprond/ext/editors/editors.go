// Package editors is ext:editors (apron's extensions/ext_editors.md,
// package apron/ext/editors) as an aprond extension: a message's sender
// shares the editing of its text with the users it mentions by setting
// ext.editors {"body.text": "mentioned"}. Each user in the current
// body.mentions may then save body.text, and only that: the extension is
// the server's aprond.Editor, and the server keeps every other field of
// the message. The extension marks such a snapshot with
// ext.editors.edited_by, which requests do not set, and which the
// sender's save removes. It is one of aprond's defaults (package
// aprond/ext).
//
// An extension of your own may keep this one, its name, its Init, and its
// edited_by, and widen or narrow who may edit: embed a *Extension, and
// define a CanEdit that calls this one's, or not; put it in this one's
// place with Set.Replace, which finds this one by the name the embedding
// promotes. Or it may be another Editor, of its own name, in a Set
// without this one. The examples show both.
package editors

import (
	"context"

	"github.com/apron-chat/apron-server-go/apron"
	editorsext "github.com/apron-chat/apron-server-go/apron/ext/editors"
	"github.com/apron-chat/apron-server-go/aprond"
)

// Extension is ext:editors. Its methods take a pointer, and read nothing
// of it: a struct that embeds a *Extension has them, nil too.
type Extension struct{}

// Name is ext:editors' key.
func (*Extension) Name() string { return editorsext.Key }

// Init advertises ext:editors, which has no value, to every connection,
// and adds the filter that marks who saved a message (stamp).
func (*Extension) Init(r *aprond.Registrar) error {
	r.FilterMessage(stamp)
	return r.AdvertisePublic(nil)
}

// CanEdit reports whether m's ext.editors shares its text with the users
// m mentions, and m mentions by: the user who saves another's message.
func (*Extension) CanEdit(_ context.Context, by aprond.User, m apron.Message) bool {
	grant, _ := editorsext.Of(m.Ext)
	return grant.SharesText(m.Body.Mentions, by.ID)
}

// stamp writes ext.editors of each message saved: the message's grant,
// with edited_by naming who saved it when that is not its sender, and
// without edited_by when it is. What the sender's request writes there is
// the grant; what another's request writes is ignored (aprond.Editor), and
// edited_by is never a request's. It writes nothing where that leaves the
// value as the save would.
func stamp(_ context.Context, d *aprond.Draft) error {
	by, write := "", d.Ext(editorsext.Key)
	if d.By.ID != d.From.ID {
		by = d.By.ID
	}
	var ext apron.Ext
	if by == "" && write != nil {
		ext = apron.Ext{editorsext.Key: write}
	} else {
		// The grant is the message's, as the save found it.
		current, _ := d.Current()
		ext = current.Ext
	}
	stamped := editorsext.WithEditedBy(ext, by)
	if by != "" && ext[editorsext.Key] == nil {
		// Another's save of a message without a grant, which an Editor
		// that embeds this one let them make.
		stamped = apron.Ext{}.With(editorsext.Key, editorsext.Ext{EditedBy: by})
	}
	switch value := stamped[editorsext.Key]; {
	case by == "" && string(value) == string(ext[editorsext.Key]):
		// What the sender saves has no edited_by already.
		return nil
	case value == nil:
		return d.SetExt(nil)
	default:
		return d.SetExt(value)
	}
}
