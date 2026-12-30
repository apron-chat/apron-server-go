package aprond

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Set is the list of extensions a server runs (Config.Extensions), in the
// order Open starts them. A Set is a value that never changes: Add,
// Without, and Replace return a new one, so a Set may be shared, and each
// derived from it is its own.
//
// Most programs start from package aprond/ext's, ext.Defaults() for the
// extensions stock aprond runs or ext.Minimal() for none, and change it:
//
//	ext.Defaults().Add(&weather.Extension{})
//	ext.Defaults().Without("remote")
//	ext.Defaults().Replace(&MyEditors{})
//
// A mistake, such as a name added twice or one the Set does not have, is
// kept with the Set, and Open reports each of them (Err), so a chain of
// changes needs no checks of its own. The zero Set is not valid: Open refuses it,
// so a server runs without the defaults only when its program asks for
// that.
type Set struct {
	extensions []Extension
	errs       []error
	// made is set by NewSet, and by every Set derived from one.
	made bool
}

// NewSet returns a Set of extensions, and of no others, in order. Package
// aprond/ext's Defaults and Minimal are made with it; start from one of
// those instead, unless a program chooses every extension itself.
func NewSet(extensions ...Extension) Set {
	return Set{made: true}.Add(extensions...)
}

// Add returns the Set with extensions after its own. An extension whose
// name the Set has is an error: Replace puts one in another's place.
func (s Set) Add(extensions ...Extension) Set {
	s.extensions = slices.Clone(s.extensions)
	for _, e := range extensions {
		switch name := nameOf(e); {
		case e == nil:
			s = s.fail("Add: a nil extension")
		case nameError(name) != nil:
			s = s.fail("Add(%q): %v", name, nameError(name))
		case s.index(name) >= 0:
			s = s.fail("Add(%q): the set has an extension named %q already; Replace puts one in its place", name, name)
		default:
			s.extensions = append(s.extensions, e)
		}
	}
	return s
}

// Without returns the Set without the extensions named names. A name the
// Set does not have is an error.
func (s Set) Without(names ...string) Set {
	s.extensions = slices.Clone(s.extensions)
	for _, name := range names {
		switch i := s.index(name); {
		case fused(name):
			s = s.fail("Without(%q): %v", name, fusedError(name))
		case i < 0:
			s = s.fail("Without(%q): %s", name, s.has())
		default:
			s.extensions = slices.Delete(s.extensions, i, i+1)
		}
	}
	return s
}

// Replace returns the Set with each of extensions in the place of the
// Set's extension of its name: the name its Name method returns, which a
// struct that embeds an extension promotes. A name the Set does not have
// is an error: Add adds one.
func (s Set) Replace(extensions ...Extension) Set {
	s.extensions = slices.Clone(s.extensions)
	for _, e := range extensions {
		name := nameOf(e)
		switch i := s.index(name); {
		case e == nil:
			s = s.fail("Replace: a nil extension")
		case fused(name):
			s = s.fail("Replace(%q): %v", name, fusedError(name))
		case i < 0:
			s = s.fail("Replace(%q): %s; Add adds one", name, s.has())
		default:
			s.extensions[i] = e
		}
	}
	return s
}

// Extensions returns the Set's extensions, in order, in a slice of the
// caller's own.
func (s Set) Extensions() []Extension { return slices.Clone(s.extensions) }

// Err returns the Set's mistakes, which Open refuses the Set for, each
// one, or nil for none: those of Add, Without, and Replace, two
// extensions that are both an Editor, and a Set that NewSet did not make,
// such as the zero Set.
func (s Set) Err() error {
	errs := slices.Clip(s.errs)
	if !s.made {
		errs = append([]error{errors.New("it is the zero Set, which is not valid: set it to ext.Defaults() of package aprond/ext, the extensions stock aprond runs, or to ext.Minimal() for none of them")}, errs...)
	}
	if _, err := editorOf(s.extensions); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (s Set) index(name string) int {
	return slices.IndexFunc(s.extensions, func(e Extension) bool { return e.Name() == name })
}

// has says that the Set has no extension named name, and which it has.
func (s Set) has() string {
	names := make([]string, len(s.extensions))
	for i, e := range s.extensions {
		names[i] = e.Name()
	}
	if len(names) == 0 {
		return "the set has no extension of that name, and none at all"
	}
	return "the set has no extension of that name, only " + strings.Join(names, ", ")
}

// fail returns the Set with an error, of a slice of its own.
func (s Set) fail(format string, args ...any) Set {
	s.errs = append(slices.Clip(s.errs), fmt.Errorf(format, args...))
	return s
}

func nameOf(e Extension) string {
	if e == nil {
		return ""
	}
	return e.Name()
}
