package console

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Sanitize makes untrusted text safe for terminal display. Newlines are kept
// as logical line separators; all other control characters, ESC, CR, bidi and
// other format controls are rendered as visible ASCII escapes. Tabs are
// expanded to spaces.
func Sanitize(s string) string {
	var b strings.Builder
	col := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			fmt.Fprintf(&b, `\x%02x`, s[i])
			col += 4
			i++
			continue
		}
		i += size
		switch {
		case r == '\n':
			b.WriteByte('\n')
			col = 0
		case r == '\t':
			n := 8 - (col % 8)
			if n == 0 {
				n = 8
			}
			for j := 0; j < n; j++ {
				b.WriteByte(' ')
			}
			col += n
		case r == '\r':
			b.WriteString(`\r`)
			col += 2
		case r == 0x1b:
			b.WriteString(`\x1b`)
			col += 4
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
			col += 4
		case r >= 0x80 && r <= 0x9f:
			fmt.Fprintf(&b, `\u%04x`, r)
			col += 6
		case unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, `\u%04x`, r)
			col += 6
		case unicode.IsControl(r):
			fmt.Fprintf(&b, `\u%04x`, r)
			col += 6
		default:
			b.WriteRune(r)
			col += RuneWidth(r)
		}
	}
	return b.String()
}

// RuneWidth returns the number of terminal columns used by r.
func RuneWidth(r rune) int {
	if r == 0 {
		return 0
	}
	if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
		return 0
	}
	if r < 0x20 || (r >= 0x7f && r < 0xa0) {
		return 0
	}
	if isWideRune(r) {
		return 2
	}
	return 1
}

func isWideRune(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115f,
		r >= 0x2329 && r <= 0x232a,
		r >= 0x2e80 && r <= 0x303e,
		r >= 0x3041 && r <= 0x33ff,
		r >= 0x3400 && r <= 0x4dbf,
		r >= 0x4e00 && r <= 0x9fff,
		r >= 0xa000 && r <= 0xa4cf,
		r >= 0xa960 && r <= 0xa97f,
		r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff,
		r >= 0xfe10 && r <= 0xfe19,
		r >= 0xfe30 && r <= 0xfe6f,
		r >= 0xff00 && r <= 0xff60,
		r >= 0xffe0 && r <= 0xffe6,
		r >= 0x1f300 && r <= 0x1f64f,
		r >= 0x1f680 && r <= 0x1f6ff,
		r >= 0x1f900 && r <= 0x1f9ff,
		r >= 0x1fa70 && r <= 0x1faff,
		r >= 0x20000 && r <= 0x3fffd:
		return true
	}
	return false
}

func StringWidth(s string) int {
	w := 0
	for _, r := range s {
		if r == '\n' {
			continue
		}
		w += RuneWidth(r)
	}
	return w
}

// TruncateToWidth truncates s to at most max columns, marking truncation with
// an ellipsis.
func TruncateToWidth(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if StringWidth(s) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := RuneWidth(r)
		if w+rw > max-1 {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	b.WriteString("…")
	return b.String()
}

// tailToWidth returns the longest suffix of s that fits in max columns.
func tailToWidth(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	w := 0
	start := len(runes)
	for i := len(runes) - 1; i >= 0; i-- {
		rw := RuneWidth(runes[i])
		if w+rw > max {
			break
		}
		w += rw
		start = i
	}
	return string(runes[start:])
}

type TextRow struct {
	LineNo   int
	Continue bool
	Text     string
}

// LayoutNumbered wraps each logical line of text into rows of contentWidth.
// continuation rows carry Continue=true and the same logical LineNo.
func LayoutNumbered(text string, contentWidth int) []TextRow {
	if contentWidth < 1 {
		contentWidth = 1
	}
	lines := strings.Split(Sanitize(text), "\n")
	var rows []TextRow
	for idx, line := range lines {
		lineNo := idx + 1
		if line == "" {
			rows = append(rows, TextRow{LineNo: lineNo, Text: ""})
			continue
		}
		var cur strings.Builder
		curW := 0
		first := true
		flush := func() {
			rows = append(rows, TextRow{LineNo: lineNo, Continue: !first, Text: cur.String()})
			cur.Reset()
			curW = 0
			first = false
		}
		for _, r := range line {
			rw := RuneWidth(r)
			if rw == 0 {
				cur.WriteRune(r)
				continue
			}
			if curW > 0 && curW+rw > contentWidth {
				flush()
			}
			cur.WriteRune(r)
			curW += rw
		}
		if cur.Len() > 0 || first {
			flush()
		}
	}
	return rows
}

func wrapPlain(text string, width int) []string {
	rows := LayoutNumbered(text, width)
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Text
	}
	return out
}

const numberedPrefixWidth = 8

// formatNumberedRows renders text with line numbers. The number stays
// in the normal attribute and the body is bold, so the eye lands on the
// text being checked rather than on the numbers.
func formatNumberedRows(text string, width int) []detailRow {
	contentWidth := width - numberedPrefixWidth
	if contentWidth < 1 {
		contentWidth = 1
	}
	rows := LayoutNumbered(text, contentWidth)
	out := make([]detailRow, 0, len(rows))
	for _, r := range rows {
		var prefix string
		if r.Continue {
			prefix = "     -> "
		} else {
			prefix = fmt.Sprintf("%5d | ", r.LineNo)
		}
		out = append(out, detailRow{segments: []detailSegment{
			{text: prefix, attr: AttrNormal},
			{text: r.Text, attr: AttrBold},
		}})
	}
	return out
}
