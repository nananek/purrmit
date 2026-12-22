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
		Cwd:         "/srv/repos/purrmit",
		Command:     "git status --short --branch",
	}
	embed := buildEmbed(entry, nil, false)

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
	if cwd.Value != "`/srv/repos/purrmit`" {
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
	embed := buildEmbed(entry, nil, false)
	assertEmbedLimits(t, embed)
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
	embed := buildEmbed(entry, nil, false)
	assertEmbedLimits(t, embed)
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

func assertEmbedLimits(t *testing.T, embed Embed) {
	t.Helper()
	if len(embed.Fields) > embedMaxFields {
		t.Errorf("embed has %d fields, limit is %d", len(embed.Fields), embedMaxFields)
	}
	total := runeLen(embed.Title) + runeLen(embed.Description)
	for _, f := range embed.Fields {
		if runeLen(f.Name) > embedMaxFieldName {
			t.Errorf("field name %q exceeds limit: %d", f.Name, runeLen(f.Name))
		}
		if runeLen(f.Value) > embedMaxFieldValue {
			t.Errorf("field %q exceeds limit: %d", f.Name, runeLen(f.Value))
		}
		total += runeLen(f.Name) + runeLen(f.Value)
	}
	if total > embedMaxTotal {
		t.Errorf("embed total %d exceeds limit %d", total, embedMaxTotal)
	}
}

func TestBuildEmbedLongCommandSplitsWhenEnabled(t *testing.T) {
	entry := approval.Entry{
		Explanation: "目的: テストです。",
		TargetName:  "local",
		Cwd:         "/tmp",
		Command:     strings.Repeat("echo hello; ", 300),
	}
	embed := buildEmbed(entry, nil, true)
	assertEmbedLimits(t, embed)
	found := 0
	for _, f := range embed.Fields {
		if strings.HasPrefix(f.Name, "コマンド") {
			if found == 0 && f.Name != "コマンド" {
				t.Errorf("first command field name = %q, want コマンド", f.Name)
			}
			if found > 0 && f.Name != "コマンド（続き）" {
				t.Errorf("continuation field name = %q, want コマンド（続き）", f.Name)
			}
			found++
			if !strings.HasPrefix(f.Value, "```sh\n") || !strings.HasSuffix(f.Value, "\n```") {
				t.Errorf("split command chunk is not fenced")
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(f.Value, "```sh\n"), "\n```")
			if strings.Contains(inner, "```") {
				t.Errorf("split command field contains an inner fence: %q", f.Value)
			}
		}
	}
	if found < 2 {
		t.Errorf("long command should split into multiple fields, got %d", found)
	}
}

func TestBuildEmbedSplitCommandTruncatesAtTotalBudget(t *testing.T) {
	entry := approval.Entry{
		Explanation: "目的: テストです。",
		TargetName:  "local",
		Cwd:         "/tmp",
		Command:     strings.Repeat("echo hello; ", 1000),
	}
	embed := buildEmbed(entry, nil, true)
	assertEmbedLimits(t, embed)
	var last EmbedField
	found := 0
	for _, f := range embed.Fields {
		if strings.HasPrefix(f.Name, "コマンド") {
			found++
			last = f
		}
	}
	if found < 2 {
		t.Errorf("long command should split into multiple fields, got %d", found)
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(last.Value, "```sh\n"), "\n```")
	if !strings.Contains(inner, "…（以下省略）") {
		t.Errorf("split command missing omission marker on final chunk: %q", last.Value)
	}
}

func TestBuildEmbedCommandCannotBreakFence(t *testing.T) {
	for _, split := range []bool{false, true} {
		name := "single"
		if split {
			name = "split"
		}
		t.Run(name, func(t *testing.T) {
			entry := approval.Entry{
				Explanation: "目的: テストです。",
				TargetName:  "local",
				Command:     "echo ``` && id",
			}
			embed := buildEmbed(entry, nil, split)
			assertEmbedLimits(t, embed)
			cmd := fieldByName(t, embed, "コマンド")
			inner := strings.TrimSuffix(strings.TrimPrefix(cmd.Value, "```sh\n"), "\n```")
			if strings.Contains(inner, "```") {
				t.Errorf("command content can break the fence: %q", cmd.Value)
			}
		})
	}
}

func TestBuildEmbedResolutionReasons(t *testing.T) {
	entry := approval.Entry{
		Explanation: "目的: テストです。",
		TargetName:  "local",
		Command:     "echo hi",
	}

	denied := buildEmbed(entry, &approval.Resolution{Kind: approval.OutcomeDeny}, false)
	if got := fieldByName(t, denied, "結果").Value; got != "拒否済み" {
		t.Errorf("denied result = %q, want %q", got, "拒否済み")
	}

	startErr := buildEmbed(entry, &approval.Resolution{Kind: approval.OutcomeStartError, Reason: "start failed"}, false)
	if got := fieldByName(t, startErr, "結果").Value; got != "実行を開始できませんでした\nstart failed" {
		t.Errorf("start error result = %q", got)
	}
}
