package editors_test

import (
	"encoding/json/v2"
	"testing"

	"github.com/apron-chat/apron-server-go/apron"
	"github.com/apron-chat/apron-server-go/apron/ext/editors"
)

// The spec's messages: Alice's grant, and the snapshot Bob saved, read as
// their Ext, which encode as the examples do.
func TestSpecExample(t *testing.T) {
	for raw, want := range map[string]editors.Ext{
		`{"editors": {"body.text": "mentioned"}}`:                     {Text: editors.Mentioned},
		`{"editors": {"body.text": "mentioned", "edited_by": "bob"}}`: {Text: editors.Mentioned, EditedBy: "bob"},
	} {
		var ext apron.Ext
		if err := json.Unmarshal([]byte(raw), &ext); err != nil {
			t.Fatal(err)
		}
		got, ok := editors.Of(ext)
		if !ok || got != want {
			t.Errorf("%s: Of = %+v, %v", raw, got, ok)
		}
		compact := ext[editors.Key].Clone()
		_ = compact.Compact()
		if again := (apron.Ext{}).With(editors.Key, got); string(again[editors.Key]) != string(compact) {
			t.Errorf("%s: encoded %s", raw, again[editors.Key])
		}
	}
	grant := editors.Ext{Text: editors.Mentioned}
	if !grant.SharesText([]string{"bob", "carol"}, "bob") || grant.SharesText([]string{"carol"}, "bob") {
		t.Error("SharesText of a mentioned grant")
	}
	for _, other := range []editors.Ext{{}, {Text: "everyone"}, {EditedBy: "bob"}} {
		if other.SharesText([]string{"bob"}, "bob") {
			t.Errorf("%+v shares the text", other)
		}
	}
	if got, ok := editors.Of(nil); ok {
		t.Errorf("Of none = %+v", got)
	}
}

// WithEditedBy sets and removes edited_by alone, keeping the keys it does
// not know, and leaves an ext without editors as it is.
func TestWithEditedBy(t *testing.T) {
	for _, c := range []struct {
		ext, userID, want string
	}{
		{`{"editors":{"body.text":"mentioned"},"irc":"x"}`, "bob", `{"editors":{"body.text":"mentioned","edited_by":"bob"},"irc":"x"}`},
		{`{"editors":{"body.text":"mentioned","edited_by":"bob","title":"x"}}`, "", `{"editors":{"body.text":"mentioned","title":"x"}}`},
		{`{"editors":{"edited_by":"bob"},"irc":"x"}`, "", `{"irc":"x"}`},
		{`{"editors":{"edited_by":"bob"}}`, "", `null`},
		{`{"irc":"x"}`, "bob", `{"irc":"x"}`},
		{`{"editors":"mentioned"}`, "bob", `{"editors":"mentioned"}`},
	} {
		var ext apron.Ext
		if err := json.Unmarshal([]byte(c.ext), &ext); err != nil {
			t.Fatal(err)
		}
		got := editors.WithEditedBy(ext, c.userID)
		encoded, _ := apron.Marshal(got)
		if got == nil {
			encoded = []byte("null")
		}
		if string(encoded) != c.want {
			t.Errorf("WithEditedBy(%s, %q) = %s, want %s", c.ext, c.userID, encoded, c.want)
		}
		if again, _ := apron.Marshal(ext); string(again) != c.ext {
			t.Errorf("WithEditedBy modified %s: %s", c.ext, again)
		}
	}
}
