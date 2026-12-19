package unidiff

import "testing"

func TestApply(t *testing.T) {
	cases := []struct {
		name    string
		content string
		patch   string
		want    string
	}{
		{
			name:    "replace line",
			content: "a\nb\nc\n",
			patch:   "--- a/f\n+++ b/f\n@@ -1,3 +1,3 @@\n a\n-b\n+x\n c\n",
			want:    "a\nx\nc\n",
		},
		{
			name:    "insert at start",
			content: "b\n",
			patch:   "@@ -0,0 +1 @@\n+a\n",
			want:    "a\nb\n",
		},
		{
			name:    "append",
			content: "a\n",
			patch:   "@@ -1 +1,2 @@\n a\n+b\n",
			want:    "a\nb\n",
		},
		{
			name:    "delete all",
			content: "a\nb\n",
			patch:   "@@ -1,2 +0,0 @@\n-a\n-b\n",
			want:    "",
		},
		{
			name:    "two hunks",
			content: "1\n2\n3\n4\n5\n6\n7\n",
			patch:   "@@ -1,3 +1,3 @@\n 1\n-2\n+x\n 3\n@@ -5,3 +5,3 @@\n 5\n-6\n+y\n 7\n",
			want:    "1\nx\n3\n4\n5\ny\n7\n",
		},
		{
			name:    "add trailing newline",
			content: "a",
			patch:   "@@ -1 +1 @@\n-a\n\\ No newline at end of file\n+a\n",
			want:    "a\n",
		},
		{
			name:    "remove trailing newline",
			content: "a\n",
			patch:   "@@ -1 +1 @@\n-a\n+a\n\\ No newline at end of file\n",
			want:    "a",
		},
		{
			name:    "append after no newline",
			content: "a",
			patch:   "@@ -1 +1,2 @@\n a\n\\ No newline at end of file\n+b\n",
			want:    "a\nb\n",
		},
		{
			name:    "delete last line without newline",
			content: "a\nb",
			patch:   "@@ -1,2 +1 @@\n a\n-b\n\\ No newline at end of file\n",
			want:    "a\n",
		},
		{
			name:    "empty context line",
			content: "a\n\nb\n",
			patch:   "@@ -1,3 +1,3 @@\n a\n \n-b\n+x\n",
			want:    "a\n\nx\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := Parse(tc.patch)
			if err != nil {
				t.Fatal(err)
			}
			got, err := p.Apply(tc.content)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseAndApplyErrors(t *testing.T) {
	bad := []string{
		"",
		"not a patch\n",
		"@@ -1 +1 @@\n a\n",     // changes nothing
		"@@ -1,2 +1 @@\n-a\n",   // body shorter than counts
		"@@ -1 +1 @@\n-a\n-b\n", // body longer than counts
		"@@ -1 +1 @@\n?x\n",     // unsupported line
		"@@ -x +1 @@\n-a\n+b\n", // malformed header
		"--- a/f\n+++ b/f\n",    // no hunks
	}
	for _, text := range bad {
		if _, err := Parse(text); err == nil {
			t.Fatalf("Parse(%q) succeeded, want error", text)
		}
	}

	p, err := Parse("@@ -1,3 +1,3 @@\n a\n-b\n+x\n c\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Apply("a\nCHANGED\nc\n"); err == nil {
		t.Fatal("Apply to mismatched content succeeded, want error")
	}
	if _, err := p.Apply("a\nb\n"); err == nil {
		t.Fatal("Apply to short content succeeded, want error")
	}
}
