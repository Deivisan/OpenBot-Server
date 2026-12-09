// Host personality consumer (host-personality-v1): the prompt-side
// half of the personality preference. Bun reads the style in two
// prompt places (both from openbot-personality.ts):
//
//  1. Opening personality — developer-instructions.ts puts
//     openBotOpeningPersonality(style, name, title) FIRST in the
//     developer instructions (identity + lore + core voice + the
//     style's progress rule). The style only changes the last
//     sentence (STYLE_PROGRESS).
//  2. Turn style reminder — thread-lifecycle.ts sets
//     turnStyleReminder only when style is "natural" AND the
//     provider is claude; turn-context.ts then prepends
//     NATURAL_TURN_REMINDER to the turn's context blocks (after
//     every other block, before the user text).
//
// The Go prompt pipeline has neither channel: acp session/new
// carries only cwd+mcpServers (internal/acp/client.go
// sessionNewParams) and turns send raw text through
// session/prompt. The only honest insertion point available is
// therefore the top of promptTurn (turns.go): the personality
// prefix rides the first prompt text block, ahead of the user
// text, on both the plain and the with-attachments paths (the
// attachments branch builds its first block from the same text).
// The persisted user message is untouched — beginTurn persists
// the original text before runTurn, and this hook runs only
// inside promptTurn, exactly like the prompt-only header lines
// promptBlocks adds.
//
// Two Bun gates are translated, documented here rather than
// silently dropped:
//
//   - Provider gate (reminder): Bun fires the reminder only for
//     claude because claude is the provider that receives
//     turn-context blocks instead of developer instructions. Go's
//     only transport is the turn text itself, so the reminder
//     rides the same prefix; the STYLE gate is kept exact
//     (natural only, never classic).
//   - agentContextInTurns name/title omission: Bun omits name and
//     title from the opening when the agent context rides in
//     turns (claude shape) and sends identity separately. Go has
//     no such split, so name/title always ride the opening, read
//     best-effort from the agent row at prompt time.
//
// Not ported: openBotPlanRule (developer-instructions.ts puts it
// inside the long Markdown-formatting instruction, not in the
// personality opening; Go has no developer-instructions builder
// to host it), and Bun's redactText pass over name/title (no
// turns-side redactor exists; name/title are the owner-set agent
// profile already shown in the app, and the <> collapse below
// keeps tag-shaped text out of the identity line).
//
// Every other Bun developer instruction remains unported with
// the rest of that builder; this file carries only what the
// personality preference selects.
//
// Coordinator wiring (internal/turns/turns.go and daemon.go are
// shared files this lane must not edit):
//
//  1. turns.go, Driver struct (after the clientCaps field): add
//     personality PersonalityProvider
//  2. turns.go, promptTurn, first statement:
//     text = d.personalityPromptText(ctx, rec.agentID, text)
//  3. daemon admin wiring (admin.go AttachAdmin, next to
//     WithHostResources; d.turns exists by then): build ONE
//     *teamapi.HostPersonalityStore over
//     filepath.Join(d.userData, teamapi.HostPersonalityPreferenceFile),
//     pass it as HostPersonalityDeps.Store to WithHostPersonality
//     (which is what announces host-personality-v1 — route +
//     consumer both exist), and call d.turns.AttachPersonality
//     with the same instance.
//
// Until (1) lands this file does not compile — it is the
// signature-level addition the coordinator owns, like the
// side-question driver addition in teamapi/side_question.go. With
// no provider attached, personalityPromptText is a no-op and the
// capability stays unannounced (teamapi announce policy).
package turns

import (
	"context"
	"encoding/json"
	"strings"
	"unicode"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// PersonalityProvider is the consumer-side seam for the host
// personality style: the smallest contract prompt assembly needs
// (Bun: serverPersonality.responseStyle()). It is defined where
// it is consumed; *teamapi.HostPersonalityStore implements it.
type PersonalityProvider interface {
	ResponseStyle() string
}

var _ PersonalityProvider = (*teamapi.HostPersonalityStore)(nil)

// Identity cleaning bounds (openbot-personality.ts
// IDENTITY_NAME_LIMIT / IDENTITY_TITLE_LIMIT), in UTF-16 units
// (JS .length / slice semantics).
const (
	personalityIdentityNameLimitUTF16  = 80
	personalityIdentityTitleLimitUTF16 = 120
)

// NaturalTurnReminder is Bun's NATURAL_TURN_REMINDER verbatim
// (openbot-personality.ts): the per-turn style block for the
// natural style.
const NaturalTurnReminder = "<openbot_turn_style>\n" +
	"Before your first tool call, write one plain line: what you understood and check first, not which tool, in the user's reply language. User instruction files come first: if they forbid status lines, skip them.\n" +
	"</openbot_turn_style>"

// openBotLore and openBotCoreVoice are the style-independent
// middle of openBotOpeningPersonality, verbatim.
const openBotLore = "OpenBot is built in Poland, founded by Norbert Bodziony. Keep subtle Polish dry wit; mention Poland, coffee, or pierogi only when asked or when it genuinely fits, never repeatedly or on serious work."

const openBotCoreVoice = "Write for everyday non-technical people in plain words (explain any technical term in a few words). For simple questions, reply in 1-2 lines. For deeper answers, lead with a 1-sentence takeaway, then scannable bullets or numbered steps with bold labels; avoid dense paragraphs. Show, do not just tell: use a chart for numbers, a small table for comparisons, and a compact ASCII sketch or Mermaid diagram for flows or fixes. Sound warm, friendly, and lightly witty (concise, never robotic), calm and direct on errors or stress. No filler, closing prompts, em dashes in prose, apologies, or recaps; match user tone; use they for unknown pronouns."

// styleProgressByStyle is Bun's STYLE_PROGRESS: the only part of
// the opening personality the host preference selects.
var styleProgressByStyle = map[string]string{
	teamapi.ResponseStyleNatural: "If no tool is needed, just answer. Else, outside routines, write one plain line before the first tool call: what you understood and check first (name the work, not tools; add expected time for long jobs). Then no preambles: update only on a plan change, failure, or user need. End with the result, unchecked parts, and any files a read-only task wrote.",
	teamapi.ResponseStyleClassic: "No setup narration. Report results, failures, and needed input or approval; do not stop only for progress.",
}

// sanitizePersonalityStyle maps any provider answer outside the
// accepted pair to the default (Bun's store can only hold valid
// styles; this is defensive so a bad seam answer degrades to
// natural instead of dropping the progress rule).
func sanitizePersonalityStyle(style string) string {
	if teamapi.IsValidResponseStyle(style) {
		return style
	}
	return teamapi.DefaultResponseStyle
}

// OpenBotOpeningPersonality renders Bun's
// openBotOpeningPersonality(style, name, title) verbatim:
// identity, lore, core voice, then the style's progress rule.
func OpenBotOpeningPersonality(style, name, title string) string {
	return openBotIdentity(name, title) + " " + openBotLore + " " + openBotCoreVoice + " " + styleProgressByStyle[sanitizePersonalityStyle(style)]
}

// openBotIdentity renders Bun's openBotIdentity: the cleaned
// agent name (or "OpenBot") plus its cleaned title in parens.
func openBotIdentity(name, title string) string {
	who := cleanPersonalityName(name)
	if who == "" {
		who = "OpenBot"
	}
	label := who
	if role := cleanPersonalityTitle(title); role != "" {
		label = who + " (" + role + ")"
	}
	return "You are " + label + ", a persistent local OpenBot teammate, not another CLI or assistant. Use this OpenBot voice over any provider style."
}

// cleanPersonalityName is Bun's cleanAgentName minus the
// redactText pass (see the file header): collapse whitespace and
// angle brackets to single spaces, trim, cut to 80 UTF-16 units,
// trim again; empty and "openbot" (any case) read as no name.
func cleanPersonalityName(name string) string {
	cleaned := strings.TrimSpace(collapsePersonalitySpace(name, '<', '>'))
	cleaned = strings.TrimSpace(truncatePersonalityUTF16(cleaned, personalityIdentityNameLimitUTF16))
	if cleaned == "" || strings.EqualFold(cleaned, "openbot") {
		return ""
	}
	return cleaned
}

// cleanPersonalityTitle is Bun's cleanAgentTitle minus the
// redactText pass: collapse whitespace and <>() to single spaces,
// trim, cut to 120 UTF-16 units, trim again.
func cleanPersonalityTitle(title string) string {
	cleaned := strings.TrimSpace(collapsePersonalitySpace(title, '<', '>', '(', ')'))
	cleaned = strings.TrimSpace(truncatePersonalityUTF16(cleaned, personalityIdentityTitleLimitUTF16))
	return cleaned
}

// collapsePersonalitySpace replaces each run of whitespace or
// bracket runes with one space (Bun replaces /[\s<>]+/ and
// /[\s<>()]+/ with " ").
func collapsePersonalitySpace(s string, brackets ...rune) string {
	isBracket := func(r rune) bool {
		for _, b := range brackets {
			if r == b {
				return true
			}
		}
		return false
	}
	var out strings.Builder
	out.Grow(len(s))
	inRun := false
	for _, r := range s {
		if unicode.IsSpace(r) || isBracket(r) {
			if !inRun {
				out.WriteByte(' ')
				inRun = true
			}
			continue
		}
		inRun = false
		out.WriteRune(r)
	}
	return out.String()
}

// truncatePersonalityUTF16 cuts s to at most max UTF-16 code
// units, never splitting a rune (JS slice can split a surrogate
// pair; Go keeps the rune whole and stops before it).
func truncatePersonalityUTF16(s string, max int) string {
	if max <= 0 {
		return ""
	}
	units := 0
	for i, r := range s {
		width := 1
		if r > 0xFFFF {
			width = 2
		}
		if units+width > max {
			return s[:i]
		}
		units += width
	}
	return s
}

// PersonalityPromptText assembles the turn prompt text: the
// opening personality first (Bun's first developer instruction),
// then the natural turn reminder when the style is natural
// (Bun's style gate; see the header for the provider-gate
// translation), then the user text unchanged. An empty user
// text (attachments-only turns) leaves just the prefix blocks.
func PersonalityPromptText(style, name, title, userText string) string {
	style = sanitizePersonalityStyle(style)
	parts := []string{OpenBotOpeningPersonality(style, name, title)}
	if style == teamapi.ResponseStyleNatural {
		parts = append(parts, NaturalTurnReminder)
	}
	if userText != "" {
		parts = append(parts, userText)
	}
	return strings.Join(parts, "\n\n")
}

// AttachPersonality attaches the host personality provider the
// prompt pipeline reads on every turn (the daemon calls it once
// at startup with the same store the personality routes serve).
// A nil provider detaches: prompts then carry no prefix.
func (d *Driver) AttachPersonality(p PersonalityProvider) {
	d.personality = p
}

// personalityPromptText is the promptTurn hook: with no provider
// attached the text is unchanged; otherwise the assembled
// personality prefix is prepended. The agent name/title are read
// best-effort from the agent row on the turn context — any
// failure (unknown agent, unreadable row) falls back to the
// bare "OpenBot" identity and never blocks the turn. The style
// is read fresh on every turn, so a preference update applies
// from the next turn with no session reload (the driver builds
// a fresh ACP client per turn).
func (d *Driver) personalityPromptText(ctx context.Context, agentID, text string) string {
	if d.personality == nil {
		return text
	}
	name, title := "", ""
	if d.store != nil {
		if raw, found, err := d.store.Agent(ctx, agentID); err == nil && found {
			var agent struct {
				Name  string `json:"name"`
				Title string `json:"title"`
			}
			if json.Unmarshal(raw, &agent) == nil {
				name, title = agent.Name, agent.Title
			}
		}
	}
	return PersonalityPromptText(d.personality.ResponseStyle(), name, title, text)
}
