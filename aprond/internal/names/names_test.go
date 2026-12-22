package names

import (
	"encoding/json/v2"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// The cases are the Cloudflare server's too (its test/content/names.json,
// the same file), so that a name reads the same on both.
func TestClean(t *testing.T) {
	raw, err := os.ReadFile("testdata/names.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Why, Name, Cleaned string }
	if err := json.Unmarshal(raw, &cases, json.MatchCaseInsensitiveNames(true)); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 40 {
		t.Fatalf("%d cases", len(cases))
	}
	for _, c := range cases {
		got := Clean(c.Name)
		if got != c.Cleaned {
			t.Errorf("%s: Clean(%+q) = %+q, want %+q", c.Why, c.Name, got, c.Cleaned)
		}
		if again := Clean(got); again != got {
			t.Errorf("%s: cleaned again, %+q becomes %+q", c.Why, got, again)
		}
	}
}

func TestCleanInvalidUTF8(t *testing.T) {
	if got := Clean("A\xffda"); got != "Ada" {
		t.Fatalf("Clean = %+q", got)
	}
}

// A frame full of marks and joiners costs little.
func TestCleanReadsAName(t *testing.T) {
	for _, piece := range []string{"\u0345\u0300\u0316\u0327\u0334", "\u0300\u200C", "x"} {
		long := "\u064A" + strings.Repeat(piece, 1<<20/len(piece))
		start := time.Now()
		if got := utf8.RuneCountInString(Clean(long)); got > maxRaw {
			t.Errorf("Clean(%+q…) has %d characters", piece, got)
		}
		if took := time.Since(start); took > time.Second {
			t.Errorf("Clean(%+q…) took %v", piece, took)
		}
	}
}

// Cleaning is stable for any mix of the characters the rules look at.
func FuzzCleanTwice(f *testing.F) {
	for _, seed := range []string{"👩🏽\u200D💻", "می\u200Cخواهم", "क्\u200Dष", "\u0D4D\u200D\u200C", "葛\U000E0100", "e\u200D\u0301", "\u0915\u0301\U000E007F\u094D\u200D\u0937", strings.Repeat("\u0345\u0300", 40)} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		cleaned := Clean(name)
		if again := Clean(cleaned); again != cleaned {
			t.Fatalf("Clean(%+q) = %+q, then %+q", name, cleaned, again)
		}
	})
}
