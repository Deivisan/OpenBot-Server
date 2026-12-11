package ingress

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/webrtc"
)

// Wire constants for the ingress socket, mirroring the fork pin
// e65d5921e7: packages/contracts/src/signal-protocol/telegram-route.ts
// (TELEGRAM_CAPABILITY, TELEGRAM_UPDATE_BYTES_LIMIT), messages.ts
// (SignalClientMessage hello / telegram-call / ingress-routes) and
// signal-ingress.ts (timeouts, backoff).
const (
	telegramCapability      = "telegram"
	ingressRoutesCapability = "ingress-routes"

	// telegramUpdateBytesLimit is the decoded size cap of one
	// telegram-delivery body (TELEGRAM_UPDATE_BYTES_LIMIT).
	telegramUpdateBytesLimit = 64 * 1024

	// slackDeliveryBodyBytesLimit is the decoded size cap of one
	// slack-delivery body (SLACK_DELIVERY_BODY_BYTES_LIMIT).
	slackDeliveryBodyBytesLimit = 512 * 1024

	// slackDeliveryResponseBytesLimit is the cap of a
	// slack-delivery-result answer body
	// (SLACK_DELIVERY_RESPONSE_BYTES_LIMIT): a longer answer body
	// is dropped from the result, like Bun.
	slackDeliveryResponseBytesLimit = 4 * 1024

	// discordRouteGuildsLimit caps the guild list of one
	// discord-session (DISCORD_ROUTE_GUILDS_LIMIT).
	discordRouteGuildsLimit = 32

	// discordAPIPath is the relay path of the Discord API
	// (DISCORD_API_PATH): the session URL is the signal origin
	// with this path, and Discord calls are plain HTTP POSTs to
	// it — never socket messages.
	discordAPIPath = "/v1/discord/api"

	// telegramCallMethods are the methods the Signal relay accepts in
	// a telegram-call (TELEGRAM_CALL_METHODS).
	telegramCallMethods = "getMe sendMessage editMessageText deleteMessage setMessageReaction answerCallbackQuery leaveChat getFile sendDocument"
)

// SlackDelivery is one Slack event/interactivity payload received
// on the ingress socket (Bun slack-delivery). Body is the raw
// delivery body; it is never logged.
type SlackDelivery struct {
	RequestID   string
	TeamID      string
	Kind        string // "events" | "interactivity"
	RetryNum    *int   // nil when the server sent null
	RetryReason string
	Body        []byte
}

// SlackAnswer is the answer to a slack-delivery (Bun
// IngressAnswer): the status the relay returns to Slack, plus an
// optional body the relay sends back as the delivery response
// (only when ContentType is set and the body fits
// slackDeliveryResponseBytesLimit). Statuses are 200, 400, 401,
// 404 or 503.
type SlackAnswer struct {
	Status      int
	ContentType string // "application/json" | "text/plain" | ""
	Body        string
}

// DiscordDelivery is one Discord event received on the ingress
// socket (Bun discord-delivery). Delivery is the raw delivery
// JSON ({kind: message|interaction|removed, ...}); it is never
// logged. There is no answer: unlike Slack, Discord deliveries
// get no result message back.
type DiscordDelivery struct {
	GuildID  string
	Kind     string // "message" | "interaction" | "removed"
	Delivery json.RawMessage
}

var (
	errInvalidIngressMessage = errors.New("ingress: Signal returned an invalid message")

	telegramBotIDPattern  = regexp.MustCompile(`^[0-9]{1,20}$`)
	telegramChatIDPattern = regexp.MustCompile(`^-?[0-9]{1,20}$`)
	// telegramLinkCodePattern mirrors the Bun link-code validation
	// (TELEGRAM_LINK_CODE_PATTERN): 32-64 URL-safe characters.
	telegramLinkCodePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{32,64}$`)
	// startCommand mirrors telegram-updates.ts START_COMMAND:
	// /start, optionally @bot, optionally one argument.
	startCommand = regexp.MustCompile(`^/start(?:@[A-Za-z0-9_]{1,64})?(?:\s+(\S+))?\s*$`)
)

// helloRoutes are the route tickets the hello carries: one per
// platform held. A nil ticket omits the route from the hello.
type helloRoutes struct {
	Telegram *string
	Slack    *string
	Discord  *string
}

// helloMessage builds the ingress hello: peer "ingress" with the
// bootstrap ticket and, when a route was issued, its ticket. No
// ingressResume: this host does not implement resume grants, so
// it never advertises them.
func helloMessage(token string, routes helloRoutes) []byte {
	msg := map[string]any{
		"type":    "hello",
		"version": webrtc.SignalProtocolVersion,
		"peer":    "ingress",
		"token":   token,
	}
	if routes.Telegram != nil {
		msg["telegramRoute"] = *routes.Telegram
	}
	if routes.Slack != nil {
		msg["slackRoute"] = *routes.Slack
	}
	if routes.Discord != nil {
		msg["discordRoute"] = *routes.Discord
	}
	data, _ := json.Marshal(msg)
	return data
}

// slackDeliveryResultMessage builds one slack-delivery-result: the
// answer to a slack-delivery. The body rides only when the
// handler set a content type and the body fits the response
// limit, like Bun.
func slackDeliveryResultMessage(requestID string, ans SlackAnswer) []byte {
	msg := map[string]any{
		"type":      "slack-delivery-result",
		"version":   webrtc.SignalProtocolVersion,
		"requestId": requestID,
		"status":    ans.Status,
	}
	if ans.ContentType != "" && ans.Body != "" && len(ans.Body) <= slackDeliveryResponseBytesLimit {
		msg["contentType"] = ans.ContentType
		msg["body"] = ans.Body
	}
	data, _ := json.Marshal(msg)
	return data
}

// discordAPIURL derives the Discord API URL from a Signal URL
// (Bun discordApiUrl): same origin, DISCORD_API_PATH, no query
// or fragment. "" when the Signal URL does not parse.
func discordAPIURL(signalURL string) string {
	u, err := url.Parse(signalURL)
	if err != nil {
		return ""
	}
	switch u.Scheme {
	case "ws":
		u.Scheme = "http"
	case "wss":
		u.Scheme = "https"
	default:
		return ""
	}
	u.Path = discordAPIPath
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// telegramCallMessage builds one telegram-call request.
func telegramCallMessage(requestID, botID, method string, params json.RawMessage) []byte {
	msg := map[string]any{
		"type":      "telegram-call",
		"version":   webrtc.SignalProtocolVersion,
		"requestId": requestID,
		"botId":     botID,
		"method":    method,
		"params":    params,
	}
	data, _ := json.Marshal(msg)
	return data
}

// ingressRoutesMessage asks the Signal server to register a fresh
// telegram route ticket on the live socket.
func ingressRoutesMessage(requestID, telegramRoute string) []byte {
	msg := map[string]any{
		"type":          "ingress-routes",
		"version":       webrtc.SignalProtocolVersion,
		"requestId":     requestID,
		"telegramRoute": telegramRoute,
	}
	data, _ := json.Marshal(msg)
	return data
}

// requestIDFallback is the process-unique counter for newRequestID
// when the CSPRNG is unavailable (practically unreachable): the ids
// only need process-local uniqueness for in-flight correlation.
var requestIDFallback atomic.Uint64

// newRequestID mints a 32-hex-char request id (Bun: randomUUID
// without dashes). A CSPRNG failure falls back to a
// timestamp+counter id instead of panicking the long-lived host.
func newRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("nocsprng-%d-%d", time.Now().UnixNano(), requestIDFallback.Add(1))
}

// serverMessage is one decoded Signal server message for the ingress
// socket. Only the fields this socket consumes are decoded; the
// rest of the Signal protocol (peer-ready, offers, webhooks,
// github, watch, queued deliveries) never arrives on an ingress
// socket and decodes as Type "other".
type serverMessage struct {
	Type string

	// ready
	Capabilities []string

	// ingress-routes-result
	RequestID string
	Status    string

	// ingress-resume
	Token     string
	ExpiresAt int64

	// telegram-delivery
	BotID      string
	ChatID     string
	Body       []byte
	Linked     bool
	HasLinked  bool
	BodyBase64 string

	// telegram-call-result
	OK          bool
	HasOK       bool
	Result      json.RawMessage
	ErrorCode   int
	Description string
	// RetryAfter is the optional retry-after in seconds the relay
	// sends with a 429 (Telegram parameters.retry_after, flattened
	// to retryAfter by the relay — Bun TelegramCallAnswer). Zero
	// means the server sent none.
	RetryAfter int

	// slack-delivery
	SlackRequestID   string
	SlackTeamID      string
	SlackKind        string
	SlackRetryNum    *int
	SlackRetryReason string
	SlackBody        []byte

	// discord-session
	DiscordToken  string
	DiscordGuilds []string

	// discord-delivery
	DiscordGuildID  string
	DiscordKind     string
	DiscordDelivery json.RawMessage

	// error
	Code string
	Msg  string

	// go-away
	WithinMs int64
}

func stringField(raw map[string]json.RawMessage, key string) (string, bool) {
	var s string
	if err := json.Unmarshal(raw[key], &s); err != nil {
		return "", false
	}
	return s, true
}

func intField(raw map[string]json.RawMessage, key string) (int64, bool) {
	var n json.Number
	if err := json.Unmarshal(raw[key], &n); err != nil {
		return 0, false
	}
	v, err := n.Int64()
	if err != nil {
		return 0, false
	}
	return v, true
}

// decodeServerMessage parses and validates one Signal server message
// for the ingress socket, mirroring decodeSignalServerMessage in the
// fork (decode.ts). It returns (nil, nil) for an unknown type
// (ignored) and an error for a malformed known type — the caller
// closes the socket with 1002, like the Bun ingress.
func decodeServerMessage(data []byte) (*serverMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, errInvalidIngressMessage
	}
	version, ok := intField(raw, "version")
	if !ok || version != int64(webrtc.SignalProtocolVersion) {
		return nil, errInvalidIngressMessage
	}
	kind, ok := stringField(raw, "type")
	if !ok || kind == "" {
		return nil, errInvalidIngressMessage
	}
	msg := &serverMessage{Type: kind}
	switch kind {
	case "ready":
		if caps, present := raw["capabilities"]; present {
			var list []string
			if err := json.Unmarshal(caps, &list); err != nil {
				return nil, errInvalidIngressMessage
			}
			msg.Capabilities = list
		}
		return msg, nil
	case "ingress-routes-result":
		id, ok := stringField(raw, "requestId")
		if !ok || id == "" {
			return nil, errInvalidIngressMessage
		}
		status, ok := stringField(raw, "status")
		if !ok || (status != "accepted" && status != "refused") {
			return nil, errInvalidIngressMessage
		}
		msg.RequestID, msg.Status = id, status
		return msg, nil
	case "ingress-resume":
		token, ok := stringField(raw, "token")
		if !ok || token == "" {
			return nil, errInvalidIngressMessage
		}
		expires, ok := intField(raw, "expiresAt")
		if !ok {
			return nil, errInvalidIngressMessage
		}
		msg.Token, msg.ExpiresAt = token, expires
		return msg, nil
	case "telegram-delivery":
		botID, ok := stringField(raw, "botId")
		if !ok || !telegramBotIDPattern.MatchString(botID) {
			return nil, errInvalidIngressMessage
		}
		chatID, ok := stringField(raw, "chatId")
		if !ok || !telegramChatIDPattern.MatchString(chatID) {
			return nil, errInvalidIngressMessage
		}
		encoded, ok := stringField(raw, "bodyBase64")
		if !ok {
			return nil, errInvalidIngressMessage
		}
		body, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(body) == 0 || len(body) > telegramUpdateBytesLimit {
			return nil, errInvalidIngressMessage
		}
		if linked, present := raw["linked"]; present {
			var b bool
			if err := json.Unmarshal(linked, &b); err != nil || !b {
				return nil, errInvalidIngressMessage
			}
			msg.HasLinked, msg.Linked = true, true
		}
		msg.BotID, msg.ChatID, msg.Body, msg.BodyBase64 = botID, chatID, body, encoded
		return msg, nil
	case "telegram-call-result":
		id, ok := stringField(raw, "requestId")
		if !ok || id == "" {
			return nil, errInvalidIngressMessage
		}
		var okFlag bool
		if err := json.Unmarshal(raw["ok"], &okFlag); err != nil {
			return nil, errInvalidIngressMessage
		}
		msg.RequestID, msg.OK, msg.HasOK = id, okFlag, true
		if okFlag {
			if _, present := raw["result"]; !present {
				return nil, errInvalidIngressMessage
			}
			msg.Result = raw["result"]
			return msg, nil
		}
		code, ok := intField(raw, "errorCode")
		if !ok {
			return nil, errInvalidIngressMessage
		}
		desc, ok := stringField(raw, "description")
		if !ok {
			return nil, errInvalidIngressMessage
		}
		if len(desc) > 256 {
			desc = desc[:256]
		}
		msg.ErrorCode, msg.Description = int(code), desc
		// retryAfter is optional (Bun TelegramCallAnswer): a
		// number of seconds when the server sent one. It is read
		// float-tolerantly — a fractional value truncates — so a
		// relay that sends 2.5 does not poison the whole message.
		if rawRetry, present := raw["retryAfter"]; present {
			// A JSON string decodes into json.Number as the
			// string itself ("3" would parse as 3), so decode
			// into any first and only accept a real number.
			var v any
			if err := json.Unmarshal(rawRetry, &v); err != nil {
				return nil, errInvalidIngressMessage
			}
			f, ok := v.(float64)
			if !ok {
				return nil, errInvalidIngressMessage
			}
			msg.RetryAfter = int(f)
		}
		return msg, nil
	case "slack-delivery":
		id, ok := stringField(raw, "requestId")
		if !ok || id == "" {
			return nil, errInvalidIngressMessage
		}
		teamID, ok := stringField(raw, "teamId")
		if !ok || teamID == "" {
			return nil, errInvalidIngressMessage
		}
		kind, ok := stringField(raw, "kind")
		if !ok || (kind != "events" && kind != "interactivity") {
			return nil, errInvalidIngressMessage
		}
		msg.SlackRequestID, msg.SlackTeamID, msg.SlackKind = id, teamID, kind
		if retry, present := raw["retryNum"]; present {
			var v any
			if err := json.Unmarshal(retry, &v); err != nil {
				return nil, errInvalidIngressMessage
			}
			if v != nil {
				f, ok := v.(float64)
				if !ok || f != float64(int(f)) || int(f) < 0 {
					return nil, errInvalidIngressMessage
				}
				n := int(f)
				msg.SlackRetryNum = &n
			}
		}
		if reason, present := raw["retryReason"]; present {
			var v any
			if err := json.Unmarshal(reason, &v); err != nil {
				return nil, errInvalidIngressMessage
			}
			if v != nil {
				s, ok := v.(string)
				if !ok {
					return nil, errInvalidIngressMessage
				}
				msg.SlackRetryReason = s
			}
		}
		encoded, ok := stringField(raw, "bodyBase64")
		if !ok {
			return nil, errInvalidIngressMessage
		}
		body, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(body) == 0 || len(body) > slackDeliveryBodyBytesLimit {
			return nil, errInvalidIngressMessage
		}
		msg.SlackBody = body
		return msg, nil
	case "discord-session":
		token, ok := stringField(raw, "token")
		if !ok || token == "" {
			return nil, errInvalidIngressMessage
		}
		var guilds []string
		if err := json.Unmarshal(raw["guilds"], &guilds); err != nil {
			return nil, errInvalidIngressMessage
		}
		if len(guilds) > discordRouteGuildsLimit {
			return nil, errInvalidIngressMessage
		}
		for _, g := range guilds {
			if g == "" {
				return nil, errInvalidIngressMessage
			}
		}
		msg.DiscordToken, msg.DiscordGuilds = token, guilds
		return msg, nil
	case "discord-delivery":
		guildID, ok := stringField(raw, "guildId")
		if !ok || guildID == "" {
			return nil, errInvalidIngressMessage
		}
		delivery, present := raw["delivery"]
		if !present {
			return nil, errInvalidIngressMessage
		}
		var item struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(delivery, &item); err != nil {
			return nil, errInvalidIngressMessage
		}
		if item.Kind != "message" && item.Kind != "interaction" && item.Kind != "removed" {
			return nil, errInvalidIngressMessage
		}
		msg.DiscordGuildID, msg.DiscordKind, msg.DiscordDelivery = guildID, item.Kind, delivery
		return msg, nil
	case "error":
		code, ok := stringField(raw, "code")
		if !ok {
			return nil, errInvalidIngressMessage
		}
		text, ok := stringField(raw, "message")
		if !ok {
			return nil, errInvalidIngressMessage
		}
		msg.Code, msg.Msg = code, text
		return msg, nil
	case "go-away":
		within, ok := intField(raw, "withinMs")
		if !ok {
			return nil, errInvalidIngressMessage
		}
		msg.WithinMs = within
		return msg, nil
	default:
		// Unknown type: ignored, like decodeSignalServerMessage
		// returning null.
		return nil, nil
	}
}

// ParseTelegramUpdate validates one telegram-delivery body as a
// Telegram update object (Bun parseTelegramUpdate): the body must be
// a JSON object, anything else is not an update and the delivery is
// dropped. Exported for the connectors transport, which re-parses
// the delivery body the ingress already validated.
func ParseTelegramUpdate(body []byte) (map[string]any, bool) {
	var update map[string]any
	if err := json.Unmarshal(body, &update); err != nil || update == nil {
		return nil, false
	}
	return update, true
}

// telegramLink extracts the /start link from an update (Bun
// telegramLink in telegram-updates.ts): the message text must be
// "/start <code>" with a valid link code; the title is the chat
// title, or the chat id when the update carries none. It returns
// ("", "", false) when the update is not a link.
func telegramLink(update map[string]any) (code, title string, ok bool) {
	msg, _ := update["message"].(map[string]any)
	if msg == nil {
		return "", "", false
	}
	text, _ := msg["text"].(string)
	chat, _ := msg["chat"].(map[string]any)
	if chat == nil {
		return "", "", false
	}
	m := startCommand.FindStringSubmatch(strings.TrimSpace(text))
	if m == nil || !telegramLinkCodePattern.MatchString(m[1]) {
		return "", "", false
	}
	if t, _ := chat["title"].(string); strings.TrimSpace(t) != "" {
		title = strings.TrimSpace(t)
	} else if id, present := chat["id"]; present {
		title = fmt.Sprint(id)
	}
	return m[1], title, true
}

// validTelegramCallMethod reports whether method is one of the
// relay's telegram-call methods.
func validTelegramCallMethod(method string) bool {
	for _, m := range strings.Fields(telegramCallMethods) {
		if m == method {
			return true
		}
	}
	return false
}
