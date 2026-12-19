package console

import "strings"

// formatPatchRows renders an edit patch for the detail view. Removed
// lines are red and added lines are green, both bold including their
// sign, so the change stands out from the context lines, which stay in
// the normal attribute. Hunk headers are bold.
func formatPatchRows(patch string, width int) []detailRow {
	var out []detailRow
	for _, line := range strings.Split(strings.TrimSuffix(patch, "\n"), "\n") {
		attr := AttrNormal
		switch {
		case strings.HasPrefix(line, "+++"), strings.HasPrefix(line, "---"):
			attr = AttrBold
		case strings.HasPrefix(line, "+"):
			attr = AttrBold | AttrGreen
		case strings.HasPrefix(line, "-"):
			attr = AttrBold | AttrRed
		case strings.HasPrefix(line, "@@"):
			attr = AttrBold
		}
		wrapped := LayoutNumbered(line, width)
		for i, r := range wrapped {
			// LayoutNumbered sanitizes and wraps; continuation rows
			// keep the line's color.
			_ = i
			out = append(out, detailRow{segments: []detailSegment{
				{text: r.Text, attr: attr},
			}})
		}
	}
	return out
}
