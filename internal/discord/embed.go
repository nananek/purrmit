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

func buildEmbed(e approval.Entry, res *approval.Resolution) Embed {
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
	description = truncateRunes(description, embedMaxDescription)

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
	add("ターゲット", e.TargetName, true)
	add("cwd", e.Cwd, false)
	add("期限", expiry, true)

	// Reserve space for the base fields above before adding long command or
	// file contents, so the embed stays within Discord's 6000-character limit.
	budget := embedMaxTotal - used
	if budget < 0 {
		budget = 0
	}
	addLong := func(name, value string) {
		if value == "" {
			return
		}
		if len(fields) >= embedMaxFields {
			return
		}
		chunks := splitRunes(value, embedMaxFieldValue)
		for i, chunk := range chunks {
			if len(fields) >= embedMaxFields {
				break
			}
			fieldName := name
			if i > 0 {
				fieldName = name + "（続き）"
			}
			fieldName = truncateRunes(fieldName, embedMaxFieldName)
			cost := runeLen(fieldName) + runeLen(chunk)
			if cost > budget {
				// Truncate the last chunk that fits and mark that the rest
				// was omitted, as required by Discord's embed limits.
				suffix := "…（以下省略）"
				room := budget - runeLen(fieldName) - runeLen(suffix)
				if room > 0 {
					fields = append(fields, EmbedField{Name: fieldName, Value: truncateRunes(chunk, room) + suffix})
					used += runeLen(fieldName) + runeLen(fields[len(fields)-1].Value)
					budget = 0
				}
				break
			}
			fields = append(fields, EmbedField{Name: fieldName, Value: chunk})
			used += cost
			budget -= cost
		}
	}

	if protocol.IsFileKind(e.Kind) {
		addLong("ファイル操作", e.Kind+" "+e.Path)
		if e.Content != "" {
			addLong("新しい内容", e.Content)
		}
		if e.Patch != "" {
			addLong("patch", e.Patch)
		}
	}
	addLong("コマンド", e.Command)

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
