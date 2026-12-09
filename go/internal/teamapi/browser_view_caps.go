package teamapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

// browser_view: the eight browser-view sub-capabilities of
// browser-view-v1 (inventory §6 browser, PARTIAL there: "all 9
// strings announced; stream producer answers unavailable") —
//
//	frame-point      browser-view-frame-point
//	clipboard        browser-view-clipboard
//	cursor           browser-view-cursor
//	viewport         browser-view-viewport
//	frame-size       browser-view-frame-size
//	context-menu     browser-view-context-menu
//	page-copy-v1     browser-view-page-copy-v1
//	dialog-v1        browser-view-dialog-v1
//
// plus the base browser-view session surface (POST create, DELETE
// close) whose stream lives at GET .../stream.
//
// The sub-capabilities have no HTTP routes of their own. In the Bun
// contract (packages/contracts/src/team-protocol/browser-view-v1.ts
// at the pin) they are stream negotiatons carried as query params on
// the stream URL, plus host→client messages and client→host input
// gating:
//
//	query:  frameAck=1 (frame-point), cursor=1, viewport=WxH,
//	        frame=WxH (frame-size), menu=1 (context-menu),
//	        pageCopy=1, dialog=1
//	host→client: copied / copyTooLarge (clipboard), cursor,
//	        context-menu, pageCopied (page-copy), dialog
//	client→host: ack (frame-point), paste/copy/cut (clipboard),
//	        dialog answers — filtered by browserViewInputForHost
//	        according to the negotiated namesFrames/clipboard caps.
//
// The Bun headless host passes no browserView gateway
// (route-browser.ts answers 404 "The live browser view is
// unavailable." on create/close before reading the body, and the
// stream has no gateway to upgrade to), yet announces all nine
// strings by fallthrough. browser_empty.go mirrors that
// announcement today and serves the honest 404 routes; this lane
// does not change that fallthrough (its test pins it — removing it
// is a coordinator decision, recorded in the lane report). What
// this lane adds is everything below the announcement:
//
//   - the pure contract projections: query parsers/encoders, host
//     message constructors with the contract bounds, cursor and
//     context-menu vocabularies, input gating/validation, and the
//     session request/response shapes — each with the Bun limits;
//   - the honest-empty producer surface: with no producer injected
//     the three session routes answer the exact Bun unavailable
//     text (404) and no host message can be produced;
//   - BrowserViewProducer, the seam a real producer (an Electron
//     gateway or a future headless capture stack) implements, and
//     WithBrowserViewCapabilities, which declares every def and
//     announces the base capability and ONLY the sub-capabilities
//     the injected producer declares. No producer exists in the Go
//     host today, so in production the attach announces nothing
//     new and the sub-capabilities stay markers over the honest
//     404 surface, exactly as the inventory records.
//
// Two honest limits of the frame dispatcher, documented rather than
// hidden: the stream route (GET .../stream) is a WebSocket upgrade
// in Bun and cannot be served by a Handler here, so it keeps the
// unavailable answer even with a producer injected (session
// create/close become real; the frames do not flow until a
// transport lane serves the upgrade); and decoder throws that Bun
// surfaces as masked 500s (invalid session request/response)
// answer 400 / masked 500 here per the Go lanes' mapping
// (browser_empty.go header).

// Stream negotiation query keys and wire limits (browser-view-v1.ts).
const (
	BrowserViewFrameAckQueryKey     = "frameAck"
	BrowserViewCursorQueryKey       = "cursor"
	BrowserViewViewportQueryKey     = "viewport"
	BrowserViewFrameSizeQueryKey    = "frame"
	BrowserViewContextMenuQueryKey  = "menu"
	BrowserViewPageCopyQueryKey     = "pageCopy"
	BrowserViewDialogQueryKey       = "dialog"
	browserViewIdentifierLimit      = browserEmptyIdentifierLimit
	browserViewSessionPathLimit     = browserEmptyURLLimit
	BrowserViewDialogMessageMax     = 2_000
	BrowserViewContextMenuURLMax    = 2_048
	BrowserViewContextMenuMaxList   = 32
	BrowserViewMaxClipboardText     = 100_000
	BrowserViewMaxFrameBytes        = 2 * 1024 * 1024
	BrowserViewPageCopyAfterInputMs = 5_000
)

// Viewport limits (BROWSER_VIEW_VIEWPORT_LIMITS).
const (
	BrowserViewMinWidth  = 320
	BrowserViewMinHeight = 240
	BrowserViewMaxWidth  = 2_560
	BrowserViewMaxHeight = 2_560
)

// Fixed route texts (Bun source texts, error.team.*).
const (
	browserViewSessionNotFoundText = "Browser view session not found."
	browserViewInvalidRequestText  = "Invalid browser view request."
	browserViewInvalidResponseText = "Invalid browser view response."
	browserViewInvalidMessageText  = "Invalid browser view message."
	browserViewInvalidInputText    = "Invalid browser view input."
)

// BrowserViewCursors is the contract cursor vocabulary
// (BROWSER_VIEW_CURSORS), in contract order.
var BrowserViewCursors = []string{
	"default", "pointer", "text", "vertical-text", "crosshair",
	"cell", "wait", "progress", "help", "move", "grab", "grabbing",
	"not-allowed", "zoom-in", "zoom-out", "ew-resize", "ns-resize",
	"nesw-resize", "nwse-resize", "col-resize", "row-resize", "none",
}

// BrowserViewContextMenuItems is the contract context-menu item
// vocabulary (BROWSER_VIEW_CONTEXT_MENU_ITEMS), in contract order.
var BrowserViewContextMenuItems = []string{
	"copy-link", "copy-image-address", "cut", "copy", "paste", "select-all",
}

// browserViewSubCapabilities lists the eight sub-capabilities in
// contract order — the set WithBrowserViewCapabilities may announce
// for a producer.
var browserViewSubCapabilities = []string{
	BrowserViewFramePointCapability,
	BrowserViewClipboardCapability,
	BrowserViewCursorCapability,
	BrowserViewViewportCapability,
	BrowserViewFrameSizeCapability,
	BrowserViewContextMenuCapability,
	BrowserViewPageCopyCapability,
	BrowserViewDialogCapability,
}

// BrowserViewViewport is the contract's {width, height} pair
// (BrowserViewViewport). The query encoders round like the TS ones.
type BrowserViewViewport struct {
	Width  float64
	Height float64
}

// BrowserViewDialog is one host→client dialog (alert | confirm)
// with its contract bounds already applied by the constructor.
type BrowserViewDialog struct {
	ID      string
	Type    string
	Message string
}

// BrowserViewContextMenu is the projected context-menu host
// message: Items in canonical contract order (copy-link only with
// Link set, copy-image-address only with Image set), Link/Image
// absent when nil.
type BrowserViewContextMenu struct {
	Items []string
	Link  *string
	Image *string
}

// --- stream negotiation queries --------------------------------------------

// browserViewQueryFlag mirrors browserViewClientAcksFrames and
// siblings: the param must be exactly "1".
func browserViewQueryFlag(query url.Values, key string) bool {
	return query.Get(key) == "1"
}

// BrowserViewClientAcksFrames reports whether the stream URL asks
// for frame-point negotiation (frameAck=1): the client acks frames
// by sequence and pointer inputs may carry that sequence.
func BrowserViewClientAcksFrames(query url.Values) bool {
	return browserViewQueryFlag(query, BrowserViewFrameAckQueryKey)
}

// BrowserViewClientWantsCursor reports cursor=1.
func BrowserViewClientWantsCursor(query url.Values) bool {
	return browserViewQueryFlag(query, BrowserViewCursorQueryKey)
}

// BrowserViewClientWantsContextMenu reports menu=1.
func BrowserViewClientWantsContextMenu(query url.Values) bool {
	return browserViewQueryFlag(query, BrowserViewContextMenuQueryKey)
}

// BrowserViewClientWantsPageCopy reports pageCopy=1.
func BrowserViewClientWantsPageCopy(query url.Values) bool {
	return browserViewQueryFlag(query, BrowserViewPageCopyQueryKey)
}

// BrowserViewClientWantsDialog reports dialog=1.
func BrowserViewClientWantsDialog(query url.Values) bool {
	return browserViewQueryFlag(query, BrowserViewDialogQueryKey)
}

// BrowserViewViewportQuery encodes a viewport the way
// browserViewViewportQuery does: both dimensions rounded.
func BrowserViewViewportQuery(viewport BrowserViewViewport) string {
	return strconv.Itoa(int(math.Round(viewport.Width))) + "x" +
		strconv.Itoa(int(math.Round(viewport.Height)))
}

// browserViewBoundedDimension mirrors the frame-size encoder's
// bound: round, clamp into [1, 9999], non-finite reads as 1.
func browserViewBoundedDimension(value float64) int {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 1
	}
	rounded := int(math.Round(value))
	if rounded < 1 {
		return 1
	}
	if rounded > 9_999 {
		return 9_999
	}
	return rounded
}

// BrowserViewFrameSizeQuery encodes a frame size the way
// browserViewFrameSizeQuery does (each dimension bounded to
// [1, 9999] after rounding; non-finite reads as 1).
func BrowserViewFrameSizeQuery(size BrowserViewViewport) string {
	return strconv.Itoa(browserViewBoundedDimension(size.Width)) + "x" +
		strconv.Itoa(browserViewBoundedDimension(size.Height))
}

// browserViewParseDimensionPair splits a "WxH" query value the way
// the contract regexes do. digits is the accepted digit count per
// dimension; leadingZeroOK=false additionally requires the first
// digit to be non-zero (the frame-size regex).
func browserViewParseDimensionPair(value string, minDigits, maxDigits int, leadingZeroOK bool) (int, int, bool) {
	parts := strings.Split(value, "x")
	if len(parts) != 2 {
		return 0, 0, false
	}
	dimensions := [2]int{}
	for i, part := range parts {
		if len(part) < minDigits || len(part) > maxDigits {
			return 0, 0, false
		}
		if !leadingZeroOK && part[0] == '0' {
			return 0, 0, false
		}
		for _, r := range part {
			if r < '0' || r > '9' {
				return 0, 0, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return 0, 0, false
		}
		dimensions[i] = n
	}
	return dimensions[0], dimensions[1], true
}

// BrowserViewClientViewport parses the viewport=WxH stream param
// (3–4 digits per dimension, within BROWSER_VIEW_VIEWPORT_LIMITS);
// anything else reads as absent, per browserViewClientViewport.
func BrowserViewClientViewport(query url.Values) (BrowserViewViewport, bool) {
	width, height, ok := browserViewParseDimensionPair(
		query.Get(BrowserViewViewportQueryKey), 3, 4, true)
	if !ok || width < BrowserViewMinWidth || width > BrowserViewMaxWidth ||
		height < BrowserViewMinHeight || height > BrowserViewMaxHeight {
		return BrowserViewViewport{}, false
	}
	return BrowserViewViewport{Width: float64(width), Height: float64(height)}, true
}

// BrowserViewClientFrameSize parses the frame=WxH stream param
// (1–4 digits per dimension, no leading zero), per
// browserViewClientFrameSize.
func BrowserViewClientFrameSize(query url.Values) (BrowserViewViewport, bool) {
	width, height, ok := browserViewParseDimensionPair(
		query.Get(BrowserViewFrameSizeQueryKey), 1, 4, false)
	if !ok {
		return BrowserViewViewport{}, false
	}
	return BrowserViewViewport{Width: float64(width), Height: float64(height)}, true
}

// --- host→client messages ----------------------------------------------------

// BrowserViewNormalizeCursor mirrors the contract decoder: a known
// cursor passes through, anything else reads as "default".
func BrowserViewNormalizeCursor(cursor string) string {
	for _, known := range BrowserViewCursors {
		if cursor == known {
			return cursor
		}
	}
	return "default"
}

// BrowserViewCursorMessage encodes {type:"cursor",cursor} with the
// decoder's normalization (unknown cursors read as "default").
func BrowserViewCursorMessage(cursor string) json.RawMessage {
	return browserViewEncodeMessage(map[string]any{
		"type":   "cursor",
		"cursor": BrowserViewNormalizeCursor(cursor),
	})
}

// BrowserViewCopiedMessage encodes {type:"copied",text}; ok=false
// when the text exceeds the contract clipboard bound (the producer
// then answers copyTooLarge instead — see BrowserViewCopiedForText).
func BrowserViewCopiedMessage(text string) (json.RawMessage, bool) {
	if utf16Len(text) > BrowserViewMaxClipboardText {
		return nil, false
	}
	return browserViewEncodeMessage(map[string]any{
		"type": "copied",
		"text": text,
	}), true
}

// BrowserViewCopyTooLargeMessage encodes {type:"copyTooLarge"}.
func BrowserViewCopyTooLargeMessage() json.RawMessage {
	return browserViewEncodeMessage(map[string]any{"type": "copyTooLarge"})
}

// BrowserViewCopiedForText is the clipboard producer projection:
// copied when the text fits the bound, copyTooLarge when it does
// not (encodeBrowserViewCopied over the contract's two shapes).
func BrowserViewCopiedForText(text string) json.RawMessage {
	if message, ok := BrowserViewCopiedMessage(text); ok {
		return message
	}
	return BrowserViewCopyTooLargeMessage()
}

// BrowserViewPageCopiedMessage encodes {type:"pageCopied",text};
// the contract requires a non-empty bounded text, so ok=false for
// empty or oversized text.
func BrowserViewPageCopiedMessage(text string) (json.RawMessage, bool) {
	if text == "" || utf16Len(text) > BrowserViewMaxClipboardText {
		return nil, false
	}
	return browserViewEncodeMessage(map[string]any{
		"type": "pageCopied",
		"text": text,
	}), true
}

// browserViewIsIdentifier mirrors the contracts' isIdentifier:
// non-empty, at most identifier-limit UTF-16 units.
func browserViewIsIdentifier(value string) bool {
	return value != "" && utf16Len(value) <= browserViewIdentifierLimit
}

// BrowserViewDialog.Valid reports whether the dialog satisfies the
// contract decoder (identifier id, alert|confirm, message within
// the dialog bound).
func (d BrowserViewDialog) Valid() bool {
	if !browserViewIsIdentifier(d.ID) {
		return false
	}
	if d.Type != "alert" && d.Type != "confirm" {
		return false
	}
	return utf16Len(d.Message) <= BrowserViewDialogMessageMax
}

// BrowserViewDialogMessage encodes {type:"dialog",dialog}; a nil
// dialog encodes the dialog-closed message ({dialog:null}). ok=
// false when a non-nil dialog fails Valid.
func BrowserViewDialogMessage(dialog *BrowserViewDialog) (json.RawMessage, bool) {
	if dialog == nil {
		return browserViewEncodeMessage(map[string]any{
			"type":   "dialog",
			"dialog": nil,
		}), true
	}
	if !dialog.Valid() {
		return nil, false
	}
	return browserViewEncodeMessage(map[string]any{
		"type": "dialog",
		"dialog": map[string]any{
			"id":      dialog.ID,
			"type":    dialog.Type,
			"message": dialog.Message,
		},
	}), true
}

// BrowserViewProjectContextMenu mirrors decodeHostMessageValue's
// context-menu branch: at most 32 listed items, URLs within the
// menu bound, items filtered to the canonical vocabulary in
// contract order, copy-link only with a link and
// copy-image-address only with an image. ok=false when the listing
// or a URL violates the bounds (the contract throws there).
func BrowserViewProjectContextMenu(listed []string, link, image *string) (BrowserViewContextMenu, bool) {
	if len(listed) > BrowserViewContextMenuMaxList {
		return BrowserViewContextMenu{}, false
	}
	if link != nil && utf16Len(*link) > BrowserViewContextMenuURLMax {
		return BrowserViewContextMenu{}, false
	}
	if image != nil && utf16Len(*image) > BrowserViewContextMenuURLMax {
		return BrowserViewContextMenu{}, false
	}
	wanted := make(map[string]bool, len(listed))
	for _, item := range listed {
		wanted[item] = true
	}
	items := []string{}
	for _, item := range BrowserViewContextMenuItems {
		if !wanted[item] {
			continue
		}
		if item == "copy-link" && link == nil {
			continue
		}
		if item == "copy-image-address" && image == nil {
			continue
		}
		items = append(items, item)
	}
	return BrowserViewContextMenu{Items: items, Link: link, Image: image}, true
}

// BrowserViewContextMenuMessage encodes the projected menu as the
// {type:"context-menu",items[,link][,image]} host message.
// ok=false when the listing violates the contract bounds.
func BrowserViewContextMenuMessage(listed []string, link, image *string) (json.RawMessage, bool) {
	menu, ok := BrowserViewProjectContextMenu(listed, link, image)
	if !ok {
		return nil, false
	}
	message := map[string]any{
		"type":  "context-menu",
		"items": menu.Items,
	}
	if menu.Link != nil {
		message["link"] = *menu.Link
	}
	if menu.Image != nil {
		message["image"] = *menu.Image
	}
	return browserViewEncodeMessage(message), true
}

// browserViewEncodeMessage marshals one host message. The payloads
// above only carry strings, nil and string slices, so Marshal
// cannot fail; the empty fallback keeps the contract's message
// error text honest if that ever changes.
func browserViewEncodeMessage(message map[string]any) json.RawMessage {
	encoded, err := json.Marshal(message)
	if err != nil {
		return json.RawMessage(`{"type":"copyTooLarge"}`)
	}
	return encoded
}

// --- client→host inputs ------------------------------------------------------

// BrowserViewInput is the typed subset of BrowserViewInput the
// negotiation gating touches (ack / clipboard / dialog). Pointer
// and key inputs ride through untouched except for the sequence
// stripping browserViewInputForHost performs.
type BrowserViewInput struct {
	Type     string
	Sequence *uint32
	Text     string
	ID       string
	Accept   bool
}

// BrowserViewInputForHost mirrors browserViewInputForHost: without
// frame-point acks the ack input is dropped and a pointer's
// sequence is stripped; without the clipboard capability
// paste/copy/cut are dropped. ok=false means "do not forward". The
// caller's input is never mutated.
func BrowserViewInputForHost(input BrowserViewInput, namesFrames, clipboard bool) (BrowserViewInput, bool) {
	if !namesFrames && input.Type == "ack" {
		return BrowserViewInput{}, false
	}
	if !clipboard && (input.Type == "paste" || input.Type == "copy" || input.Type == "cut") {
		return BrowserViewInput{}, false
	}
	if input.Type != "pointer" || input.Sequence == nil || namesFrames {
		return input, true
	}
	released := input
	released.Sequence = nil
	return released, true
}

// BrowserViewAckInput builds a contract ack (sequence 1..2^32-1).
func BrowserViewAckInput(sequence uint32) (BrowserViewInput, bool) {
	if sequence == 0 {
		return BrowserViewInput{}, false
	}
	seq := sequence
	return BrowserViewInput{Type: "ack", Sequence: &seq}, true
}

// browserViewClipboardInput builds a paste/cut input: non-empty
// text within the clipboard bound (the contract decoder's rule).
func browserViewClipboardInput(kind, text string) (BrowserViewInput, bool) {
	if text == "" || utf16Len(text) > BrowserViewMaxClipboardText {
		return BrowserViewInput{}, false
	}
	return BrowserViewInput{Type: kind, Text: text}, true
}

// BrowserViewPasteInput builds a {type:"paste",text} input.
func BrowserViewPasteInput(text string) (BrowserViewInput, bool) {
	return browserViewClipboardInput("paste", text)
}

// BrowserViewCutInput builds a {type:"cut",text} input.
func BrowserViewCutInput(text string) (BrowserViewInput, bool) {
	return browserViewClipboardInput("cut", text)
}

// BrowserViewCopyInput builds a {type:"copy"} input.
func BrowserViewCopyInput() BrowserViewInput {
	return BrowserViewInput{Type: "copy"}
}

// BrowserViewDialogInput builds a {type:"dialog",id,accept} answer
// input; ok=false when the id is not an identifier.
func BrowserViewDialogInput(id string, accept bool) (BrowserViewInput, bool) {
	if !browserViewIsIdentifier(id) {
		return BrowserViewInput{}, false
	}
	return BrowserViewInput{Type: "dialog", ID: id, Accept: accept}, true
}

// --- sessions ------------------------------------------------------------------

// BrowserViewSessionRequest is the producer-side create call: the
// authenticated member and team session plus the validated tabId.
type BrowserViewSessionRequest struct {
	MemberID      string
	TeamSessionID string
	TabID         string
}

// BrowserViewSession is the producer's session answer, validated
// against decodeBrowserViewSessionResponse before it is served.
type BrowserViewSession struct {
	ID         string
	TabID      string
	StreamPath string
}

// BrowserViewValidStreamPath mirrors browserViewStreamSessionId:
// the pathname of streamPath must be
// /v1/browser/view/sessions/<id>/stream with a 1–64 char
// [A-Za-z0-9_-] session segment equal to sessionID.
func BrowserViewValidStreamPath(sessionID, streamPath string) bool {
	if !browserViewIsIdentifier(sessionID) {
		return false
	}
	if utf16Len(streamPath) > browserViewSessionPathLimit {
		return false
	}
	parsed, err := url.Parse(streamPath)
	if err != nil {
		return false
	}
	path := parsed.Path
	if path == "" {
		// browserViewStreamSessionId runs on the URL pathname; a
		// bare path parses into Path directly.
		path = streamPath
	}
	const prefix = "/v1/browser/view/sessions/"
	const suffix = "/stream"
	if !strings.HasPrefix(path, prefix) || !strings.HasSuffix(path, suffix) {
		return false
	}
	segment := strings.TrimSuffix(strings.TrimPrefix(path, prefix), suffix)
	if segment == "" || len(segment) > 64 || segment != sessionID {
		return false
	}
	for _, r := range segment {
		if (r < 'A' || r > 'Z') && (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// BrowserViewProducer is the real browser-view producer seam: a
// gateway that can open/close view sessions over real tabs and
// declare which of the eight sub-capabilities it actually serves
// (frames with acks, clipboard, cursor track, viewport, frame
// size, context menu, page copy, dialogs). No implementation
// exists in the Go host today — the headless host has no Chromium
// and no display (Bun HeadlessBrowserHost), so the coordinator
// injects one only when a capture/stream producer lands, and the
// sub-capabilities announce only for the names it declares here.
type BrowserViewProducer interface {
	BrowserViewCapabilities() []string
	CreateBrowserViewSession(ctx context.Context, in BrowserViewSessionRequest) (BrowserViewSession, error)
	CloseBrowserViewSession(ctx context.Context, sessionID, memberID string) (bool, error)
}

// BrowserViewOptions carries the producer. A nil (or typed-nil)
// producer leaves every sub-capability on the honest marker
// surface: defs declared, routes answering the Bun unavailable
// text, nothing newly announced by this attach.
type BrowserViewOptions struct {
	Producer BrowserViewProducer
}

// Wire paths (pinned contracts, TEAM_API_ROUTES.browser).
const (
	browserViewSessionsRoute      = "/v1/browser/view/sessions"
	browserViewSessionRoute       = "/v1/browser/view/sessions/{sessionId}"
	browserViewSessionStreamRoute = "/v1/browser/view/sessions/{sessionId}/stream"
)

// browserViewSubCapDeclared reports whether name is one of the
// eight contract sub-capabilities.
func browserViewSubCapDeclared(name string) bool {
	for _, known := range browserViewSubCapabilities {
		if name == known {
			return true
		}
	}
	return false
}

// WithBrowserViewCapabilities declares the browser-view defs (base
// + the eight sub-capability markers) and attaches the session
// routes. Without a producer the routes answer the Bun headless
// unavailable text (404, browserEmptyViewUnavailableText) — the
// same handler browser_empty.go serves — and nothing is announced
// by this attach. With a producer, create/close are served by it
// (the stream route keeps the unavailable answer: a WebSocket
// upgrade is not a frame Handler; see the header), the base
// browser-view capability announces, and each declared
// sub-capability announces. It returns the capability names THIS
// attach announced (base first, then sub-capabilities in contract
// order), for the daemon to log. Safe to call again with the same
// producer (idempotent).
func (r *Router) WithBrowserViewCapabilities(opts BrowserViewOptions) []string {
	producer := opts.Producer
	if !browserTailPresent(producer) {
		producer = nil
	}
	refs := []RouteRef{
		{Method: "POST", Path: browserViewSessionsRoute},
		{Method: "DELETE", Path: browserViewSessionRoute},
		{Method: "GET", Path: browserViewSessionStreamRoute},
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	r.ensureCapabilityDefLocked(BrowserViewCapability, refs)
	for _, name := range browserViewSubCapabilities {
		r.ensureCapabilityDefLocked(name, nil)
	}

	routes := []Route{
		{Method: "POST", Pattern: browserViewSessionsRoute, Capability: BrowserViewCapability, Handler: browserViewCreateSessionHandler(producer)},
		{Method: "DELETE", Pattern: browserViewSessionRoute, Capability: BrowserViewCapability, Handler: browserViewCloseSessionHandler(producer)},
		{Method: "GET", Pattern: browserViewSessionStreamRoute, Capability: BrowserViewCapability, Handler: browserEmptyViewUnavailable},
	}
	for _, route := range routes {
		found := false
		for i := range r.routes {
			if r.routes[i].Method == route.Method && r.routes[i].Pattern == route.Pattern {
				r.routes[i].Capability = route.Capability
				r.routes[i].Handler = route.Handler
				found = true
			}
		}
		if !found {
			r.routes = append(r.routes, route)
		}
	}

	if producer == nil {
		return []string{}
	}
	r.setAnnouncedLocked(BrowserViewCapability)
	announced := []string{BrowserViewCapability}
	declared := map[string]bool{}
	for _, name := range producer.BrowserViewCapabilities() {
		declared[name] = true
	}
	for _, name := range browserViewSubCapabilities {
		if declared[name] {
			r.setAnnouncedLocked(name)
			announced = append(announced, name)
		}
	}
	return announced
}

// browserViewCreateSessionHandler serves POST
// /v1/browser/view/sessions. Bun checks the gateway before the
// body (404 unavailable); with a producer it decodes {tabId} and
// answers 201 with the session projection. The producer's answer
// is validated against decodeBrowserViewSessionResponse; an
// invalid answer or a producer failure is a masked 500.
func browserViewCreateSessionHandler(producer BrowserViewProducer) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if producer == nil {
			return Result{}, errNotFound(browserEmptyViewUnavailableText)
		}
		raw, err := browserEmptyObject(req.Body)
		if err != nil {
			return Result{}, err
		}
		tabID, ok := "", false
		if encoded, present := raw["tabId"]; present {
			tabID, ok = browserEmptyIdentifierValue(encoded)
		}
		if !ok {
			return Result{}, errInvalid(browserViewInvalidRequestText)
		}
		session, err := producer.CreateBrowserViewSession(ctx, BrowserViewSessionRequest{
			MemberID:      req.Peer.MemberID,
			TeamSessionID: req.Peer.SessionID,
			TabID:         tabID,
		})
		if err != nil {
			return Result{}, fmt.Errorf("browser_view: create session: %w", err)
		}
		if !browserViewIsIdentifier(session.ID) || !browserViewIsIdentifier(session.TabID) ||
			!BrowserViewValidStreamPath(session.ID, session.StreamPath) {
			return Result{}, fmt.Errorf("browser_view: create session: %s", browserViewInvalidResponseText)
		}
		body, err := json.Marshal(map[string]string{
			"id":         session.ID,
			"tabId":      session.TabID,
			"streamPath": session.StreamPath,
		})
		if err != nil {
			return Result{}, fmt.Errorf("browser_view: create session: %w", err)
		}
		return Result{Status: 201, Body: json.RawMessage(body)}, nil
	}
}

// browserViewCloseSessionHandler serves DELETE
// /v1/browser/view/sessions/{sessionId}. Without a producer it
// answers the Bun 404 unavailable text; with one, a missing
// session answers the Bun not-found text and a closed one 204.
func browserViewCloseSessionHandler(producer BrowserViewProducer) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if producer == nil {
			return Result{}, errNotFound(browserEmptyViewUnavailableText)
		}
		sessionID := req.Params["sessionId"]
		if !browserViewIsIdentifier(sessionID) {
			return Result{}, errInvalid("Invalid browser view session ID.")
		}
		closed, err := producer.CloseBrowserViewSession(ctx, sessionID, req.Peer.MemberID)
		if err != nil {
			return Result{}, fmt.Errorf("browser_view: close session: %w", err)
		}
		if !closed {
			return Result{}, errNotFound(browserViewSessionNotFoundText)
		}
		return Result{Status: 204}, nil
	}
}
