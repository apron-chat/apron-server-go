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
	"bytes"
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
// edited_by is never a request's. The sender's saves, most of them, read
// only the grant, and write nothing when it has no edited_by.
func stamp(_ context.Context, d *aprond.Draft) error {
	if d.By.ID != d.From().ID {
		grant := d.CurrentExt(editorsext.Key)
		if grant == nil {
			// A message without a grant, which an Editor that embeds this
			// one let another save.
			return d.SetExt(editorsext.Ext{EditedBy: d.By.ID})
		}
		return set(d, editorsext.WithEditedBy(apron.Ext{editorsext.Key: grant}, d.By.ID))
	}
	grant := d.Ext(editorsext.Key)
	if grant == nil {
		grant = d.CurrentExt(editorsext.Key)
	}
	if !bytes.Contains(grant, []byte(`"edited_by"`)) && bytes.IndexByte(grant, '\\') < 0 {
		// No edited_by, which a name with an escape might spell.
		return nil
	}
	return set(d, editorsext.WithEditedBy(apron.Ext{editorsext.Key: grant}, ""))
}

// set writes ext.editors of ext, clearing it where ext has none.
func set(d *aprond.Draft, ext apron.Ext) error {
	if value := ext[editorsext.Key]; value != nil {
		return d.SetExt(value)
	}
	return d.SetExt(nil)
}
