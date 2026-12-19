package console

import (
	"strings"
	"testing"
)

func TestPatchRowsColorsAndANSI(t *testing.T) {
	rows := formatPatchRows("@@ -1,2 +1,2 @@\n keep\n-old\n+new\n", 40)
	if len(rows) != 4 {
		t.Fatalf("rows = %d, want 4", len(rows))
	}
	if rows[1].segments[0].attr != AttrNormal {
		t.Fatalf("context attr = %v, want normal", rows[1].segments[0].attr)
	}
	if rows[2].segments[0].attr != AttrBold|AttrRed || rows[2].text() != "-old" {
		t.Fatalf("removed row = %q attr %v", rows[2].text(), rows[2].segments[0].attr)
	}
	if rows[3].segments[0].attr != AttrBold|AttrGreen || rows[3].text() != "+new" {
		t.Fatalf("added row = %q attr %v", rows[3].text(), rows[3].segments[0].attr)
	}

	s := NewScreen(20, 4)
	for y, row := range rows {
		x := 0
		for _, seg := range row.segments {
			x += s.Put(x, y, seg.text, seg.attr, 20-x)
		}
	}
	ansi := s.ANSI()
	if !strings.Contains(ansi, "\x1b[91m") || !strings.Contains(ansi, "\x1b[92m") {
		t.Fatalf("ANSI output lacks red/green: %q", ansi)
	}
}
