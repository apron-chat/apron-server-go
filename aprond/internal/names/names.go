// Package names cleans the display names users ask for (PROTOCOL.md §3.3).
package names

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/apron-chat/apron-server-go/aprond/internal/emoji"
)

const (
	nonJoiner = '\u200C'
	joiner    = '\u200D'
	textStyle = '\uFE0E'
	emojiForm = '\uFE0F'
)

// maxRaw is how many characters of a name are read, well past any name
// limit, so that a frame full of combining marks costs little.
const maxRaw = 2048

// dropped holds the characters a name always drops: controls, format
// characters such as bidirectional overrides, private use, surrogates,
// unassigned code points, line and paragraph separators, and those that
// show nothing (Default_Ignorable_Code_Point: Hangul fillers and the like).
// Shapers are judged apart, by what stands beside them.
var dropped = []*unicode.RangeTable{
	unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs, unicode.Cn, unicode.Zl, unicode.Zp,
	unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector,
}

// shapers holds the joiners, variation selectors and tags: invisible by
// themselves, and kept only where shapes says so.
var shapers = &unicode.RangeTable{
	R16: []unicode.Range16{
		{Lo: 0x180B, Hi: 0x180F, Stride: 1},
		{Lo: nonJoiner, Hi: joiner, Stride: 1},
		{Lo: textStyle, Hi: emojiForm, Stride: 1},
	},
	R32: []unicode.Range32{
		{Lo: 0xE0020, Hi: 0xE007F, Stride: 1},
		{Lo: 0xE0100, Hi: 0xE01EF, Stride: 1},
	},
}

// viramas holds the viramas of the Indic scripts, after which a joiner or
// non-joiner picks how the letters are drawn.
var viramas = []rune{0x094D, 0x09CD, 0x0A4D, 0x0ACD, 0x0B4D, 0x0BCD, 0x0C4D, 0x0CCD, malayalamVirama, 0x0DCA}

const malayalamVirama = 0x0D4D

// unjoined holds the Arabic-script letters that never join the letter after
// them, so that a non-joiner after one shows nothing.
var unjoined = &unicode.RangeTable{R16: []unicode.Range16{
	{Lo: 0x0621, Hi: 0x0625, Stride: 1},
	{Lo: 0x0627, Hi: 0x0629, Stride: 2},
	{Lo: 0x062F, Hi: 0x0632, Stride: 1},
	{Lo: 0x0648, Hi: 0x0648, Stride: 1},
	{Lo: 0x0671, Hi: 0x0673, Stride: 1},
	{Lo: 0x0675, Hi: 0x0677, Stride: 1},
	{Lo: 0x0688, Hi: 0x0699, Stride: 1},
	{Lo: 0x06C0, Hi: 0x06C0, Stride: 1},
	{Lo: 0x06C3, Hi: 0x06CB, Stride: 1},
	{Lo: 0x06CD, Hi: 0x06CF, Stride: 2},
	{Lo: 0x06D2, Hi: 0x06D3, Stride: 1},
	{Lo: 0x06D5, Hi: 0x06D5, Stride: 1},
	{Lo: 0x06EE, Hi: 0x06EF, Stride: 1},
}}

// flags holds the tags after a black flag that make England's, Scotland's
// and Wales's.
var flags = [][]rune{tags("gbeng"), tags("gbsct"), tags("gbwls")}

func tags(region string) []rune {
	var out []rune
	for _, r := range region {
		out = append(out, 0xE0000+r)
	}
	return append(out, 0xE007F)
}

// Clean returns a display name as this server keeps it, by the rules the
// Cloudflare server follows too (its src/content/user.ts; both run the
// cases of testdata/names.json): what shows nothing is dropped, NFKC maps
// compatibility characters, joiners, selectors and tags stay only where
// they change how the name reads, every space separator becomes U+0020,
// runs of them one, and the ends are trimmed.
//
// That is the PRECIS Nickname profile (RFC 8266), but dropping what the
// profile would refuse the whole name for, such as the selector in ❤️ or the
// middle dot of J·R, and keeping emoji whole. Cleaning a cleaned name
// changes nothing.
func Clean(name string) string {
	if cut := []rune(name); len(cut) > maxRaw {
		name = string(cut[:maxRaw])
	}
	name = normalize(strings.Map(func(r rune) rune {
		if !unicode.Is(shapers, r) && unicode.In(r, dropped...) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, "")))
	// Again when that changed it: what is dropped may let a mark move
	// between a letter's virama and the joiner kept for it.
	for shaped := ""; ; name = shaped {
		if shaped = normalize(shape(name)); shaped == name {
			break
		}
	}
	return strings.Join(strings.FieldsFunc(name, func(r rune) bool { return unicode.Is(unicode.Zs, r) }), " ")
}

// normalize is NFKC, without the U+034F that x/text puts into long runs of
// combining marks.
func normalize(name string) string {
	return strings.ReplaceAll(norm.NFKC.String(name), "\u034F", "")
}

// shape drops the shapers that do not change how name reads.
func shape(name string) string {
	if !strings.ContainsFunc(name, func(r rune) bool { return unicode.Is(shapers, r) }) {
		return name
	}
	runes := []rune(name)
	var b strings.Builder
	for i := 0; i < len(runes); {
		n := 1
		if unicode.Is(shapers, runes[i]) {
			if n = shapes(runes, i); n == 0 {
				i++
				continue
			}
		}
		b.WriteString(string(runes[i : i+n]))
		i += n
	}
	return b.String()
}

// shapes returns how many runes at i, where a shaper is, change how the name
// reads and stay together; 0 if none do. For joiners, the rules are close to
// RFC 5892's CONTEXTJ, which PRECIS follows.
func shapes(runes []rune, i int) int {
	if i == 0 {
		return 0
	}
	before, after := runes[i-1], rune(-1)
	if i+1 < len(runes) {
		after = runes[i+1]
	}
	var keep bool
	switch r := runes[i]; {
	case r == joiner || r == nonJoiner:
		switch {
		case slices.Contains(viramas, before):
			// Malayalam's older chillu letters end a word with a joiner.
			keep = unicode.Is(unicode.L, after) || r == joiner && before == malayalamVirama
		case r == joiner:
			// Between emoji, the first with its skin tone or selector.
			if i > 1 && (before == emojiForm || emoji.Modifier(before)) {
				before = runes[i-2]
			}
			keep = unicode.Is(emoji.Pictographic, before) && unicode.Is(emoji.Pictographic, after)
		default:
			keep = joins(runes[:i]) && after != 0x0621 && unicode.Is(unicode.L, after) && unicode.Is(unicode.Arabic, after)
		}
	case r == textStyle || r == emojiForm:
		// An emoji's presentation, or a keycap's.
		keep = unicode.Is(emoji.Pictographic, before) ||
			r == emojiForm && strings.ContainsRune("0123456789#*", before) && after == '\u20E3'
	case r >= 0x180B && r <= 0x180F:
		keep = unicode.Is(unicode.L, before) && unicode.Is(unicode.Mongolian, before)
	case r >= 0xE0100:
		// A Han character's variant, as in Japanese names.
		keep = unicode.Is(unicode.Han, before)
	case r >= 0xE0020 && before == 0x1F3F4:
		for _, flag := range flags {
			if len(runes) >= i+len(flag) && slices.Equal(runes[i:i+len(flag)], flag) {
				return len(flag)
			}
		}
	}
	if keep {
		return 1
	}
	return 0
}

// joins reports whether the text ends in an Arabic-script letter, with any
// marks on it, that joins the letter after it.
func joins(text []rune) bool {
	for i := len(text) - 1; i >= 0; i-- {
		r := text[i]
		if unicode.Is(unicode.Arabic, r) && unicode.Is(unicode.L, r) {
			return !unicode.Is(unjoined, r)
		}
		if !unicode.Is(unicode.Mn, r) {
			return false
		}
	}
	return false
}
