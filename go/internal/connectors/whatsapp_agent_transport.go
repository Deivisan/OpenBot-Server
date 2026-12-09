package connectors

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// WhatsApp Agent live transport — the polling producer behind
// whatsapp-agent-connector-v1 (Bun
// src/backend/messaging/whatsapp-agent/whatsapp-agent-api.ts
// (WhatsAppAgentApi) and whatsapp-agent-driver.ts
// (WhatsAppAgentTransport.#poll/#receive + the adapter's send
// surface), fork pin 5221b9a222. The connector service
// (whatsapp_agent_connector.go) owns connect/overview/disconnect and
// the stored connections; this file owns everything that touches the
// Cloud API after that: the long-poll loop per connection, the
// update→event conversion, dedup, the offset/owner persistence, the
// honest live connection state, and the delivery of an inbound
// message to the orchestrator's turn runner with the reply posted
// back through POST /agent/v1/messages.
//
// Bun's flow, mirrored:
//  1. One poll loop per connection: GET /agent/v1/updates with
//     limit=100 and a long-poll timeout that starts at 0 and becomes
//     25s after the first successful page (204 counts as success).
//     The HTTP timeout is the long-poll plus a 15s grace. Failures
//     classify exactly like WhatsAppAgentApi.apiFailure: refused
//     token (401, error code 190, or 400 + code 100 on updates) stops
//     the loop in state invalid_token; a replaced poll (409 or code
//     1752041) reports error and waits 60s; a 429 reports
//     rate_limited and waits 60s; anything else reports
//     reconnecting and backs off min(60s, 2s·2^min(failures,5)) with
//     the failure counter incremented first (first wait 4s).
//  2. A page delivers its contacts (wa_id → profile name) and its
//     messages in order. The last message's `from` becomes the
//     stored owner; the page's next_offset becomes the stored
//     offset; both persist to the sealed credential record (Bun keys
//     whatsappAgentOffset/whatsappAgentOwnerId) when they change.
//  3. Per message (#event): reactions drop; a timestamp that does
//     not parse or is older than 24h drops; the first media payload
//     (image, audio, video, document, sticker) becomes an inbound
//     file; text is text.body, else the media caption; a message
//     with neither text nor files drops. Survivors dedup by
//     "<from>:<id>" (last 2_000 keys — Bun dedups downstream by the
//     same key; the transport window also guards an offset replay)
//     and become turns of the connection's orchestrator agent. The
//     reply is posted back chunked (whatsAppChunks, the render Bun's
//     agent adapter shares) to the sender; a busy runner posts the
//     Bun busy text; a failed turn posts nothing.
//  4. State is reported into the stored connection, token-checked,
//     so the overview reads connecting → connected/reconnecting/
//     rate_limited/error/invalid_token honestly — never a fabricated
//     connected before the first successful page.
//
// Go differences, all documented where they bite:
//   - The manager rescans the service's connections on an interval
//     (default 1s) instead of hooking Connect/Load: this file cannot
//     edit the service's connect path, and the rescan is what starts
//     a loop for a connection created after boot and stops one whose
//     workspace disappeared or whose token changed. At most 5 loops
//     run (WHATSAPP_AGENT_LIMIT — Connect already enforces it; the
//     transport enforces it again defensively, in workspace order).
//   - Inbound files are not downloaded: without the media download
//     producer wired, a media-only message rides the turn as the
//     file names joined (Bun's fileNames fallback for the remembered
//     text), and media download stays a follow-up. The file ids and
//     names still ride the parsed message (WhatsAppAgentMessage).
//   - Approval text menus (replying "1"/"approve" to a status post)
//     are not resolved: the menus Bun remembers live on outbound
//     button posts, and this host has no WhatsApp Agent button-post
//     producer yet. Such a text reaches the turn as an ordinary
//     message. Working status posts and the stop button are likewise
//     not produced (the linked-number WhatsApp lane documents the
//     same gap).
//   - The turn runs on the agent's first task thread through the
//     injected runner (Registry.TurnRunner shape, wired by the
//     daemon): there is no per-chat link store for this platform in
//     the Go host, so every WhatsApp Agent chat of one agent shares
//     that thread, like the pre-links Telegram fallback.
//   - The token rides only the Authorization header. Poll errors are
//     classified by status/code and logged by mapped class and
//     workspace only — never with the token, the reply text, or the
//     raw API body.

// Poll failure classes (Bun WhatsAppAgentApiError getters +
// MessagingConnectionError "invalid_token"). FetchUpdates wraps
// exactly one of them (errors.Is); a transport failure that is none
// of the three is the generic reconnecting class.
var (
	// ErrWhatsAppAgentInvalidToken marks a refused token on the
	// updates operation (401, code 190, or 400 + code 100).
	ErrWhatsAppAgentInvalidToken = errors.New("whatsapp-agent invalid token")
	// ErrWhatsAppAgentPollReplaced marks a poll replaced by a newer
	// one (409 or Meta error code 1752041).
	ErrWhatsAppAgentPollReplaced = errors.New("whatsapp-agent poll replaced")
	// ErrWhatsAppAgentRateLimited marks an HTTP 429 on the updates
	// operation.
	ErrWhatsAppAgentRateLimited = errors.New("whatsapp-agent rate limited")
)

// Defaults mirroring the Bun constants (whatsapp-agent-api.ts:11-22,
// whatsapp-agent-driver.ts:40-46).
const (
	whatsappAgentPollSecondsDefault  = 25
	whatsappAgentPageSizeDefault     = 100
	whatsappAgentPollGraceDefault    = 15 * time.Second
	whatsappAgentRetryBaseDefault    = 2 * time.Second
	whatsappAgentRetryMaxDefault     = 60 * time.Second
	whatsappAgentReplacedWaitDefault = 60 * time.Second
	whatsappAgentRateWaitDefault     = 60 * time.Second
	whatsappAgentSendTimeoutDefault  = 60 * time.Second
	whatsappAgentAnswerAfterDefault  = 24 * time.Hour
	whatsappAgentSyncDefault         = time.Second
	// whatsappAgentRecentKeys is the in-memory dedup window
	// (Bun dedups by dedupKey downstream; the transport window
	// guards replays across a restart that re-seeds an older
	// offset).
	whatsappAgentRecentKeys = 2000
)

// Bun status texts (packages/i18n/src/messages/en/status/
// messaging.ts: whatsappNoAgent, busy — verbatim).
const (
	whatsappAgentNoAgentText = "No agent can answer here yet. Add the WhatsApp Orchestrator in OpenBot."
	whatsappAgentBusyText    = "Too many requests are waiting. Try again later."
)

// WhatsAppAgentTurnRunner runs one orchestrator turn for an inbound
// WhatsApp Agent message — the Registry.TurnRunner shape
// (messaging.go), so the daemon passes svc.Messaging.TurnRunner
// straight through. draftIDs is always nil here (inbound files are
// not downloaded yet; see the file header).
type WhatsAppAgentTurnRunner func(ctx context.Context, agentID, text string, draftIDs []string) (turnID, reply, status string, err error)

// WhatsAppAgentInboundFile is one media payload of an inbound
// message (Bun InboundFile subset): ID is the Cloud API media id
// (Bun rides it as both id and url until download resolves it),
// Name the display name Bun derives, MIMEType the payload
// mime_type stripped of parameters.
type WhatsAppAgentInboundFile struct {
	ID       string
	Name     string
	MIMEType string
}

// WhatsAppAgentMessage is one parsed inbound message of an updates
// page (Bun WhatsAppAgentMessage, trimmed to what the transport
// delivers: the media payloads collapse to Files, Text is
// text.body or the first media caption).
type WhatsAppAgentMessage struct {
	From      string
	ID        string
	Timestamp string // wire value: unix seconds as a string
	Type      string
	Text      string
	Files     []WhatsAppAgentInboundFile
}

// WhatsAppAgentUpdates is one parsed updates page (Bun
// WhatsAppAgentUpdates).
type WhatsAppAgentUpdates struct {
	AgentID    string
	Messages   []WhatsAppAgentMessage
	Names      map[string]string
	NextOffset int64
}

// whatsappAgentTransportConfig is the resolved configuration of a
// WhatsAppAgentTransport (zero-value usable: every field falls back
// to the Bun default).
type whatsappAgentTransportConfig struct {
	origin      string
	http        *http.Client
	pollSeconds int
	pageSize    int
	retryBase   time.Duration
	retryMax    time.Duration
	replaced    time.Duration
	rateWait    time.Duration
	sendTimeout time.Duration
	answerAfter time.Duration
	sleep       func(ctx context.Context, d time.Duration) error
	now         func() time.Time
}

// WhatsAppAgentTransport is the WhatsApp Cloud API "Agent" client:
// the injectable HTTP engine behind the probe and the polling
// transport (Bun WhatsAppAgentApi). Origin is the API base
// (https://api.whatsapp.com by default; tests point it at a loopback
// server). HTTP nil uses a plain client — every call carries its own
// context timeout (long-poll + grace, 60s for sends), so no client
// timeout is needed. The zero value is usable. A transport is
// stateless configuration: concurrent calls are safe, and one
// instance can serve as both the service's probe driver (Probe) and
// the manager's engine.
type WhatsAppAgentTransport struct {
	Origin        string
	HTTP          *http.Client
	PollSeconds   int
	PageSize      int
	RetryBase     time.Duration
	RetryMax      time.Duration
	ReplacedWait  time.Duration
	RateLimitWait time.Duration
	// Sleep waits out a backoff; nil means the real ctx-aware wait
	// (telegramSleepDefault). Tests record the waits here.
	Sleep func(ctx context.Context, d time.Duration) error
	// Now returns the current time for the 24h answer window; nil
	// means time.Now.
	Now func() time.Time
}

// NewWhatsAppAgentTransport builds a transport. An empty origin
// uses the WhatsApp API origin (the same default the probe uses); a
// nil client uses a plain http.Client governed by per-call context
// timeouts.
func NewWhatsAppAgentTransport(origin string, client *http.Client) *WhatsAppAgentTransport {
	if origin == "" {
		origin = whatsappAgentDefaultOrigin
	}
	if client == nil {
		client = &http.Client{}
	}
	return &WhatsAppAgentTransport{Origin: strings.TrimRight(origin, "/"), HTTP: client}
}

// config resolves the effective configuration, applying the Bun
// defaults. Safe on a nil receiver.
func (t *WhatsAppAgentTransport) config() whatsappAgentTransportConfig {
	cfg := whatsappAgentTransportConfig{
		origin:      whatsappAgentDefaultOrigin,
		http:        &http.Client{},
		pollSeconds: whatsappAgentPollSecondsDefault,
		pageSize:    whatsappAgentPageSizeDefault,
		retryBase:   whatsappAgentRetryBaseDefault,
		retryMax:    whatsappAgentRetryMaxDefault,
		replaced:    whatsappAgentReplacedWaitDefault,
		rateWait:    whatsappAgentRateWaitDefault,
		sendTimeout: whatsappAgentSendTimeoutDefault,
		answerAfter: whatsappAgentAnswerAfterDefault,
		sleep:       telegramSleepDefault,
		now:         time.Now,
	}
	if t == nil {
		return cfg
	}
	if t.Origin != "" {
		cfg.origin = strings.TrimRight(t.Origin, "/")
	}
	if t.HTTP != nil {
		cfg.http = t.HTTP
	}
	if t.PollSeconds > 0 {
		cfg.pollSeconds = t.PollSeconds
	}
	if t.PageSize > 0 {
		cfg.pageSize = t.PageSize
	}
	if t.RetryBase > 0 {
		cfg.retryBase = t.RetryBase
	}
	if t.RetryMax > 0 {
		cfg.retryMax = t.RetryMax
	}
	if t.ReplacedWait > 0 {
		cfg.replaced = t.ReplacedWait
	}
	if t.RateLimitWait > 0 {
		cfg.rateWait = t.RateLimitWait
	}
	if t.Sleep != nil {
		cfg.sleep = t.Sleep
	}
	if t.Now != nil {
		cfg.now = t.Now
	}
	return cfg
}

// FetchUpdates performs one GET /agent/v1/updates long-poll (Bun
// WhatsAppAgentApi.updates): limit=pageSize, timeout=waitSeconds,
// offset only when non-nil. A 204 answers (nil, nil) — Bun's null
// page. A 200 page must carry next_offset. Failures wrap
// ErrWhatsAppAgentInvalidToken, ErrWhatsAppAgentPollReplaced or
// ErrWhatsAppAgentRateLimited per the Bun classification; every
// other failure (network, malformed page, other HTTP status) is a
// plain error in the generic class. The token rides only the
// Authorization header; the error body is read only for the numeric
// Meta code and never surfaced.
func (t *WhatsAppAgentTransport) FetchUpdates(ctx context.Context, token string, offset *int64, waitSeconds int) (*WhatsAppAgentUpdates, error) {
	cfg := t.config()
	query := url.Values{}
	query.Set("limit", strconv.Itoa(cfg.pageSize))
	query.Set("timeout", strconv.Itoa(waitSeconds))
	if offset != nil {
		query.Set("offset", strconv.FormatInt(*offset, 10))
	}
	endpoint := cfg.origin + "/agent/v1/updates?" + query.Encode()
	// Bun: timeout(timeoutSeconds*1000 + POLL_GRACE_MS).
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(waitSeconds)*time.Second+whatsappAgentPollGraceDefault)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("whatsapp-agent updates build: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := cfg.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("whatsapp-agent updates request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, whatsappAgentPollHTTPError(resp.StatusCode, resp.Body)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, errors.New("whatsapp-agent updates read failed")
	}
	return decodeWhatsAppAgentPage(raw)
}

// decodeWhatsAppAgentPage parses one updates page (Bun UpdatesPage
// schema, tolerated where the schema is strict about absent arrays:
// missing entry/changes/contacts/messages read as empty, but
// next_offset is required, like Bun).
func decodeWhatsAppAgentPage(raw []byte) (*WhatsAppAgentUpdates, error) {
	var page struct {
		Entry []struct {
			ID      string `json:"id"`
			Changes []struct {
				Value struct {
					Contacts []struct {
						WaID    string `json:"wa_id"`
						Profile *struct {
							Name string `json:"name"`
						} `json:"profile"`
					} `json:"contacts"`
					Messages []whatsappAgentWireMessage `json:"messages"`
				} `json:"value"`
			} `json:"changes"`
		} `json:"entry"`
		NextOffset *int64 `json:"next_offset"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || page.NextOffset == nil {
		return nil, errors.New("whatsapp-agent updates: malformed page")
	}
	out := &WhatsAppAgentUpdates{Names: map[string]string{}, NextOffset: *page.NextOffset}
	for _, entry := range page.Entry {
		if out.AgentID == "" {
			out.AgentID = entry.ID
		}
		for _, change := range entry.Changes {
			for _, contact := range change.Value.Contacts {
				if contact.Profile != nil && contact.Profile.Name != "" {
					out.Names[contact.WaID] = contact.Profile.Name
				}
			}
			for _, wire := range change.Value.Messages {
				out.Messages = append(out.Messages, whatsappAgentParseMessage(wire))
			}
		}
	}
	return out, nil
}

// whatsappAgentWireMessage is the Cloud API inbound message shape
// (Bun InboundMessage schema).
type whatsappAgentWireMessage struct {
	From      string `json:"from"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Text      *struct {
		Body string `json:"body"`
	} `json:"text"`
	Image    *whatsappAgentWireMedia `json:"image"`
	Audio    *whatsappAgentWireMedia `json:"audio"`
	Video    *whatsappAgentWireMedia `json:"video"`
	Document *whatsappAgentWireMedia `json:"document"`
	Sticker  *whatsappAgentWireMedia `json:"sticker"`
}

// whatsappAgentWireMedia is one media payload (Bun MediaPayload).
type whatsappAgentWireMedia struct {
	ID       string `json:"id"`
	MIMEType string `json:"mime_type"`
	Caption  string `json:"caption"`
	Filename string `json:"filename"`
	Voice    bool   `json:"voice"`
}

// whatsappAgentParseMessage collapses a wire message to the parsed
// shape: the first media payload in Bun's mediaOf order (image,
// audio, video, document, sticker) becomes the single file, and
// Text is text.body, else that payload's caption.
func whatsappAgentParseMessage(wire whatsappAgentWireMessage) WhatsAppAgentMessage {
	msg := WhatsAppAgentMessage{From: wire.From, ID: wire.ID, Timestamp: wire.Timestamp, Type: wire.Type}
	if wire.Text != nil {
		msg.Text = wire.Text.Body
	}
	media := []struct {
		typ     string
		payload *whatsappAgentWireMedia
	}{
		{"image", wire.Image},
		{"audio", wire.Audio},
		{"video", wire.Video},
		{"document", wire.Document},
		{"sticker", wire.Sticker},
	}
	for _, m := range media {
		if m.payload == nil {
			continue
		}
		if msg.Text == "" {
			msg.Text = m.payload.Caption
		}
		msg.Files = []WhatsAppAgentInboundFile{whatsappAgentInboundFile(m.typ, *m.payload)}
		break
	}
	return msg
}

// whatsappAgentMediaExtensions is Bun MEDIA_EXTENSIONS
// (whatsapp-agent-driver.ts:74-86), used to name a payload without a
// filename.
var whatsappAgentMediaExtensions = map[string]string{
	"image/jpeg":      ".jpg",
	"image/png":       ".png",
	"image/webp":      ".webp",
	"video/mp4":       ".mp4",
	"video/3gpp":      ".3gp",
	"audio/ogg":       ".ogg",
	"audio/mpeg":      ".mp3",
	"audio/mp4":       ".m4a",
	"audio/aac":       ".aac",
	"audio/amr":       ".amr",
	"application/pdf": ".pdf",
	"audio/3gpp":      ".3gp",
	"application/ogg": ".ogg",
}

// whatsappAgentInboundFile derives the inbound file for one media
// payload (Bun inboundFile): mime_type stripped of parameters
// (default application/octet-stream), name from the payload
// filename, else "<kind-or-voice-message><ext>".
func whatsappAgentInboundFile(kind string, payload whatsappAgentWireMedia) WhatsAppAgentInboundFile {
	mime := strings.TrimSpace(strings.SplitN(payload.MIMEType, ";", 2)[0])
	if mime == "" {
		mime = "application/octet-stream"
	}
	name := strings.TrimSpace(payload.Filename)
	if name == "" {
		base := kind
		if payload.Voice {
			base = "voice-message"
		}
		name = base + whatsappAgentMediaExtensions[mime]
	}
	return WhatsAppAgentInboundFile{ID: payload.ID, Name: name, MIMEType: mime}
}

// whatsappAgentPollHTTPError classifies an HTTP failure exactly
// like Bun's apiFailure (whatsapp-agent-api.ts:288-296): refused
// token (401, code 190, or 400 + code 100 on updates) wraps
// ErrWhatsAppAgentInvalidToken; 409 or code 1752041 wraps
// ErrWhatsAppAgentPollReplaced; 429 wraps ErrWhatsAppAgentRateLimited.
// The body is read only for the numeric error code.
func whatsappAgentPollHTTPError(status int, body io.Reader) error {
	var code *int64
	if raw, err := io.ReadAll(io.LimitReader(body, 1<<20)); err == nil {
		var envelope struct {
			Error struct {
				Code *int64 `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal(raw, &envelope) == nil {
			code = envelope.Error.Code
		}
	}
	switch {
	case status == http.StatusUnauthorized ||
		(code != nil && *code == 190) ||
		(status == http.StatusBadRequest && code != nil && *code == 100):
		return fmt.Errorf("whatsapp-agent updates refused: %w", ErrWhatsAppAgentInvalidToken)
	case status == http.StatusConflict || (code != nil && *code == 1752041):
		return fmt.Errorf("whatsapp-agent updates poll replaced: %w", ErrWhatsAppAgentPollReplaced)
	case status == http.StatusTooManyRequests:
		return fmt.Errorf("whatsapp-agent updates rate limited: %w", ErrWhatsAppAgentRateLimited)
	default:
		return fmt.Errorf("whatsapp-agent updates http %d", status)
	}
}

// Probe implements WhatsAppAgentProbeFace over FetchUpdates: the
// same first poll Bun's connect probe makes (updates(null, 0)). A
// refused token wraps ErrWhatsAppAgentTokenRefused so the service
// maps it to the token-refused answer; everything else is the
// unreachable class. One transport instance can therefore be both
// the service's Driver and the manager's engine.
func (t *WhatsAppAgentTransport) Probe(ctx context.Context, token string) (*int64, error) {
	page, err := t.FetchUpdates(ctx, token, nil, 0)
	if err != nil {
		if errors.Is(err, ErrWhatsAppAgentInvalidToken) {
			return nil, fmt.Errorf("whatsapp-agent probe refused: %w", ErrWhatsAppAgentTokenRefused)
		}
		return nil, err
	}
	if page == nil {
		return nil, nil
	}
	offset := page.NextOffset
	return &offset, nil
}

// Compile-time seam check: the transport is a drop-in probe driver.
var _ WhatsAppAgentProbeFace = (*WhatsAppAgentTransport)(nil)

// SendText posts one text message (Bun WhatsAppAgentApi.send with a
// text body, the adapter's #sendText): POST /agent/v1/messages
// {messaging_product:"whatsapp", to, type:"text", text:{body}} with
// the Bearer token. An empty text goes out as a single space, like
// Bun. It returns the posted message id; a 200 without one is an
// error (Bun MessagingAdapterError there too). Failures are
// classified like the poll's (a refused token wraps
// ErrWhatsAppAgentInvalidToken) but never carry the token or body.
func (t *WhatsAppAgentTransport) SendText(ctx context.Context, token, to, text string) (string, error) {
	if text == "" {
		text = " "
	}
	body, err := json.Marshal(map[string]any{
		"messaging_product": "whatsapp",
		"to":                to,
		"type":              "text",
		"text":              map[string]any{"body": text},
	})
	if err != nil {
		return "", fmt.Errorf("whatsapp-agent send build: %w", err)
	}
	var result struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := t.postJSON(ctx, token, "/agent/v1/messages", body, &result); err != nil {
		return "", err
	}
	if len(result.Messages) == 0 || result.Messages[0].ID == "" {
		return "", errors.New("whatsapp-agent send: no message id")
	}
	return result.Messages[0].ID, nil
}

// MarkRead marks one inbound message read with the typing indicator
// (Bun WhatsAppAgentApi.markRead(messageId, true) — the adapter's
// "received" reaction). Best-effort by contract of the caller: the
// transport logs and moves on.
func (t *WhatsAppAgentTransport) MarkRead(ctx context.Context, token, messageID string) error {
	body, err := json.Marshal(map[string]any{
		"messaging_product": "whatsapp",
		"status":            "read",
		"message_id":        messageID,
		"typing_indicator":  map[string]any{"type": "text"},
	})
	if err != nil {
		return fmt.Errorf("whatsapp-agent read build: %w", err)
	}
	return t.postJSON(ctx, token, "/agent/v1/statuses", body, nil)
}

// postJSON performs one Bearer POST with the send timeout and the
// shared failure classification. out may be nil (body discarded).
func (t *WhatsAppAgentTransport) postJSON(ctx context.Context, token, path string, body []byte, out any) error {
	cfg := t.config()
	callCtx, cancel := context.WithTimeout(ctx, cfg.sendTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, cfg.origin+path, strings.NewReader(string(body)))
	if err != nil {
		return fmt.Errorf("whatsapp-agent post build: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := cfg.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("whatsapp-agent post request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return whatsappAgentPollHTTPError(resp.StatusCode, resp.Body)
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return errors.New("whatsapp-agent post read failed")
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return errors.New("whatsapp-agent post: malformed response")
	}
	return nil
}

// whatsappAgentRetryWait is Bun's generic-failure backoff
// (whatsapp-agent-driver.ts:467-469): failures is already
// incremented, the wait is min(max, base·2^min(failures,5)) — with
// the defaults: 4s, 8s, 16s, 32s, 60s, 60s, …
func whatsappAgentRetryWait(failures int, base, max time.Duration) time.Duration {
	if failures < 1 {
		failures = 1
	}
	shift := failures
	if shift > 5 {
		shift = 5
	}
	wait := base << shift
	if wait > max || wait < 0 {
		return max
	}
	return wait
}

// whatsappAgentInbound is one deliverable message event (Bun
// #event's message branch, minus the approval-action branch this
// host cannot resolve yet — see the file header).
type whatsappAgentInbound struct {
	dedupKey   string // "<from>:<id>"
	from       string
	id         string
	authorName string
	text       string
	files      []WhatsAppAgentInboundFile
}

// whatsappAgentMessageEvent applies Bun #event's filters: a
// reaction drops; an unparsable timestamp or one older than the
// 24h answer window drops; a message with neither text nor files
// drops. It returns (event, true) for a deliverable message. The
// caller owns dedup and the owner bookkeeping, like Bun (the owner
// advances on every message of the page, deliverable or not — the
// receive loop does that before calling this).
func whatsappAgentMessageEvent(msg WhatsAppAgentMessage, names map[string]string, now time.Time, answerAfter time.Duration) (*whatsappAgentInbound, bool) {
	if msg.Type == "reaction" {
		return nil, false
	}
	secs, err := strconv.ParseInt(strings.TrimSpace(msg.Timestamp), 10, 64)
	if err != nil {
		return nil, false
	}
	sentAt := time.Unix(secs, 0)
	if sentAt.Before(now.Add(-answerAfter)) {
		return nil, false
	}
	if msg.Text == "" && len(msg.Files) == 0 {
		return nil, false
	}
	name := "WhatsApp user"
	if names != nil && names[msg.From] != "" {
		name = names[msg.From]
	}
	return &whatsappAgentInbound{
		dedupKey:   msg.From + ":" + msg.ID,
		from:       msg.From,
		id:         msg.ID,
		authorName: name,
		text:       msg.Text,
		files:      msg.Files,
	}, true
}

// whatsappAgentSeenKeys is the per-loop dedup window (last 2_000
// keys, oldest evicted — the telegramChatState.rememberUpdate
// shape). Owned by the poll goroutine; no lock.
type whatsappAgentSeenKeys struct {
	seen  map[string]struct{}
	order []string
}

func newWhatsAppAgentSeenKeys() *whatsappAgentSeenKeys {
	return &whatsappAgentSeenKeys{seen: map[string]struct{}{}}
}

// remember reports whether key was already delivered (true = drop).
func (s *whatsappAgentSeenKeys) remember(key string) bool {
	if _, ok := s.seen[key]; ok {
		return true
	}
	s.seen[key] = struct{}{}
	s.order = append(s.order, key)
	if len(s.order) > whatsappAgentRecentKeys {
		delete(s.seen, s.order[0])
		s.order = s.order[1:]
	}
	return false
}

// --- Service-side state helpers ---------------------------------------
//
// The transport writes into the service's stored connections (same
// package): every write is token-checked, so a loop whose connection
// was disconnected or reconnected with a new token can never stamp
// its state onto the new record.

// whatsappAgentConnSnap is a copy of one connection's transport
// inputs, taken under the service lock.
type whatsappAgentConnSnap struct {
	workspaceID    string
	token          string
	orchestratorID string
	ownerID        string
	offset         *int64
	enabled        bool
}

// whatsappAgentSnapshot copies the connection's transport inputs.
// ok=false when the workspace is gone or holds no token.
func (s *WhatsAppAgentService) whatsappAgentSnapshot(workspaceID string) (whatsappAgentConnSnap, bool) {
	if s == nil {
		return whatsappAgentConnSnap{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	conn, ok := s.conns[workspaceID]
	if !ok || conn == nil || conn.token == "" {
		return whatsappAgentConnSnap{}, false
	}
	snap := whatsappAgentConnSnap{
		workspaceID:    conn.workspaceID,
		token:          conn.token,
		orchestratorID: conn.orchestratorID,
		ownerID:        conn.ownerID,
		enabled:        conn.enabled,
	}
	if conn.offset != nil {
		offset := *conn.offset
		snap.offset = &offset
	}
	return snap, true
}

// whatsappAgentSnapshots lists every stored connection that holds a
// token, sorted by workspace id (the manager's deterministic cap
// order).
func (s *WhatsAppAgentService) whatsappAgentSnapshots() []whatsappAgentConnSnap {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]whatsappAgentConnSnap, 0, len(s.conns))
	for _, conn := range s.conns {
		if conn == nil || conn.token == "" {
			continue
		}
		snap := whatsappAgentConnSnap{
			workspaceID:    conn.workspaceID,
			token:          conn.token,
			orchestratorID: conn.orchestratorID,
			ownerID:        conn.ownerID,
			enabled:        conn.enabled,
		}
		if conn.offset != nil {
			offset := *conn.offset
			snap.offset = &offset
		}
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].workspaceID < out[j].workspaceID })
	return out
}

// whatsappAgentSetState records the live transport state on the
// connection, but only while the connection still holds the loop's
// token. It reports whether the write landed.
func (s *WhatsAppAgentService) whatsappAgentSetState(workspaceID, token, state string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	conn, ok := s.conns[workspaceID]
	if !ok || conn == nil || !whatsappAgentSameToken(conn.token, token) {
		return false
	}
	conn.state = state
	return true
}

// whatsappAgentAdvance records the poll offset (and owner, when
// non-empty) on the connection, token-checked like SetState.
func (s *WhatsAppAgentService) whatsappAgentAdvance(workspaceID, token string, offset int64, ownerID string) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	conn, ok := s.conns[workspaceID]
	if !ok || conn == nil || !whatsappAgentSameToken(conn.token, token) {
		return false
	}
	next := offset
	conn.offset = &next
	if ownerID != "" {
		conn.ownerID = ownerID
	}
	return true
}

// --- Polling manager ---------------------------------------------------

// WhatsAppAgentTransportOptions are the manager's seams. Transport
// carries the origin/client/backoff configuration (nil means the
// defaults — the production https://api.whatsapp.com origin).
// Runner is required: without a turn runner the transport would
// consume updates it cannot deliver, so Start refuses (honest not
// live). SyncInterval is the connection rescan interval (default
// 1s). Logf logs by mapped class only; nil falls back to the
// service's logger.
type WhatsAppAgentTransportOptions struct {
	Transport    *WhatsAppAgentTransport
	Runner       WhatsAppAgentTurnRunner
	SyncInterval time.Duration
	Logf         func(format string, args ...any)
}

// whatsappAgentLoopHandle is one running (or finished) poll loop.
type whatsappAgentLoopHandle struct {
	token  string
	cancel context.CancelFunc
	done   chan struct{}
}

// WhatsAppAgentTransportManager owns the per-connection poll loops
// over one WhatsAppAgentService (Bun WhatsAppAgentTransport per
// connection, plus the messaging-service connection lifecycle). A
// nil or never-started manager is inert. Start's context owns the
// loops: cancelling it (or calling Stop) ends every loop; Start is
// idempotent while running. Contexts are never stored beyond the
// manager's own derived child.
type WhatsAppAgentTransportManager struct {
	svc          *WhatsAppAgentService
	transport    *WhatsAppAgentTransport
	runner       WhatsAppAgentTurnRunner
	syncInterval time.Duration
	logf         func(format string, args ...any)

	mu      sync.Mutex
	loops   map[string]*whatsappAgentLoopHandle
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
}

// NewWhatsAppAgentTransportManager builds the manager over svc. It
// starts nothing: call Start (or WithWhatsAppAgentTransport).
func NewWhatsAppAgentTransportManager(svc *WhatsAppAgentService, opts WhatsAppAgentTransportOptions) *WhatsAppAgentTransportManager {
	m := &WhatsAppAgentTransportManager{
		svc:          svc,
		transport:    opts.Transport,
		runner:       opts.Runner,
		syncInterval: opts.SyncInterval,
		logf:         opts.Logf,
		loops:        map[string]*whatsappAgentLoopHandle{},
	}
	if m.syncInterval <= 0 {
		m.syncInterval = whatsappAgentSyncDefault
	}
	if m.transport == nil {
		m.transport = NewWhatsAppAgentTransport("", nil)
	}
	return m
}

func (m *WhatsAppAgentTransportManager) logf2(format string, args ...any) {
	if m == nil {
		return
	}
	if m.logf != nil {
		m.logf(format, args...)
		return
	}
	m.svc.logf2(format, args...)
}

// Live reports whether the transport is actually running: started
// with a runner wired. This is the announcement gate — a manager
// that could not start (no service, no runner) must never let the
// host announce whatsapp-agent-connector-v1.
func (m *WhatsAppAgentTransportManager) Live() bool {
	if m == nil || m.svc == nil || m.runner == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.started
}

// Start begins the sync loop and one poll loop per stored
// connection. It refuses honestly (error, nothing started) when the
// service or the runner is missing: polling without delivery would
// advance offsets past undelivered messages. A nil ctx means
// context.Background(). Starting an already-running manager is a
// no-op.
func (m *WhatsAppAgentTransportManager) Start(ctx context.Context) error {
	if m == nil || m.svc == nil {
		return errors.New("whatsapp-agent transport: no service")
	}
	if m.runner == nil {
		return errors.New("whatsapp-agent transport: no turn runner")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	child, cancel := context.WithCancel(ctx)
	m.cancel = cancel
	m.started = true
	m.mu.Unlock()

	m.syncOnce(child)
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		m.runSync(child)
	}()
	return nil
}

// Stop cancels every loop and waits for them to exit. Idempotent;
// safe on a never-started manager.
func (m *WhatsAppAgentTransportManager) Stop() {
	if m == nil {
		return
	}
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.started = false
	handles := make([]*whatsappAgentLoopHandle, 0, len(m.loops))
	for _, h := range m.loops {
		handles = append(handles, h)
	}
	m.loops = map[string]*whatsappAgentLoopHandle{}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, h := range handles {
		h.cancel()
	}
	m.wg.Wait()
}

// runSync rescans the service's connections until ctx ends.
func (m *WhatsAppAgentTransportManager) runSync(ctx context.Context) {
	ticker := time.NewTicker(m.syncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.syncOnce(ctx)
		}
	}
}

// syncOnce reconciles the running loops with the stored
// connections: start a loop for a new/changed token, stop loops
// whose workspace vanished, was disabled, holds a different token,
// or sits past the 5-connection cap. A finished loop (invalid_token
// is the only store-reaching exit) keeps its handle with the same
// token, so the rescan never resurrects a refused token — only a
// reconnect (new token) or a fresh Start does.
func (m *WhatsAppAgentTransportManager) syncOnce(ctx context.Context) {
	if m == nil || m.svc == nil {
		return
	}
	snaps := m.svc.whatsappAgentSnapshots()
	live := make(map[string]whatsappAgentConnSnap, len(snaps))
	for i, snap := range snaps {
		if i >= whatsappAgentMaxConnections {
			m.logf2("connectors: whatsapp-agent transport cap reached; workspace=%s not polled", snap.workspaceID)
			continue
		}
		if !snap.enabled {
			continue
		}
		live[snap.workspaceID] = snap
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.started {
		return
	}
	for ws, handle := range m.loops {
		snap, ok := live[ws]
		if !ok || !whatsappAgentSameToken(snap.token, handle.token) {
			handle.cancel()
			delete(m.loops, ws)
		}
	}
	for ws, snap := range live {
		if _, exists := m.loops[ws]; exists {
			continue
		}
		loopCtx, cancel := context.WithCancel(ctx)
		handle := &whatsappAgentLoopHandle{token: snap.token, cancel: cancel, done: make(chan struct{})}
		m.loops[ws] = handle
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			defer close(handle.done)
			m.runConnection(loopCtx, snap)
		}()
	}
}

// runConnection is the per-connection poll loop (Bun
// WhatsAppAgentTransport.#poll + #receive). It exits when ctx ends,
// when the stored connection vanishes/changes token (the manager
// owns respawn), or — permanently for this token — on a refused
// token.
func (m *WhatsAppAgentTransportManager) runConnection(ctx context.Context, seed whatsappAgentConnSnap) {
	cfg := m.transport.config()
	ws := seed.workspaceID
	token := seed.token
	offset := seed.offset
	owner := seed.ownerID
	names := map[string]string{}
	seen := newWhatsAppAgentSeenKeys()
	failures := 0
	waitSeconds := 0
	for {
		if ctx.Err() != nil {
			return
		}
		// Revalidate against the stored record: a disconnect or a
		// reconnect with a new token ends this loop (the manager
		// respawns for the new token).
		current, ok := m.svc.whatsappAgentSnapshot(ws)
		if !ok || !current.enabled || !whatsappAgentSameToken(current.token, token) {
			return
		}
		page, err := m.transport.FetchUpdates(ctx, token, offset, waitSeconds)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			switch {
			case errors.Is(err, ErrWhatsAppAgentInvalidToken):
				m.svc.whatsappAgentSetState(ws, token, "invalid_token")
				m.logf2("connectors: whatsapp-agent token refused; workspace=%s polling stopped", ws)
				return
			case errors.Is(err, ErrWhatsAppAgentPollReplaced):
				m.svc.whatsappAgentSetState(ws, token, "error")
				if serr := cfg.sleep(ctx, cfg.replaced); serr != nil {
					return
				}
				continue
			case errors.Is(err, ErrWhatsAppAgentRateLimited):
				m.svc.whatsappAgentSetState(ws, token, "rate_limited")
				if serr := cfg.sleep(ctx, cfg.rateWait); serr != nil {
					return
				}
				continue
			default:
				failures++
				m.svc.whatsappAgentSetState(ws, token, "reconnecting")
				m.logf2("connectors: whatsapp-agent poll failed; workspace=%s failures=%d", ws, failures)
				if serr := cfg.sleep(ctx, whatsappAgentRetryWait(failures, cfg.retryBase, cfg.retryMax)); serr != nil {
					return
				}
				continue
			}
		}
		failures = 0
		waitSeconds = cfg.pollSeconds
		m.svc.whatsappAgentSetState(ws, token, "connected")
		if page == nil {
			continue
		}
		// #receive: names first, then messages in order; the owner
		// advances on every message; the offset persists when it
		// or the owner changed.
		for id, name := range page.Names {
			names[id] = name
		}
		ownerChanged := false
		for _, msg := range page.Messages {
			if msg.From != owner {
				owner = msg.From
				ownerChanged = true
			}
			event, deliverable := whatsappAgentMessageEvent(msg, names, cfg.now(), cfg.answerAfter)
			if !deliverable || seen.remember(event.dedupKey) {
				continue
			}
			m.deliver(ctx, ws, token, event)
		}
		offsetChanged := offset == nil || *offset != page.NextOffset
		next := page.NextOffset
		offset = &next
		if !m.svc.whatsappAgentAdvance(ws, token, next, owner) {
			return
		}
		if ownerChanged || offsetChanged {
			m.persistOffset(ctx, ws, token, next, owner)
		}
	}
}

// deliver runs one inbound message through the orchestrator turn
// and posts the answer back (Bun sink.message → threads.receive →
// adapter post). A missing orchestrator posts the Bun no-agent
// text. The received mark-read is best-effort and precedes the
// turn, like Bun's accept reaction. A busy runner posts the busy
// text; any other failure logs by class and posts nothing.
func (m *WhatsAppAgentTransportManager) deliver(ctx context.Context, workspaceID, token string, event *whatsappAgentInbound) {
	snap, ok := m.svc.whatsappAgentSnapshot(workspaceID)
	if !ok || !whatsappAgentSameToken(snap.token, token) {
		return
	}
	if snap.orchestratorID == "" {
		if _, err := m.transport.SendText(ctx, token, event.from, whatsappAgentNoAgentText); err != nil && ctx.Err() == nil {
			m.logf2("connectors: whatsapp-agent no-agent post failed; workspace=%s", workspaceID)
		}
		return
	}
	if err := m.transport.MarkRead(ctx, token, event.id); err != nil && ctx.Err() == nil {
		m.logf2("connectors: whatsapp-agent mark-read failed; workspace=%s", workspaceID)
	}
	text := event.text
	if text == "" && len(event.files) > 0 {
		// No media download producer yet: the file names ride as
		// the message text (Bun's fileNames fallback).
		names := make([]string, 0, len(event.files))
		for _, f := range event.files {
			names = append(names, f.Name)
		}
		text = strings.Join(names, ", ")
	}
	_, reply, _, err := m.runner(ctx, snap.orchestratorID, text, nil)
	if err != nil {
		if errTelegramTurnBusy(err) {
			if _, serr := m.transport.SendText(ctx, token, event.from, whatsappAgentBusyText); serr != nil && ctx.Err() == nil {
				m.logf2("connectors: whatsapp-agent busy post failed; workspace=%s", workspaceID)
			}
			return
		}
		if ctx.Err() == nil {
			m.logf2("connectors: whatsapp-agent turn failed; workspace=%s", workspaceID)
		}
		return
	}
	if strings.TrimSpace(reply) == "" {
		return
	}
	for _, chunk := range whatsAppChunks(reply) {
		if _, err := m.transport.SendText(ctx, token, event.from, chunk); err != nil {
			if ctx.Err() == nil {
				m.logf2("connectors: whatsapp-agent reply post failed; workspace=%s", workspaceID)
			}
			return
		}
	}
}

// persistOffset patches whatsappAgentOffset/whatsappAgentOwnerId
// into the sealed credential record (Bun #saveWhatsAppAgent). The
// record is re-read and its token re-checked, so a reconnect that
// landed meanwhile is never clobbered. Memory-only services (no
// credential store) skip silently; failures log by class only.
func (m *WhatsAppAgentTransportManager) persistOffset(ctx context.Context, workspaceID, token string, offset int64, ownerID string) {
	if m.svc == nil || m.svc.credentials == nil {
		return
	}
	key := messagingConnectionID(PlatformWhatsAppAgent, workspaceID)
	stored, err := m.svc.credentials.LoadCredentials(ctx)
	if err != nil {
		m.logf2("connectors: whatsapp-agent offset persist failed; workspace=%s", workspaceID)
		return
	}
	values := stored[key]
	if values == nil || !whatsappAgentSameToken(values[whatsappAgentCredentialKey], token) {
		return
	}
	values["whatsappAgentOffset"] = strconv.FormatInt(offset, 10)
	if ownerID != "" {
		values["whatsappAgentOwnerId"] = ownerID
	}
	if err := m.svc.credentials.SaveCredentials(ctx, key, values); err != nil {
		m.logf2("connectors: whatsapp-agent offset persist failed; workspace=%s", workspaceID)
	}
}

// WithWhatsAppAgentTransport attaches the WhatsApp Agent routes
// (when router is non-nil; pass nil when the coordinator already
// serves them through connectors.Routes) and starts the polling
// transport manager over svc under ctx. It returns the announced
// capability names — [whatsapp-agent-connector-v1] only when the
// transport is actually live (service present, runner wired,
// manager started), nil otherwise — together with the manager, so
// the daemon can stop it in Close and gate the teamapi manifest
// announcement on len(announced) > 0. Routes attached with a nil
// router still serve when the coordinator appends
// WhatsAppAgentRoutes itself; announcing is the manifest def's job
// (see docs/lanes/whatsapp_agent_transport.md for the coordinator
// lines). The manager runs until ctx ends or Stop is called.
func WithWhatsAppAgentTransport(ctx context.Context, router *teamapi.Router, svc *WhatsAppAgentService, opts WhatsAppAgentTransportOptions) ([]string, *WhatsAppAgentTransportManager) {
	if router != nil {
		WithWhatsAppAgent(router, svc)
	}
	if svc == nil || opts.Runner == nil {
		return nil, nil
	}
	mgr := NewWhatsAppAgentTransportManager(svc, opts)
	if err := mgr.Start(ctx); err != nil {
		svc.logf2("connectors: whatsapp-agent transport did not start")
		return nil, nil
	}
	return []string{CapabilityWhatsAppAgent}, mgr
}
