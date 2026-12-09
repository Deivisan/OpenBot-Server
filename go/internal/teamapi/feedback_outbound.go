package teamapi

import (
	"encoding/json"
	"strconv"
	"strings"
)

// Feedback outbound card identity (Bun contracts/src/feedback.ts:515-552;
// producers in src/backend/agent/openbot-tool-router.ts #sendFeedback and
// src/backend/agent/feedback-withdrawal.ts #markWithdrawn).
//
// What Bun actually emits outbound for feedback is NOT a bridge event:
// after a successful GitHub send the tool router posts a system
// conversation card (`#postSystemCard`, openbot-tool-router.ts:1777-1811)
// with itemType `feedback-sent:<issueNumber>`, text
// `Sent to the OpenBot team: {title}` (i18n en status.agent.feedbackSent),
// persisted with conversation eventType `feedback.sent`; a successful
// withdraw rewrites such cards to itemType `feedback-withdrawn:<n>`, text
// `Removed from GitHub: {title}`, eventType `feedback.withdrawn`
// (feedback-withdrawal.ts:95-127). The phone learns both through the
// normal conversation projection (app-message-projection reads
// feedbackSentIssue off the wire message). There is no
// `{type:"feedback.sent"}` bridge frame in Bun — grep of team-client and
// team-protocol finds none — so none is invented here.
//
// Headless parity (the parity target of this host): the Bun headless
// host never wires the producer. packages/server-headless/src/main.ts
// contains zero occurrences of "feedback": AgentService is built without
// feedback/feedbackSender (defaults null, agent-service.ts:545-546), so
// #sendFeedback always takes the form-link branch
// (`!sender || !facts.version || !facts.os`, tool-router:1673) — no
// approval hold, no card — and FeedbackWithdrawal.withdraw answers
// `signedOut` without rewriting (feedback-withdrawal.ts:66). The full
// producer exists only in the Electron host, which wires feedbackSender
// (application-services.ts:2448-2451). This file therefore provides the
// card identity layer the future Go producers attach to; it announces
// nothing by itself (see feedback_routes.go for the route announce rule).
//
// Go deviation, documented: Bun's feedbackSentIssue also requires
// source == "system" on the wire message. Go's InsertMessage JSON has no
// source key (sqlstore.go InsertMessageWithAttachments) and
// projectMessageRow does not project system authors at all
// (conversation.go). The parser below keys on author+status+itemType over
// stored rows — producer-internal identity only. Making the card visible
// to the phone (system author in the projection, itemType/source on the
// wire ConversationMessage) is a coordinator-owned projection change,
// not silently folded into this lane.

// Conversation-store event types for the two card transitions (Bun
// persistConversationChanges eventType values). These ride the stored
// thread revision, never the bridge event stream.
const (
	FeedbackSentEventType      = "feedback.sent"
	FeedbackWithdrawnEventType = "feedback.withdrawn"
)

// FeedbackRepository is the GitHub repository card URLs point at
// (contracts/feedback.ts FEEDBACK_REPOSITORY).
const FeedbackRepository = "nightly-labs/openbot"

const (
	feedbackSentItemTypePrefix      = "feedback-sent:"
	feedbackWithdrawnItemTypePrefix = "feedback-withdrawn:"
	// feedbackCardMaxNumber is JS Number.MAX_SAFE_INTEGER: Bun accepts an
	// issue number only when Number.isSafeInteger(number) && number >= 1,
	// and the digit tail is at most 16 digits ([1-9][0-9]{0,15}).
	feedbackCardMaxNumber = int64(9007199254740991)
)

// FeedbackSentCardTextPrefix is the en source text with an empty title
// (status.agent.feedbackSent), which Bun also uses to strip the prefix
// back off a sent card's text (feedback-withdrawal.ts cardTitle). English
// only: this host has no i18n table yet (turns/uiblocks.go precedent).
const FeedbackSentCardTextPrefix = "Sent to the OpenBot team: "

// FeedbackWithdrawnCardTextPrefix is the en source text for a withdrawn
// card (status.agent.feedbackWithdrawn).
const FeedbackWithdrawnCardTextPrefix = "Removed from GitHub: "

// FeedbackSentItemType builds the sent-card itemType for an issue number
// (`feedback-sent:<n>`; contracts/feedback.ts feedbackSentItemType).
func FeedbackSentItemType(number int64) (string, error) {
	return feedbackCardItemType(feedbackSentItemTypePrefix, number)
}

// FeedbackWithdrawnItemType builds the withdrawn-card itemType for an
// issue number (`feedback-withdrawn:<n>`).
func FeedbackWithdrawnItemType(number int64) (string, error) {
	return feedbackCardItemType(feedbackWithdrawnItemTypePrefix, number)
}

func feedbackCardItemType(prefix string, number int64) (string, error) {
	if number < 1 || number > feedbackCardMaxNumber {
		return "", errInvalid("issue number is invalid")
	}
	return prefix + strconv.FormatInt(number, 10), nil
}

// FeedbackCardIssue is a parsed feedback card identity
// (contracts/feedback.ts FeedbackCardIssue).
type FeedbackCardIssue struct {
	Number    int64
	URL       string
	Withdrawn bool
}

// ParseFeedbackCardIssue parses a feedback card identity from a stored
// message's author/status/itemType, mirroring feedbackSentIssue minus the
// source check (see the deviation note above): author and status must be
// exactly "system"/"completed", the itemType must carry the
// feedback-sent:/feedback-withdrawn: prefix, and the digit tail must
// match ^[1-9][0-9]{0,15}$ and fit a safe integer.
func ParseFeedbackCardIssue(author, status, itemType string) (FeedbackCardIssue, bool) {
	if author != "system" || status != "completed" {
		return FeedbackCardIssue{}, false
	}
	withdrawn := false
	var digits string
	switch {
	case strings.HasPrefix(itemType, feedbackWithdrawnItemTypePrefix):
		withdrawn = true
		digits = strings.TrimPrefix(itemType, feedbackWithdrawnItemTypePrefix)
	case strings.HasPrefix(itemType, feedbackSentItemTypePrefix):
		digits = strings.TrimPrefix(itemType, feedbackSentItemTypePrefix)
	default:
		return FeedbackCardIssue{}, false
	}
	if !feedbackCardDigitsOK(digits) {
		return FeedbackCardIssue{}, false
	}
	number, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || number < 1 || number > feedbackCardMaxNumber {
		return FeedbackCardIssue{}, false
	}
	return FeedbackCardIssue{
		Number:    number,
		URL:       "https://github.com/" + FeedbackRepository + "/issues/" + digits,
		Withdrawn: withdrawn,
	}, true
}

func feedbackCardDigitsOK(digits string) bool {
	if digits == "" || len(digits) > 16 || digits[0] < '1' || digits[0] > '9' {
		return false
	}
	for i := 1; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	return true
}

// FeedbackCardIssueFromRow parses the card identity and text out of one
// stored message row: author/status come from the row columns, itemType
// and text from the persisted message JSON (InsertMessage shape). ok is
// false for any row that is not a feedback card.
func FeedbackCardIssueFromRow(row *MessageRow) (FeedbackCardIssue, string, bool) {
	if row == nil || row.MessageJSON == "" {
		return FeedbackCardIssue{}, "", false
	}
	var parsed struct {
		ItemType string `json:"itemType"`
		Text     string `json:"text"`
	}
	if err := json.Unmarshal([]byte(row.MessageJSON), &parsed); err != nil {
		return FeedbackCardIssue{}, "", false
	}
	issue, ok := ParseFeedbackCardIssue(row.Author, row.Status, parsed.ItemType)
	if !ok {
		return FeedbackCardIssue{}, "", false
	}
	return issue, parsed.Text, true
}

// FeedbackSentCardText renders a sent card's text for a report title
// (tool-router #postSystemCard text argument).
func FeedbackSentCardText(title string) string {
	return FeedbackSentCardTextPrefix + title
}

// FeedbackCardTitle strips the sent prefix off a card text, like Bun's
// cardTitle: a text without the prefix is returned unchanged.
func FeedbackCardTitle(text string) string {
	return strings.TrimPrefix(text, FeedbackSentCardTextPrefix)
}

// FeedbackWithdrawnCardText renders the withdrawn text for a sent card's
// current text (#markWithdrawn removed()).
func FeedbackWithdrawnCardText(sentText string) string {
	return FeedbackWithdrawnCardTextPrefix + FeedbackCardTitle(sentText)
}
