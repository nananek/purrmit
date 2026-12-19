package console

import (
	"strings"
	"testing"
)

func TestDiffLines(t *testing.T) {
	old := "a\nb\nc\nd\n"
	newContent := "a\nx\nc\nd\ne\n"
	var got []string
	for _, line := range diffLines(old, newContent) {
		got = append(got, string(line.kind)+line.text)
	}
	want := []string{" a", "-b", "+x", " c", " d", "+e"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("diff = %v, want %v", got, want)
	}

	// Empty old content is all additions; empty new content is all
	// removals.
	for _, line := range diffLines("", "a\nb\n") {
		if line.kind != '+' {
			t.Fatalf("diff from empty: %+v", line)
		}
	}
	for _, line := range diffLines("a\nb\n", "") {
		if line.kind != '-' {
			t.Fatalf("diff to empty: %+v", line)
		}
	}
}

func TestDiffRowsColorsAndANSI(t *testing.T) {
	rows := formatDiffRows("keep\nold\n", "keep\nnew\n", 40)
	if len(rows) != 3 {
		t.Fatalf("rows = %d, want 3", len(rows))
	}
	if rows[0].segments[0].attr != AttrNormal {
		t.Fatalf("context attr = %v, want normal", rows[0].segments[0].attr)
	}
	if rows[1].segments[0].attr != AttrBold|AttrRed || rows[1].text() != "- old" {
		t.Fatalf("removed row = %q attr %v", rows[1].text(), rows[1].segments[0].attr)
	}
	if rows[2].segments[0].attr != AttrBold|AttrGreen || rows[2].text() != "+ new" {
		t.Fatalf("added row = %q attr %v", rows[2].text(), rows[2].segments[0].attr)
	}

	s := NewScreen(20, 3)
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
