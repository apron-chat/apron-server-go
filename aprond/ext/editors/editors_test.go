package editors_test

import (
	"strings"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	editorsext "github.com/apron-chat/apron-server-go/apron/ext/editors"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/aprondtest"
	"github.com/apron-chat/apron-server-go/aprond/ext"
	"github.com/apron-chat/apron-server-go/aprond/ext/editors"
)

// hidden wraps an extension without embedding its type, which hides its
// CanEdit: it is no Editor.
type hidden struct{ aprond.Extension }

// Who may edit Alice's messages: one in the wiki without a grant, and one
// elsewhere whose grant names Bob, with each set; and who the snapshot
// says saved it.
func TestWrapAndReplace(t *testing.T) {
	for _, c := range []struct {
		name               string
		set                aprond.Set
		wiki, grant        bool
		stamps, advertised bool
	}{
		{"defaults", ext.Defaults(), false, true, true, true},
		{"wrap", ext.Defaults().Replace(wikiEditors{&editors.Extension{}}), true, true, true, true},
		{"wrap a nil pointer", ext.Defaults().Replace(wikiEditors{}), true, true, true, true},
		{"replace", ext.Defaults().Without("editors").Add(&Wiki{}), true, false, false, false},
		{"hidden", ext.Defaults().Replace(hidden{&editors.Extension{}}), false, false, false, true},
		{"minimal", ext.Minimal(), false, false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			config := aprond.DefaultConfig()
			config.Extensions = c.set
			server := aprondtest.Serve(t, config)
			alice, bob := server.Guest("Alice"), server.Guest("Bob")
			alice.Extension = editorsext.Key // WithExt's
			if got := alice.ServerInfo().Has("ext:editors"); got != c.advertised {
				t.Errorf("ext:editors advertised: %v", got)
			}
			other, err := alice.CreateRoom("Elsewhere", false)
			if err != nil {
				t.Fatal(err)
			}
			grant := []aprond.PostOption{aprond.Mention(bob.UserID), aprond.WithExt(editorsext.Ext{Text: editorsext.Mentioned})}
			for _, m := range []struct {
				room    string
				options []aprond.PostOption
				may     bool
			}{{"general", nil, c.wiki}, {other, grant, c.grant}} {
				id, err := alice.Post(m.room, "draft", m.options...)
				if err != nil {
					t.Fatal(err)
				}
				err = bob.Edit(m.room, id, "edited")
				if (err == nil) != m.may {
					t.Fatalf("Bob's edit in %s: %v, want allowed %v", m.room, err, m.may)
				}
				if err != nil {
					continue
				}
				edited := alice.Message(func(got apron.Message) bool { return got.MessageID == id && got.Body.Text == "edited" })
				if grant, _ := editorsext.Of(edited.Ext); (grant.EditedBy == bob.UserID) != c.stamps {
					t.Errorf("in %s, ext %s, want stamped %v", m.room, edited.Ext, c.stamps)
				}
			}
		})
	}
}

// A set of two Editors does not open, and says how to keep one.
func TestTwoEditors(t *testing.T) {
	config := aprond.DefaultConfig()
	config.Extensions = ext.Defaults().Add(&Wiki{})
	app, err := aprond.Open(config)
	if err == nil {
		_ = app.Shutdown(t.Context())
		t.Fatal("two Editors opened")
	}
	if msg := err.Error(); !strings.Contains(msg, "editors and wiki") || !strings.Contains(msg, "Set.Replace") || !strings.Contains(msg, `Set.Without("editors")`) {
		t.Fatalf("Open: %v", err)
	}
}
