package editors_test

import (
	"context"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/ext"
	"github.com/apron-chat/apron-server-go/aprond/ext/editors"
)

// isWiki reports whether a room is a wiki, whose messages anyone may
// edit: here, the default room.
func isWiki(roomID string) bool { return roomID == "general" }

// wikiEditors is ext:editors, its name, its Init, and its edited_by, that
// lets anyone edit the text of a message in a wiki too: its CanEdit wraps
// the one it embeds.
type wikiEditors struct{ *editors.Extension }

func (w wikiEditors) CanEdit(ctx context.Context, by aprond.User, m apron.Message) bool {
	return isWiki(m.RoomID) || w.Extension.CanEdit(ctx, by, m)
}

// Wiki is an Editor of its own: anyone may edit the text of a message in a
// wiki, and nobody another's message elsewhere.
type Wiki struct{}

func (*Wiki) Name() string                 { return "wiki" }
func (*Wiki) Init(*aprond.Registrar) error { return nil }

func (*Wiki) CanEdit(_ context.Context, _ aprond.User, m apron.Message) bool {
	return isWiki(m.RoomID)
}

// An extension that embeds ext:editors takes its place, found by the name
// the embedding promotes, and widens who may edit.
func Example_wrap() {
	aproncmd.New(ext.Defaults().Replace(wikiEditors{&editors.Extension{}})).Main()
}

// An Editor of its own replaces ext:editors, which leaves the set: a
// server has one Editor.
func Example_replace() {
	aproncmd.New(ext.Defaults().Without("editors").Add(&Wiki{})).Main()
}
