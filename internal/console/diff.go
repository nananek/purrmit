package console

import "strings"

// diffLine is one line of an edit diff: ' ' for a line present in both
// versions, '-' for a line only in the current content, '+' for a line
// only in the new content.
type diffLine struct {
	kind byte
	text string
}

// diffLines computes a line diff between the current and new content.
// The common prefix and suffix are trimmed first; the middle is diffed
// with an LCS table when it is small enough, and shown as a wholesale
// replacement when it is not, so a huge edit cannot make the approval
// screen hang. Either way the result is a correct diff: applying the
// '-' and '+' lines to the old content yields the new content.
func diffLines(oldContent, newContent string) []diffLine {
	oldLines := splitContentLines(oldContent)
	newLines := splitContentLines(newContent)

	prefix := 0
	for prefix < len(oldLines) && prefix < len(newLines) && oldLines[prefix] == newLines[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < len(oldLines)-prefix && suffix < len(newLines)-prefix &&
		oldLines[len(oldLines)-1-suffix] == newLines[len(newLines)-1-suffix] {
		suffix++
	}

	var out []diffLine
	for _, line := range oldLines[:prefix] {
		out = append(out, diffLine{' ', line})
	}
	oldMid := oldLines[prefix : len(oldLines)-suffix]
	newMid := newLines[prefix : len(newLines)-suffix]
	out = append(out, diffMiddle(oldMid, newMid)...)
	for _, line := range oldLines[len(oldLines)-suffix:] {
		out = append(out, diffLine{' ', line})
	}
	return out
}

func splitContentLines(content string) []string {
	if content == "" {
		return nil
	}
	lines := strings.Split(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// maxDiffCells bounds the LCS table. Beyond it the middle is shown as
// all removals followed by all additions.
const maxDiffCells = 2_000_000

func diffMiddle(oldLines, newLines []string) []diffLine {
	if len(oldLines) == 0 || len(newLines) == 0 || len(oldLines)*len(newLines) > maxDiffCells {
		var out []diffLine
		for _, line := range oldLines {
			out = append(out, diffLine{'-', line})
		}
		for _, line := range newLines {
			out = append(out, diffLine{'+', line})
		}
		return out
	}
	// lcs[i][j] is the LCS length of oldLines[i:] and newLines[j:].
	n, m := len(oldLines), len(newLines)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	var out []diffLine
	i, j := 0, 0
	for i < n && j < m {
		switch {
		case oldLines[i] == newLines[j]:
			out = append(out, diffLine{' ', oldLines[i]})
			i++
			j++
		case lcs[i+1][j] >= lcs[i][j+1]:
			out = append(out, diffLine{'-', oldLines[i]})
			i++
		default:
			out = append(out, diffLine{'+', newLines[j]})
			j++
		}
	}
	for ; i < n; i++ {
		out = append(out, diffLine{'-', oldLines[i]})
	}
	for ; j < m; j++ {
		out = append(out, diffLine{'+', newLines[j]})
	}
	return out
}

// formatDiffRows renders an edit diff for the detail view. Removed
// lines are red and added lines are green, both bold including their
// sign, so the change stands out from the unchanged context lines,
// which stay in the normal attribute.
func formatDiffRows(oldContent, newContent string, width int) []detailRow {
	contentWidth := width - 2
	if contentWidth < 1 {
		contentWidth = 1
	}
	var out []detailRow
	for _, line := range diffLines(oldContent, newContent) {
		attr := AttrNormal
		switch line.kind {
		case '-':
			attr = AttrBold | AttrRed
		case '+':
			attr = AttrBold | AttrGreen
		}
		wrapped := LayoutNumbered(line.text, contentWidth)
		for i, r := range wrapped {
			prefix := "  "
			if i == 0 {
				prefix = string(line.kind) + " "
			}
			out = append(out, detailRow{segments: []detailSegment{
				{text: prefix, attr: attr},
				{text: r.Text, attr: attr},
			}})
		}
	}
	return out
}
