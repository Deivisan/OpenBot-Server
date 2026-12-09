package webrtc

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// serverMessage is one decoded Signal server message. Only the fields the
// bridge consumes are decoded strictly; delivery payloads the bridge never
// reads (slack/webhook/discord/github/telegram/queued/watch/ingress) decode
// as type "other" and are ignored by the handler. Unknown types decode as
// nil (ignored), matching decodeSignalServerMessage returning null.
type serverMessage struct {
	Type string

	// ready / host-waiting
	ConnectionID     *string
	ResumeToken      string
	IceServers       []IceServer
	Capabilities     []string
	ReconnectGraceMs *int64

	// go-away
	WithinMs int64

	// sessions-ended
	SessionIDs []string

	// peer-ready
	SessionID        string
	UserID           string
	MembershipID     string
	Role             string
	SessionExpiresAt int64
	Resumed          bool

	// error
	Code    string
	Message string

	// offer / answer / ice-candidate / ice-restart / disconnect / turn-refresh
	Channel       string
	SDP           string
	Candidate     string
	SDPMid        *string
	SDPMLineIndex *int
}

// errInvalidSignal is returned when a server message fails validation.
var errInvalidSignal = errors.New("Signal returned an invalid message")

// signalMessageShape renders the redacted shape of a raw Signal server
// message for diagnostics: the top-level key names (sorted) plus the
// `type` and `version` values, which are protocol metadata. No field
// value is ever included — in particular no SDP, offer, answer, token
// or session content — so a rejected message can be logged safely and
// the next protocol-shape failure points at the culprit in the log
// instead of needing a full investigation.
func signalMessageShape(data []byte) string {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return "unparseable"
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	shape := "keys=[" + strings.Join(keys, " ") + "]"
	if t, ok := stringField(raw, "type"); ok {
		shape += " type=" + t
	}
	if v, ok := numberField(raw, "version"); ok {
		shape += " version=" + strconv.FormatInt(v, 10)
	}
	return shape
}

// decodeServerMessage parses and validates one Signal server message,
// mirroring decodeSignalServerMessage in the fork. It returns (nil, nil)
// for an unknown type (ignored) and an error for a malformed known type.
func decodeServerMessage(data []byte) (*serverMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, errInvalidSignal
	}
	version, ok := numberField(raw, "version")
	if !ok || version != SignalProtocolVersion {
		return nil, errInvalidSignal
	}
	kind, ok := stringField(raw, "type")
	if !ok || kind == "" {
		return nil, errInvalidSignal
	}
	msg := &serverMessage{Type: kind}
	switch kind {
	case "account-profile-changed", "account-servers-changed":
		return msg, nil
	case "ready":
		connID, err := optionalIdentifier(raw, "connectionId")
		if err != nil {
			return nil, err
		}
		msg.ConnectionID = connID
		resume, err := identifier(raw, "resumeToken")
		if err != nil {
			return nil, err
		}
		msg.ResumeToken = resume
		servers, err := iceServersField(raw, "iceServers")
		if err != nil {
			return nil, err
		}
		msg.IceServers = servers
		if caps, present := raw["capabilities"]; present {
			list, err := identifierList(caps, 32)
			if err != nil {
				return nil, err
			}
			msg.Capabilities = list
		}
		if grace, present := raw["reconnectGraceMs"]; present {
			d, err := durationField(grace)
			if err != nil {
				return nil, err
			}
			msg.ReconnectGraceMs = &d
		}
		return msg, nil
	case "host-waiting":
		resume, err := identifier(raw, "resumeToken")
		if err != nil {
			return nil, err
		}
		msg.ResumeToken = resume
		if caps, present := raw["capabilities"]; present {
			list, err := identifierList(caps, 32)
			if err != nil {
				return nil, err
			}
			msg.Capabilities = list
		}
		return msg, nil
	case "go-away":
		within, err := integerField(raw, "withinMs")
		if err != nil || within < 0 || within > 10*60*1000 {
			return nil, errInvalidSignal
		}
		msg.WithinMs = within
		return msg, nil
	case "sessions-ended":
		ids, err := identifierList(raw["sessionIds"], 256)
		if err != nil {
			return nil, err
		}
		msg.SessionIDs = ids
		return msg, nil
	case "peer-ready":
		connID, err := identifier(raw, "connectionId")
		if err != nil {
			return nil, err
		}
		msg.ConnectionID = &connID
		session, err := identifier(raw, "sessionId")
		if err != nil {
			return nil, err
		}
		msg.SessionID = session
		user, err := identifier(raw, "userId")
		if err != nil {
			return nil, err
		}
		msg.UserID = user
		member, err := identifier(raw, "membershipId")
		if err != nil {
			return nil, err
		}
		msg.MembershipID = member
		role, ok := stringField(raw, "role")
		if !ok || (role != "owner" && role != "admin" && role != "member") {
			return nil, errInvalidSignal
		}
		msg.Role = role
		expires, err := integerField(raw, "sessionExpiresAt")
		if err != nil || expires <= 0 {
			return nil, errInvalidSignal
		}
		msg.SessionExpiresAt = expires
		resumed, ok := boolField(raw, "resumed")
		if !ok {
			return nil, errInvalidSignal
		}
		msg.Resumed = resumed
		return msg, nil
	case "error":
		code, err := identifier(raw, "code")
		if err != nil {
			return nil, err
		}
		msg.Code = code
		text, err := identifier(raw, "message")
		if err != nil {
			return nil, err
		}
		msg.Message = text
		if conn, present := raw["connectionId"]; present {
			id, err := identifierValue(conn)
			if err != nil {
				return nil, err
			}
			msg.ConnectionID = &id
		}
		return msg, nil
	case "offer", "answer":
		connID, err := identifier(raw, "connectionId")
		if err != nil {
			return nil, err
		}
		msg.ConnectionID = &connID
		channel, err := signalChannel(raw, "channel")
		if err != nil {
			return nil, err
		}
		msg.Channel = channel
		sdp, err := identifier(raw, "sdp")
		if err != nil {
			return nil, err
		}
		msg.SDP = sdp
		return msg, nil
	case "ice-candidate":
		connID, err := identifier(raw, "connectionId")
		if err != nil {
			return nil, err
		}
		msg.ConnectionID = &connID
		channel, err := signalChannel(raw, "channel")
		if err != nil {
			return nil, err
		}
		msg.Channel = channel
		candidate, err := identifier(raw, "candidate")
		if err != nil {
			return nil, err
		}
		msg.Candidate = candidate
		mid, err := optionalIdentifier(raw, "sdpMid")
		if err != nil {
			return nil, err
		}
		msg.SDPMid = mid
		mline, err := optionalMLineIndex(raw, "sdpMLineIndex")
		if err != nil {
			return nil, err
		}
		msg.SDPMLineIndex = mline
		return msg, nil
	case "ice-restart":
		connID, err := identifier(raw, "connectionId")
		if err != nil {
			return nil, err
		}
		msg.ConnectionID = &connID
		channel, err := signalChannel(raw, "channel")
		if err != nil {
			return nil, err
		}
		msg.Channel = channel
		return msg, nil
	case "turn-refresh":
		connID, err := optionalIdentifier(raw, "connectionId")
		if err != nil {
			return nil, err
		}
		msg.ConnectionID = connID
		return msg, nil
	case "disconnect":
		connID, err := identifier(raw, "connectionId")
		if err != nil {
			return nil, err
		}
		msg.ConnectionID = &connID
		return msg, nil
	default:
		// Unknown type (including delivery payloads the bridge never
		// consumes): ignored, like decodeSignalServerMessage returning null.
		return nil, nil
	}
}

// --- field helpers (strict, mirroring the fork's validators) ---

func stringField(raw map[string]json.RawMessage, key string) (string, bool) {
	v, ok := raw[key]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return "", false
	}
	return s, true
}

func numberField(raw map[string]json.RawMessage, key string) (int64, bool) {
	v, ok := raw[key]
	if !ok {
		return 0, false
	}
	var n json.Number
	if err := json.Unmarshal(v, &n); err != nil {
		return 0, false
	}
	i, err := n.Int64()
	if err != nil {
		return 0, false
	}
	return i, true
}

func boolField(raw map[string]json.RawMessage, key string) (bool, bool) {
	v, ok := raw[key]
	if !ok {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(v, &b); err != nil {
		return false, false
	}
	return b, true
}

func identifier(raw map[string]json.RawMessage, key string) (string, error) {
	s, ok := stringField(raw, key)
	if !ok || s == "" {
		return "", errInvalidSignal
	}
	return s, nil
}

func identifierValue(v json.RawMessage) (string, error) {
	var s string
	if err := json.Unmarshal(v, &s); err != nil || s == "" {
		return "", errInvalidSignal
	}
	return s, nil
}

// optionalIdentifier decodes a field that is either null or a non-empty
// string; absent means nil without error (the field is optional).
func optionalIdentifier(raw map[string]json.RawMessage, key string) (*string, error) {
	v, ok := raw[key]
	if !ok {
		return nil, nil
	}
	if string(v) == "null" {
		return nil, nil
	}
	s, err := identifierValue(v)
	if err != nil {
		return nil, err
	}
	return &s, nil
}

func integerField(raw map[string]json.RawMessage, key string) (int64, error) {
	n, ok := numberField(raw, key)
	if !ok {
		return 0, errInvalidSignal
	}
	return n, nil
}

func durationField(v json.RawMessage) (int64, error) {
	var n json.Number
	if err := json.Unmarshal(v, &n); err != nil {
		return 0, errInvalidSignal
	}
	i, err := n.Int64()
	if err != nil || i < 0 || i > 86_400_000 {
		return 0, errInvalidSignal
	}
	return i, nil
}

func optionalMLineIndex(raw map[string]json.RawMessage, key string) (*int, error) {
	v, ok := raw[key]
	if !ok || string(v) == "null" {
		return nil, nil
	}
	var n json.Number
	if err := json.Unmarshal(v, &n); err != nil {
		return nil, errInvalidSignal
	}
	i, err := n.Int64()
	if err != nil || i < 0 {
		return nil, errInvalidSignal
	}
	out := int(i)
	return &out, nil
}

func identifierList(v json.RawMessage, limit int) ([]string, error) {
	if v == nil {
		return nil, errInvalidSignal
	}
	var list []string
	if err := json.Unmarshal(v, &list); err != nil {
		return nil, errInvalidSignal
	}
	if len(list) > limit {
		return nil, errInvalidSignal
	}
	for _, s := range list {
		if s == "" {
			return nil, errInvalidSignal
		}
	}
	return list, nil
}

func signalChannel(raw map[string]json.RawMessage, key string) (string, error) {
	s, ok := stringField(raw, key)
	if !ok || (s != "team" && s != "remote-desktop") {
		return "", errInvalidSignal
	}
	return s, nil
}

func iceServersField(raw map[string]json.RawMessage, key string) ([]IceServer, error) {
	v, ok := raw[key]
	if !ok {
		return nil, errInvalidSignal
	}
	var list []json.RawMessage
	if err := json.Unmarshal(v, &list); err != nil {
		return nil, errInvalidSignal
	}
	out := make([]IceServer, 0, len(list))
	for _, item := range list {
		var rec map[string]json.RawMessage
		if err := json.Unmarshal(item, &rec); err != nil {
			return nil, errInvalidSignal
		}
		var server IceServer
		urls, ok := rec["urls"]
		if !ok {
			return nil, errInvalidSignal
		}
		// urls is a string or a list of strings.
		var single string
		if err := json.Unmarshal(urls, &single); err == nil {
			server.URLs = []string{single}
		} else {
			var many []string
			if err := json.Unmarshal(urls, &many); err != nil {
				return nil, errInvalidSignal
			}
			server.URLs = many
		}
		if username, ok := stringField(rec, "username"); ok {
			server.Username = username
		}
		if credential, ok := stringField(rec, "credential"); ok {
			server.Credential = credential
		}
		out = append(out, server)
	}
	return out, nil
}

// --- client messages (host -> server) ---

// helloMessage is the Signal hello: version 1, host role, resume token when
// present, multiplex and goAway always set (P0.4).
func helloMessage(token, resumeToken string) []byte {
	use := token
	if resumeToken != "" {
		use = resumeToken
	}
	msg := map[string]any{
		"type":      "hello",
		"version":   SignalProtocolVersion,
		"peer":      "host",
		"token":     use,
		"multiplex": true,
		"goAway":    true,
	}
	data, _ := json.Marshal(msg)
	return data
}

func answerMessage(connectionID, sdp string) []byte {
	msg := map[string]any{
		"type":         "answer",
		"version":      SignalProtocolVersion,
		"connectionId": connectionID,
		"channel":      "team",
		"sdp":          sdp,
	}
	data, _ := json.Marshal(msg)
	return data
}

func iceCandidateMessage(connectionID, candidate string, sdpMid *string, sdpMLineIndex *int) []byte {
	msg := map[string]any{
		"type":          "ice-candidate",
		"version":       SignalProtocolVersion,
		"connectionId":  connectionID,
		"channel":       "team",
		"candidate":     candidate,
		"sdpMid":        sdpMid,
		"sdpMLineIndex": sdpMLineIndex,
	}
	// Encode nulls explicitly: the server decoder accepts null sdpMid /
	// sdpMLineIndex, and a missing key is also fine, but explicit nulls
	// match the Bun sender.
	data, _ := json.Marshal(msg)
	return data
}

func turnRefreshMessage() []byte {
	msg := map[string]any{
		"type":         "turn-refresh",
		"version":      SignalProtocolVersion,
		"connectionId": nil,
	}
	data, _ := json.Marshal(msg)
	return data
}

// reconnectDelay computes the delay before the next Signal reconnect
// attempt: exponential backoff capped at 30s, jittered by (0.5 + rand/2),
// floored by the rate-limit hold plus spread. Attempts reset only on ready.
func reconnectDelay(attempts int, retryAt time.Time, now time.Time, randFloat func() float64) time.Duration {
	backoff := SignalReconnectMin
	for i := 0; i < attempts && backoff < SignalReconnectMax; i++ {
		backoff *= 2
		if backoff > SignalReconnectMax {
			backoff = SignalReconnectMax
		}
	}
	jittered := time.Duration(float64(backoff) * (0.5 + randFloat()/2))
	delay := jittered
	if hold := retryAt.Sub(now); hold > 0 {
		holdDelay := hold + time.Duration(randFloat()*float64(SignalHoldSpread))
		if holdDelay > delay {
			delay = holdDelay
		}
	}
	return delay
}

// isTerminalSignalCode reports whether a Signal error code kills the host.
func isTerminalSignalCode(code string) bool {
	return TerminalSignalCodes[code]
}

var errClosed = fmt.Errorf("webrtc: bridge is closed")
