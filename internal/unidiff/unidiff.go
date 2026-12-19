// Package unidiff parses and applies single-file unified diffs.
//
// An edit request carries a patch and the SHA-256 of the content the
// patch was made against. The patch is only applied after the current
// file has been hashed and matched, so applying it to that verified
// content is deterministic: the result is exactly what the diff shown
// for approval describes.
package unidiff

import (
	"fmt"
	"strconv"
	"strings"
)

// Hunk is one @@ section of a patch.
type Hunk struct {
	OldStart int
	OldCount int
	NewStart int
	NewCount int
	Lines    []Line
}

// Line is one body line of a hunk. Kind is ' ' (context), '-'
// (removed) or '+' (added). NoNewline records a following
// "\ No newline at end of file" marker.
type Line struct {
	Kind      byte
	Text      string
	NoNewline bool
}

// Patch is a parsed single-file unified diff.
type Patch struct {
	Hunks []Hunk
}

// Parse parses a unified diff for a single file. The usual preamble
// lines (diff --git, index, ---, +++) are accepted and ignored; the
// file they name is not checked, because the request's path is the
// target. Hunk counts must match the body, and the patch must change
// something.
func Parse(text string) (*Patch, error) {
	if text == "" {
		return nil, fmt.Errorf("patch is empty")
	}
	lines := strings.Split(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	p := &Patch{}
	i := 0
	// Preamble.
	for i < len(lines) {
		line := lines[i]
		if strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "index ") ||
			strings.HasPrefix(line, "--- ") || strings.HasPrefix(line, "+++ ") {
			i++
			continue
		}
		break
	}
	changes := 0
	for i < len(lines) {
		hunk, n, err := parseHunk(lines[i:])
		if err != nil {
			return nil, err
		}
		for _, l := range hunk.Lines {
			if l.Kind != ' ' {
				changes++
			}
		}
		p.Hunks = append(p.Hunks, hunk)
		i += n
	}
	if len(p.Hunks) == 0 {
		return nil, fmt.Errorf("patch has no hunks")
	}
	if changes == 0 {
		return nil, fmt.Errorf("patch changes nothing")
	}
	return p, nil
}

func parseHunk(lines []string) (Hunk, int, error) {
	var h Hunk
	header := lines[0]
	if !strings.HasPrefix(header, "@@ -") {
		return h, 0, fmt.Errorf("expected a hunk header @@ -a,b +c,d @@, got %q", truncate(header))
	}
	rest := header[len("@@ -"):]
	oldSpec, rest, ok := strings.Cut(rest, " +")
	if !ok {
		return h, 0, fmt.Errorf("malformed hunk header %q", truncate(header))
	}
	newSpec, _, ok := strings.Cut(rest, " @@")
	if !ok {
		return h, 0, fmt.Errorf("malformed hunk header %q", truncate(header))
	}
	var err error
	if h.OldStart, h.OldCount, err = parseRange(oldSpec); err != nil {
		return h, 0, fmt.Errorf("malformed hunk header %q", truncate(header))
	}
	if h.NewStart, h.NewCount, err = parseRange(newSpec); err != nil {
		return h, 0, fmt.Errorf("malformed hunk header %q", truncate(header))
	}

	i := 1
	oldSeen, newSeen := 0, 0
	for oldSeen < h.OldCount || newSeen < h.NewCount {
		if i >= len(lines) {
			return h, 0, fmt.Errorf("hunk body is shorter than its header counts")
		}
		line := lines[i]
		i++
		if strings.HasPrefix(line, "\\") {
			if len(h.Lines) == 0 {
				return h, 0, fmt.Errorf("no-newline marker without a preceding line")
			}
			if line != "\\ No newline at end of file" {
				return h, 0, fmt.Errorf("unsupported patch line %q", truncate(line))
			}
			h.Lines[len(h.Lines)-1].NoNewline = true
			continue
		}
		if line == "" {
			// A bare empty line is a context line with empty text in
			// some diff tools' output; treat it as such.
			line = " "
		}
		kind := line[0]
		if kind != ' ' && kind != '-' && kind != '+' {
			return h, 0, fmt.Errorf("unsupported patch line %q", truncate(line))
		}
		h.Lines = append(h.Lines, Line{Kind: kind, Text: line[1:]})
		switch kind {
		case ' ':
			oldSeen++
			newSeen++
		case '-':
			oldSeen++
		case '+':
			newSeen++
		}
		if oldSeen > h.OldCount || newSeen > h.NewCount {
			return h, 0, fmt.Errorf("hunk body is longer than its header counts")
		}
	}
	// A no-newline marker may follow the last body line.
	if i < len(lines) && lines[i] == "\\ No newline at end of file" {
		if len(h.Lines) == 0 {
			return h, 0, fmt.Errorf("no-newline marker without a preceding line")
		}
		h.Lines[len(h.Lines)-1].NoNewline = true
		i++
	}
	return h, i, nil
}

func parseRange(spec string) (start, count int, err error) {
	startText, countText, hasCount := strings.Cut(spec, ",")
	start, err = strconv.Atoi(startText)
	if err != nil || start < 0 {
		return 0, 0, fmt.Errorf("bad range")
	}
	count = 1
	if hasCount {
		count, err = strconv.Atoi(countText)
		if err != nil || count < 0 {
			return 0, 0, fmt.Errorf("bad range")
		}
	}
	if count > 0 && start == 0 {
		return 0, 0, fmt.Errorf("bad range")
	}
	return start, count, nil
}

func truncate(s string) string {
	if len(s) > 60 {
		return s[:60] + "..."
	}
	return s
}

// Apply applies the patch to content. Context and removed lines must
// match the content exactly at the positions the hunks name; there is
// no fuzz and no offset search, because the content has already been
// verified by hash to be the version the patch was made against.
func (p *Patch) Apply(content string) (string, error) {
	oldLines, oldNewline := splitContent(content)
	var out []string
	newNewline := oldNewline
	cursor := 0 // index into oldLines
	newCursor := 0
	for _, hunk := range p.Hunks {
		hunkOld := hunk.OldStart - 1
		if hunk.OldCount == 0 {
			// Insertion after line OldStart.
			hunkOld = hunk.OldStart
		}
		if hunkOld < cursor {
			return "", fmt.Errorf("hunks overlap or go backwards")
		}
		if hunkOld > len(oldLines) {
			return "", fmt.Errorf("hunk starts past the end of the file")
		}
		// The new-side position must agree with what has been emitted.
		hunkNew := hunk.NewStart - 1
		if hunk.NewCount == 0 {
			hunkNew = hunk.NewStart
		}
		if hunkNew != newCursor+(hunkOld-cursor) {
			return "", fmt.Errorf("hunk header positions do not agree")
		}
		out = append(out, oldLines[cursor:hunkOld]...)
		newCursor += hunkOld - cursor
		cursor = hunkOld

		for _, line := range hunk.Lines {
			switch line.Kind {
			case ' ', '-':
				if cursor >= len(oldLines) || oldLines[cursor] != line.Text {
					return "", fmt.Errorf("patch does not apply: expected %q at line %d", truncate(line.Text), cursor+1)
				}
				if line.NoNewline && (cursor != len(oldLines)-1 || oldNewline) {
					return "", fmt.Errorf("no-newline marker does not match the current content")
				}
				cursor++
				if line.Kind == '-' && line.NoNewline {
					// The removed last line had no newline, but the
					// line before it was separated from it by one.
					newNewline = true
				}
				if line.Kind == ' ' {
					out = append(out, line.Text)
					newCursor++
					if line.NoNewline {
						newNewline = false
					}
				}
			case '+':
				out = append(out, line.Text)
				newCursor++
				if line.NoNewline {
					newNewline = false
				} else if newCursor > 0 {
					// An added line that is not marked carries a
					// newline; if it ends up last, the result ends
					// with one. A later no-newline marker on the
					// final line overrides this.
					newNewline = true
				}
			}
		}
	}
	out = append(out, oldLines[cursor:]...)
	if len(out) == 0 {
		return "", nil
	}
	result := strings.Join(out, "\n")
	if newNewline {
		result += "\n"
	}
	return result, nil
}

func splitContent(content string) (lines []string, endsWithNewline bool) {
	if content == "" {
		return nil, false
	}
	endsWithNewline = strings.HasSuffix(content, "\n")
	lines = strings.Split(content, "\n")
	if endsWithNewline {
		lines = lines[:len(lines)-1]
	}
	return lines, endsWithNewline
}
