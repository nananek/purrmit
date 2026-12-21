package discord

import (
	"strings"
	"testing"

	"github.com/nananek/purrmit/internal/approval"
)

func fieldByName(t *testing.T, e Embed, name string) EmbedField {
	t.Helper()
	for _, f := range e.Fields {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("field %q not found in %+v", name, e.Fields)
	return EmbedField{}
}

func TestBuildEmbedFencesPurposeCwdAndCommand(t *testing.T) {
	entry := approval.Entry{
		Explanation: "目的: テストです。\n内容: 状態を表示します。",
		TargetName:  "local",
		Cwd:         "/home/kts_sz/repos/purrmit",
		Command:     "git status --short --branch",
	}
	embed := buildEmbed(entry, nil)

	if !strings.HasPrefix(embed.Description, "```\n") || !strings.HasSuffix(embed.Description, "\n```") {
		t.Errorf("description is not fenced: %q", embed.Description)
	}
	if !strings.Contains(embed.Description, "目的: テストです。") {
		t.Errorf("description lost the explanation: %q", embed.Description)
	}

	target := fieldByName(t, embed, "ターゲット")
	if target.Value != "`local`" {
		t.Errorf("target is not inline code: %q", target.Value)
	}

	cwd := fieldByName(t, embed, "cwd")
	if cwd.Value != "`/home/kts_sz/repos/purrmit`" {
		t.Errorf("cwd is not inline code: %q", cwd.Value)
	}

	cmd := fieldByName(t, embed, "コマンド")
	if !strings.HasPrefix(cmd.Value, "```sh\n") || !strings.HasSuffix(cmd.Value, "\n```") {
		t.Errorf("command is not fenced: %q", cmd.Value)
	}
	if !strings.Contains(cmd.Value, "git status --short --branch") {
		t.Errorf("command content missing: %q", cmd.Value)
	}
}

func TestBuildEmbedLongCommandStaysWithinFieldLimit(t *testing.T) {
	entry := approval.Entry{
		Explanation: "目的: テストです。",
		TargetName:  "local",
		Cwd:         "/tmp",
		Command:     strings.Repeat("echo hello; ", 300),
	}
	embed := buildEmbed(entry, nil)
	found := 0
	for _, f := range embed.Fields {
		if runeLen(f.Value) > embedMaxFieldValue {
			t.Errorf("field %q exceeds limit: %d", f.Name, runeLen(f.Value))
		}
		if strings.HasPrefix(f.Name, "コマンド") {
			found++
			if f.Name != "コマンド" {
				t.Errorf("unexpected command continuation field: %q", f.Name)
			}
			if !strings.HasPrefix(f.Value, "```sh\n") || !strings.HasSuffix(f.Value, "\n```") {
				t.Errorf("command is not fenced: %q", f.Value)
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(f.Value, "```sh\n"), "\n```")
			if strings.Contains(inner, "```") {
				t.Errorf("command field contains an inner fence: %q", f.Value)
			}
			if !strings.Contains(inner, "…（以下省略）") {
				t.Errorf("truncated command is missing the omission marker: %q", f.Value)
			}
		}
	}
	if found != 1 {
		t.Errorf("long command should emit exactly one field, got %d", found)
	}
}

func TestBuildEmbedShortCommandFitsInSingleField(t *testing.T) {
	command := "git status --short --branch"
	entry := approval.Entry{
		Explanation: "目的: テストです。",
		TargetName:  "local",
		Cwd:         "/tmp",
		Command:     command,
	}
	embed := buildEmbed(entry, nil)
	found := 0
	for _, f := range embed.Fields {
		if strings.HasPrefix(f.Name, "コマンド") {
			found++
			if f.Name != "コマンド" {
				t.Errorf("unexpected command continuation field: %q", f.Name)
			}
			if f.Value != "```sh\n"+command+"\n```" {
				t.Errorf("short command was not preserved verbatim: %q", f.Value)
			}
			if strings.Contains(f.Value, "…（以下省略）") {
				t.Errorf("short command should not be truncated: %q", f.Value)
			}
			if runeLen(f.Value) > embedMaxFieldValue {
				t.Errorf("command field exceeds limit: %d", runeLen(f.Value))
			}
		}
	}
	if found != 1 {
		t.Errorf("short command should emit exactly one field, got %d", found)
	}
}

func TestBuildEmbedCommandCannotBreakFence(t *testing.T) {
	entry := approval.Entry{
		Explanation: "目的: テストです。",
		TargetName:  "local",
		Command:     "echo ``` && id",
	}
	embed := buildEmbed(entry, nil)
	cmd := fieldByName(t, embed, "コマンド")
	inner := strings.TrimSuffix(strings.TrimPrefix(cmd.Value, "```sh\n"), "\n```")
	if strings.Contains(inner, "```") {
		t.Errorf("command content can break the fence: %q", cmd.Value)
	}
}
