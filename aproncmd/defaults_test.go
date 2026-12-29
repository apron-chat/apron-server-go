package aproncmd_test

import (
	"slices"
	"testing"

	"github.com/apron-chat/apron-server-go/aproncmd"
	"github.com/apron-chat/apron-server-go/aprond"
	"github.com/apron-chat/apron-server-go/aprond/federation"
)

type named string

func (n named) Name() string               { return string(n) }
func (named) Init(*aprond.Registrar) error { return nil }

func TestDefaults(t *testing.T) {
	names := func(extensions []aprond.Extension) []string {
		var out []string
		for _, e := range extensions {
			out = append(out, e.Name())
		}
		return out
	}
	if got := aproncmd.Defaults(); len(got) != 1 || got[0].Name() != federation.Name {
		t.Fatalf("Defaults() = %v, want federation alone", names(got))
	}
	mine := named(federation.Name)
	for _, c := range []struct {
		overrides []aprond.Extension
		want      []string
	}{
		{[]aprond.Extension{named("tz")}, []string{federation.Name, "tz"}},
		{[]aprond.Extension{aprond.Without(federation.Name), named("tz")}, []string{"tz"}},
		{[]aprond.Extension{aprond.Without("emoji")}, []string{federation.Name, "emoji"}},
		{[]aprond.Extension{mine}, []string{federation.Name}},
	} {
		got := aproncmd.Defaults(c.overrides...)
		if !slices.Equal(names(got), c.want) {
			t.Errorf("Defaults(%v) = %v, want %v", names(c.overrides), names(got), c.want)
		}
	}
	if got := aproncmd.Defaults(mine); got[0] != aprond.Extension(mine) {
		t.Fatalf("Defaults(mine)[0] = %T, want the override", got[0])
	}
}
