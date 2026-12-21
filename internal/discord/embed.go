package discord

import (
	"fmt"
	"strings"
	"time"

	"github.com/nananek/purrmit/internal/approval"
	"github.com/nananek/purrmit/internal/protocol"
)

const (
	embedColorPending   = 0x5865F2
	embedColorApproved  = 0x57F287
	embedColorDenied    = 0xED4245
	embedColorQuestion  = 0xFEE75C
	embedColorExpired   = 0x99AAB5
	embedColorCanceled  = 0x99AAB5
	embedMaxDescription = 4096
	embedMaxFieldName   = 256
	embedMaxFieldValue  = 1024
	embedMaxFields      = 25
	embedMaxTotal       = 6000
	embedMaxTitle       = 256
)

func pendingComponents(id string) []Component {
	return []Component{{
		Type: ComponentActionRow,
		Components: []Component{
			{Type: ComponentButton, Style: ButtonStyleSuccess, Label: "承認", CustomID: customID("approve", id)},
			{Type: ComponentButton, Style: ButtonStyleDanger, Label: "拒否", CustomID: customID("deny", id)},
			{Type: ComponentButton, Style: ButtonStyleSecondary, Label: "質問", CustomID: customID("question", id)},
		},
	}}
}

func buildEmbed(e approval.Entry, res *approval.Resolution, splitLongBlocks bool) Embed {
	status := "承認待ち"
	title := "purrmit 承認依頼"
	color := embedColorPending
	if res != nil {
		status = resolutionStatus(res.Kind)
		title = "承認依頼（" + status + "）"
		switch res.Kind {
		case approval.OutcomeAllow:
			color = embedColorApproved
		case approval.OutcomeDeny:
			color = embedColorDenied
		case approval.OutcomeQuestion:
			color = embedColorQuestion
		case approval.OutcomeTimeout:
			color = embedColorExpired
		case approval.OutcomeCanceled:
			color = embedColorCanceled
		case approval.OutcomeStartError:
			color = embedColorDenied
		}
	}

	description := e.Explanation
	if strings.TrimSpace(description) == "" {
		description = "（説明なし）"
	}
	description = fencedBlock("", truncateRunes(neutralizeFences(description), embedMaxDescription-8))

	expires := e.ExpiresAt
	if expires.IsZero() {
		expires = time.Now().UTC()
	}
	expiry := fmt.Sprintf("<t:%d:R>", expires.UTC().Unix())

	fields := make([]EmbedField, 0, 8)
	used := runeLen(title) + runeLen(description)

	add := func(name, value string, inline bool) {
		if value == "" {
			value = "-"
		}
		name = truncateRunes(name, embedMaxFieldName)
		value = truncateRunes(value, embedMaxFieldValue)
		if len(fields) >= embedMaxFields {
			return
		}
		cost := runeLen(name) + runeLen(value)
		if used+cost > embedMaxTotal {
			return
		}
		fields = append(fields, EmbedField{Name: name, Value: value, Inline: inline})
		used += cost
	}

	if res != nil {
		detail := status
		switch res.Kind {
		case approval.OutcomeDeny:
			if strings.TrimSpace(res.Reason) != "" {
				detail += "\n理由: " + res.Reason
			}
		case approval.OutcomeQuestion:
			if strings.TrimSpace(res.Question) != "" {
				detail += "\n回答: " + res.Question
			}
		case approval.OutcomeStartError:
			if strings.TrimSpace(res.Reason) != "" {
				detail += "\n" + res.Reason
			}
		}
		add("結果", detail, false)
	}
	add("ターゲット", inlineCode(e.TargetName), true)
	add("cwd", inlineCode(e.Cwd), false)
	add("期限", expiry, true)

	// Long values go into a single fenced field by default, truncated when
	// they exceed the field value or remaining embed total limit. When
	// splitLongBlocks is enabled, they are split across continuation fields
	// instead, with the same limits enforced.
	addLong := func(name, value, lang string) {
		if value == "" {
			return
		}
		if len(fields) >= embedMaxFields {
			return
		}
		overhead := len("```") + len(lang) + 1 + 1 + len("```")
		content := neutralizeFences(value)
		if splitLongBlocks {
			chunks := splitRunes(content, embedMaxFieldValue-overhead)
			for i, chunk := range chunks {
				if len(fields) >= embedMaxFields {
					break
				}
				fieldName := name
				if i > 0 {
					fieldName = name + "（続き）"
				}
				fieldName = truncateRunes(fieldName, embedMaxFieldName)
				fieldValue := fencedBlock(lang, chunk)
				cost := runeLen(fieldName) + runeLen(fieldValue)
				remaining := embedMaxTotal - used
				if cost > remaining {
					// Truncate the last chunk that fits and mark that the rest
					// was omitted, as required by Discord's embed limits.
					suffix := "…（以下省略）"
					room := remaining - runeLen(fieldName) - overhead - runeLen(suffix)
					if room > 0 {
						fieldValue = fencedBlock(lang, truncateRunes(chunk, room)+suffix)
						fields = append(fields, EmbedField{Name: fieldName, Value: fieldValue})
						used += runeLen(fieldName) + runeLen(fieldValue)
					}
					break
				}
				fields = append(fields, EmbedField{Name: fieldName, Value: fieldValue})
				used += cost
			}
			return
		}
		fieldName := truncateRunes(name, embedMaxFieldName)
		room := embedMaxFieldValue - overhead
		if remaining := embedMaxTotal - used - runeLen(fieldName) - overhead; remaining < room {
			room = remaining
		}
		if runeLen(content) > room {
			suffix := "…（以下省略）"
			room -= runeLen(suffix)
			if room <= 0 {
				return
			}
			content = truncateRunes(content, room) + suffix
		}
		fieldValue := fencedBlock(lang, content)
		fields = append(fields, EmbedField{Name: fieldName, Value: fieldValue})
		used += runeLen(fieldName) + runeLen(fieldValue)
	}

	if protocol.IsFileKind(e.Kind) {
		add("ファイル操作", e.Kind+" "+inlineCode(e.Path), false)
		if e.Content != "" {
			addLong("新しい内容", e.Content, "")
		}
		if e.Patch != "" {
			addLong("patch", e.Patch, "diff")
		}
	}
	addLong("コマンド", e.Command, "sh")

	if len(fields) > embedMaxFields {
		fields = fields[:embedMaxFields]
	}
	return Embed{
		Title:       truncateRunes(title, embedMaxTitle),
		Description: description,
		Color:       color,
		Fields:      fields,
	}
}

// fencedBlock wraps s in a Markdown code fence for the given language
// (an empty language gives a plain fence), so the value renders in
// monospace with line breaks preserved.
func fencedBlock(lang, s string) string {
	return "```" + lang + "\n" + s + "\n```"
}

// inlineCode renders s as inline code. Empty input stays empty so the
// caller can substitute a placeholder of its own.
func inlineCode(s string) string {
	if s == "" {
		return ""
	}
	return "`" + strings.ReplaceAll(s, "`", "'") + "`"
}

// neutralizeFences breaks up triple backticks inside a value so the
// content cannot close the surrounding code fence early.
func neutralizeFences(s string) string {
	return strings.ReplaceAll(s, "```", "` ` `")
}

func resolutionStatus(kind approval.OutcomeKind) string {
	switch kind {
	case approval.OutcomeAllow:
		return "承認済み"
	case approval.OutcomeDeny:
		return "拒否済み"
	case approval.OutcomeQuestion:
		return "質問済み"
	case approval.OutcomeTimeout:
		return "期限切れ"
	case approval.OutcomeCanceled:
		return "取り消し"
	case approval.OutcomeStartError:
		return "実行を開始できませんでした"
	default:
		return "解決済み"
	}
}

func runeLen(s string) int {
	return len([]rune(s))
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max == 1 {
		return "…"
	}
	return string(r[:max-1]) + "…"
}

func splitRunes(s string, max int) []string {
	if max <= 0 || s == "" {
		return nil
	}
	r := []rune(s)
	var out []string
	for len(r) > 0 {
		n := max
		if len(r) < n {
			n = len(r)
		}
		out = append(out, string(r[:n]))
		r = r[n:]
	}
	return out
}
