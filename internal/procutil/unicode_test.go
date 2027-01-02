package procutil

import (
	"slices"
	"strings"
	"testing"
)

func TestInspectAndStripInvisibleUnicodeCategories(t *testing.T) {
	cases := []struct {
		name     string
		runes    []rune
		wantCat  string
		checkCnt func(InvisibleUnicodeReport) int
	}{
		{
			name:    "zero_width",
			runes:   []rune{0x200B, 0x200C, 0x200D, 0x2060, 0xFEFF, 0x00AD, 0x034F, 0x180E},
			wantCat: "zero_width",
			checkCnt: func(r InvisibleUnicodeReport) int {
				return r.ZeroWidth
			},
		},
		{
			name:    "bidi",
			runes:   []rune{0x061C, 0x200E, 0x200F, 0x202A, 0x202B, 0x202C, 0x202D, 0x202E, 0x2066, 0x2067, 0x2068, 0x2069},
			wantCat: "bidi",
			checkCnt: func(r InvisibleUnicodeReport) int {
				return r.Bidi
			},
		},
		{
			name:    "tags_block_boundaries",
			runes:   []rune{0xE0000, 0xE0001, 0xE0020, 0xE0041, 0xE007E, 0xE007F},
			wantCat: "tags",
			checkCnt: func(r InvisibleUnicodeReport) int {
				return r.Tags
			},
		},
		{
			name: "dangerous_controls",
			runes: []rune{
				0x0000, 0x0001, 0x0007, 0x0008,
				0x000B, 0x000C,
				0x000E, 0x001B, 0x001F,
				0x007F, 0x0080, 0x0085, 0x009F,
			},
			wantCat: "controls",
			checkCnt: func(r InvisibleUnicodeReport) int {
				return r.Controls
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var b strings.Builder
			b.WriteString("head-")
			for _, r := range tc.runes {
				b.WriteRune(r)
			}
			b.WriteString("-tail")
			input := b.String()

			inspected := InspectInvisibleUnicode(input)
			stripped, stripRep := StripInvisibleUnicode(input)

			if stripped != "head--tail" {
				t.Fatalf("StripInvisibleUnicode = %q, want %q", stripped, "head--tail")
			}
			if inspected.Count != len(tc.runes) || tc.checkCnt(inspected) != len(tc.runes) {
				t.Fatalf("InspectInvisibleUnicode = %+v, want count=%d in %s", inspected, len(tc.runes), tc.wantCat)
			}
			if !slices.Equal(inspected.Categories, []string{tc.wantCat}) {
				t.Fatalf("InspectInvisibleUnicode.Categories = %v, want [%s]", inspected.Categories, tc.wantCat)
			}
			if stripRep.Count != inspected.Count || !slices.Equal(stripRep.Categories, inspected.Categories) {
				t.Fatalf("StripInvisibleUnicode report %+v != InspectInvisibleUnicode %+v", stripRep, inspected)
			}

			// Idempotence: stripping a stripped string produces zero findings.
			again, againRep := StripInvisibleUnicode(stripped)
			if again != stripped || againRep.Count != 0 || len(againRep.Categories) != 0 {
				t.Fatalf("second StripInvisibleUnicode = (%q, %+v), want clean idempotent output", again, againRep)
			}
		})
	}
}

func TestInvisibleUnicodeMixedAndPreservedBoundaries(t *testing.T) {
	// Mixed payload across all 4 categories with obfuscated attack tokens.
	mixed := "<sys\u200Btem>\u202Eht\U000E0061tp://evil\x07\u0085</sys\uFEFFtem>"
	stripped, rep := StripInvisibleUnicode(mixed)
	wantStripped := "<system>http://evil</system>"
	if stripped != wantStripped {
		t.Fatalf("stripped = %q, want %q", stripped, wantStripped)
	}
	if rep.Count != 6 || rep.ZeroWidth != 2 || rep.Bidi != 1 || rep.Tags != 1 || rep.Controls != 2 {
		t.Fatalf("unexpected mixed report: %+v", rep)
	}
	wantCats := []string{"zero_width", "bidi", "tags", "controls"}
	if !slices.Equal(rep.Categories, wantCats) {
		t.Fatalf("Categories = %v, want %v", rep.Categories, wantCats)
	}

	// Clean inputs and exact boundary codepoints immediately outside every blocked range must be untouched.
	preserved := []string{
		"",
		"plain ascii 0123456789 !@#$%^&*()_+-=[]{}|;':\",./<>?",
		"line1\tcol2\r\nline2\n",
		"日本語とAccented café text",
		string([]rune{
			0x0009, 0x000A, 0x000D, 0x0020, 0x007E,
			0x00A0, 0x00AC, 0x00AE,
			0x034E, 0x0350,
			0x061B, 0x061D,
			0x180D, 0x180F,
			0x200A, 0x2010,
			0x2029, 0x202F,
			0x205F, 0x2061, 0x2065, 0x206A,
			0xFEFE, 0xFF00,
			0xDFFFF, 0xE0080,
		}),
	}
	for _, s := range preserved {
		insp := InspectInvisibleUnicode(s)
		out, srep := StripInvisibleUnicode(s)
		if insp.Count != 0 || srep.Count != 0 || len(insp.Categories) != 0 || len(srep.Categories) != 0 {
			t.Fatalf("clean input %q falsely flagged: insp=%+v strip=%+v", s, insp, srep)
		}
		if out != s {
			t.Fatalf("clean input mutated: got %q, want %q", out, s)
		}
	}

	// Invalid UTF-8 bytes are preserved verbatim without crashing while valid invisible runes around them are stripped.
	rawInvalid := string([]byte{'a', 0xff, 0xfe}) + "\u200B" + string([]byte{'b', 0x80})
	gotInvalid, invRep := StripInvisibleUnicode(rawInvalid)
	wantInvalid := string([]byte{'a', 0xff, 0xfe, 'b', 0x80})
	if gotInvalid != wantInvalid || invRep.Count != 1 || invRep.ZeroWidth != 1 {
		t.Fatalf("invalid UTF-8 handling = (%x, %+v), want (%x, count=1 zw=1)", []byte(gotInvalid), invRep, []byte(wantInvalid))
	}
}

func TestInvisibleUnicodeFullTagsBlockAndControlOracle(t *testing.T) {
	// Independent S1 oracle verifying every codepoint in 0x0000..0x00FF and 0xE0000..0xE0085.
	for r := rune(0x0000); r <= 0x00FF; r++ {
		wantBlocked := (r <= 0x001F && r != '\t' && r != '\n' && r != '\r') ||
			(r >= 0x007F && r <= 0x009F) ||
			r == 0x00AD
		in := string(r)
		out, rep := StripInvisibleUnicode(in)
		if wantBlocked {
			if rep.Count != 1 || out != "" {
				t.Fatalf("U+%04X: got (%q, %+v), want blocked and stripped", r, out, rep)
			}
		} else {
			if rep.Count != 0 || out != in {
				t.Fatalf("U+%04X: got (%q, %+v), want preserved", r, out, rep)
			}
		}
	}
	for r := rune(0xE0000); r <= 0xE0085; r++ {
		wantBlocked := r <= 0xE007F
		in := string(r)
		out, rep := StripInvisibleUnicode(in)
		if wantBlocked {
			if rep.Count != 1 || rep.Tags != 1 || out != "" {
				t.Fatalf("U+%05X: got (%q, %+v), want blocked tag", r, out, rep)
			}
		} else {
			if rep.Count != 0 || out != in {
				t.Fatalf("U+%05X: got (%q, %+v), want preserved", r, out, rep)
			}
		}
	}
}
