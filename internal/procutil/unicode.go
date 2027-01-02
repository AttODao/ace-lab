package procutil

import (
	"strings"
	"unicode/utf8"
)

// InvisibleUnicodeReport summarizes invisible, bidi, tag, and dangerous control
// Unicode codepoints detected in a string.
type InvisibleUnicodeReport struct {
	Count      int      `json:"count"`
	ZeroWidth  int      `json:"zero_width"`
	Bidi       int      `json:"bidi"`
	Tags       int      `json:"tags"`
	Controls   int      `json:"controls"`
	Categories []string `json:"categories,omitempty"`
}

type invisibleUnicodeClass uint8

const (
	invisibleClassNone invisibleUnicodeClass = iota
	invisibleClassZeroWidth
	invisibleClassBidi
	invisibleClassTags
	invisibleClassControls
)

func classifyInvisibleUnicode(r rune) invisibleUnicodeClass {
	switch {
	case (r >= 0x200B && r <= 0x200D) ||
		r == 0x2060 ||
		r == 0xFEFF ||
		r == 0x00AD ||
		r == 0x034F ||
		r == 0x180E:
		return invisibleClassZeroWidth
	case r == 0x061C ||
		(r >= 0x200E && r <= 0x200F) ||
		(r >= 0x202A && r <= 0x202E) ||
		(r >= 0x2066 && r <= 0x2069):
		return invisibleClassBidi
	case r >= 0xE0000 && r <= 0xE007F:
		return invisibleClassTags
	case (r >= 0x0000 && r <= 0x0008) ||
		(r >= 0x000B && r <= 0x000C) ||
		(r >= 0x000E && r <= 0x001F) ||
		(r >= 0x007F && r <= 0x009F):
		return invisibleClassControls
	default:
		return invisibleClassNone
	}
}

func (r *InvisibleUnicodeReport) record(cls invisibleUnicodeClass) {
	switch cls {
	case invisibleClassZeroWidth:
		r.ZeroWidth++
		r.Count++
	case invisibleClassBidi:
		r.Bidi++
		r.Count++
	case invisibleClassTags:
		r.Tags++
		r.Count++
	case invisibleClassControls:
		r.Controls++
		r.Count++
	}
}

func (r *InvisibleUnicodeReport) finalizeCategories() {
	if r.Count == 0 {
		return
	}
	cats := make([]string, 0, 4)
	if r.ZeroWidth > 0 {
		cats = append(cats, "zero_width")
	}
	if r.Bidi > 0 {
		cats = append(cats, "bidi")
	}
	if r.Tags > 0 {
		cats = append(cats, "tags")
	}
	if r.Controls > 0 {
		cats = append(cats, "controls")
	}
	r.Categories = cats
}

// InspectInvisibleUnicode scans s and reports counts and categories of invisible,
// zero-width, bidi override/isolate/mark, Unicode Tags block, and dangerous C0/C1
// control runes (excluding \t, \n, \r).
func InspectInvisibleUnicode(s string) InvisibleUnicodeReport {
	var rep InvisibleUnicodeReport
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r != utf8.RuneError || size != 1 {
			if cls := classifyInvisibleUnicode(r); cls != invisibleClassNone {
				rep.record(cls)
			}
		}
		i += size
	}
	rep.finalizeCategories()
	return rep
}

// StripInvisibleUnicode removes all invisible, zero-width, bidi override/isolate/mark,
// Unicode Tags block, and dangerous C0/C1 control runes (excluding \t, \n, \r) from s
// and returns the sanitized string along with the detection report.
func StripInvisibleUnicode(s string) (string, InvisibleUnicodeReport) {
	var rep InvisibleUnicodeReport
	var b strings.Builder
	written := 0
	dirty := false

	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		cls := invisibleClassNone
		if r != utf8.RuneError || size != 1 {
			cls = classifyInvisibleUnicode(r)
		}
		if cls != invisibleClassNone {
			if !dirty {
				b.Grow(len(s) - size)
				dirty = true
			}
			if i > written {
				b.WriteString(s[written:i])
			}
			rep.record(cls)
			written = i + size
		}
		i += size
	}
	if !dirty {
		return s, rep
	}
	if written < len(s) {
		b.WriteString(s[written:])
	}
	rep.finalizeCategories()
	return b.String(), rep
}
