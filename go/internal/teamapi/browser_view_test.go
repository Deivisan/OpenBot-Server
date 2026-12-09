package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"strings"
	"testing"
)

// Hermetic tests for the browser_view lane: the eight
// browser-view sub-capabilities (stream query negotiation, host
// messages, input gating) and the gated WithBrowserViewCapabilities
// attach. Shapes and texts are the Bun contract's
// (browser-view-v1.ts, route-browser.ts, error/team.ts).

func browserViewDecode(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return decoded
}

func browserViewContains(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func TestBrowserViewQueryFlags(t *testing.T) {
	cases := []struct {
		name  string
		query url.Values
		want  func(url.Values) bool
	}{
		{"frameAck on", url.Values{"frameAck": {"1"}}, BrowserViewClientAcksFrames},
		{"frameAck off", url.Values{"frameAck": {"0"}}, BrowserViewClientAcksFrames},
		{"cursor on", url.Values{"cursor": {"1"}}, BrowserViewClientWantsCursor},
		{"cursor absent", url.Values{}, BrowserViewClientWantsCursor},
		{"menu on", url.Values{"menu": {"1"}}, BrowserViewClientWantsContextMenu},
		{"pageCopy on", url.Values{"pageCopy": {"1"}}, BrowserViewClientWantsPageCopy},
		{"dialog on", url.Values{"dialog": {"1"}}, BrowserViewClientWantsDialog},
		{"dialog wrong value", url.Values{"dialog": {"true"}}, BrowserViewClientWantsDialog},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := strings.HasSuffix(tc.name, " on")
			if got := tc.want(tc.query); got != want {
				t.Errorf("flag(%v) = %v, want %v", tc.query, got, want)
			}
		})
	}
}

func TestBrowserViewViewportQueryKeyParsing(t *testing.T) {
	cases := []struct {
		name   string
		value  string
		want   BrowserViewViewport
		wantOK bool
	}{
		{"nominal", "1280x720", BrowserViewViewport{Width: 1280, Height: 720}, true},
		{"minimum corner", "320x240", BrowserViewViewport{Width: 320, Height: 240}, true},
		{"maximum corner", "2560x2560", BrowserViewViewport{Width: 2560, Height: 2560}, true},
		{"leading zeros still in range", "0320x0240", BrowserViewViewport{Width: 320, Height: 240}, true},
		{"below min width", "319x240", BrowserViewViewport{}, false},
		{"below min height", "320x239", BrowserViewViewport{}, false},
		{"above max", "2561x720", BrowserViewViewport{}, false},
		{"two digits rejected", "80x720", BrowserViewViewport{}, false},
		{"five digits rejected", "12800x720", BrowserViewViewport{}, false},
		{"not a pair", "1280", BrowserViewViewport{}, false},
		{"empty", "", BrowserViewViewport{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := BrowserViewClientViewport(url.Values{"viewport": {tc.value}})
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Errorf("viewport %q = %+v, %v; want %+v, %v", tc.value, got, ok, tc.want, tc.wantOK)
			}
		})
	}
	if got := BrowserViewViewportQuery(BrowserViewViewport{Width: 1280.4, Height: 719.6}); got != "1280x720" {
		t.Errorf("ViewportQuery = %q, want 1280x720", got)
	}
}

func TestBrowserViewFrameSizeQueryKeyParsing(t *testing.T) {
	cases := []struct {
		name   string
		value  string
		want   BrowserViewViewport
		wantOK bool
	}{
		{"nominal", "800x600", BrowserViewViewport{Width: 800, Height: 600}, true},
		{"single digit", "1x1", BrowserViewViewport{Width: 1, Height: 1}, true},
		{"maximum", "9999x9999", BrowserViewViewport{Width: 9999, Height: 9999}, true},
		{"zero rejected", "0x600", BrowserViewViewport{}, false},
		{"leading zero rejected", "0800x600", BrowserViewViewport{}, false},
		{"five digits rejected", "10000x600", BrowserViewViewport{}, false},
		{"garbage", "axb", BrowserViewViewport{}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := BrowserViewClientFrameSize(url.Values{"frame": {tc.value}})
			if ok != tc.wantOK || (ok && got != tc.want) {
				t.Errorf("frame %q = %+v, %v; want %+v, %v", tc.value, got, ok, tc.want, tc.wantOK)
			}
		})
	}
	// Encoder bounds: round, clamp to [1, 9999], non-finite reads 1.
	cases2 := []struct {
		size BrowserViewViewport
		want string
	}{
		{BrowserViewViewport{Width: 800.6, Height: 599.4}, "801x599"},
		{BrowserViewViewport{Width: 0, Height: -3}, "1x1"},
		{BrowserViewViewport{Width: 20_000, Height: 12_345.6}, "9999x9999"},
		{BrowserViewViewport{Width: math.NaN(), Height: math.Inf(1)}, "1x1"},
	}
	for _, tc := range cases2 {
		if got := BrowserViewFrameSizeQuery(tc.size); got != tc.want {
			t.Errorf("FrameSizeQuery(%+v) = %q, want %q", tc.size, got, tc.want)
		}
	}
}

func TestBrowserViewCursorProjection(t *testing.T) {
	if len(BrowserViewCursors) != 22 {
		t.Fatalf("cursors = %d, want the contract's 22", len(BrowserViewCursors))
	}
	for _, cursor := range BrowserViewCursors {
		if got := BrowserViewNormalizeCursor(cursor); got != cursor {
			t.Errorf("NormalizeCursor(%q) = %q", cursor, got)
		}
	}
	if got := BrowserViewNormalizeCursor("sparkles"); got != "default" {
		t.Errorf("unknown cursor = %q, want default (contract decoder)", got)
	}
	decoded := browserViewDecode(t, BrowserViewCursorMessage("pointer"))
	if decoded["type"] != "cursor" || decoded["cursor"] != "pointer" {
		t.Errorf("cursor message = %v", decoded)
	}
	decoded = browserViewDecode(t, BrowserViewCursorMessage("nope"))
	if decoded["cursor"] != "default" {
		t.Errorf("unknown cursor message = %v, want default", decoded)
	}
}

func TestBrowserViewClipboardMessages(t *testing.T) {
	atBound := strings.Repeat("a", BrowserViewMaxClipboardText)
	overBound := strings.Repeat("a", BrowserViewMaxClipboardText+1)
	// UTF-16 units: 50_000 astral runes = 100_000 units (fits);
	// one more rune overflows the bound.
	astralAtBound := strings.Repeat("😀", 50_000)
	astralOver := strings.Repeat("😀", 50_001)

	message, ok := BrowserViewCopiedMessage(atBound)
	if !ok {
		t.Fatal("copied at the bound rejected")
	}
	if decoded := browserViewDecode(t, message); decoded["type"] != "copied" || decoded["text"] != atBound {
		t.Errorf("copied message head = %v...", decoded["type"])
	}
	if _, ok := BrowserViewCopiedMessage(overBound); ok {
		t.Error("copied over the bound accepted")
	}
	if _, ok := BrowserViewCopiedMessage(astralAtBound); !ok {
		t.Error("copied at the UTF-16 bound rejected")
	}
	if _, ok := BrowserViewCopiedMessage(astralOver); ok {
		t.Error("copied over the UTF-16 bound accepted")
	}
	if decoded := browserViewDecode(t, BrowserViewCopiedForText(overBound)); decoded["type"] != "copyTooLarge" {
		t.Errorf("oversized projection = %v, want copyTooLarge", decoded["type"])
	}
	if decoded := browserViewDecode(t, BrowserViewCopyTooLargeMessage()); decoded["type"] != "copyTooLarge" {
		t.Errorf("copyTooLarge message = %v", decoded)
	}
	// Empty copied text is legal (the contract decoder allows it);
	// pageCopied requires non-empty.
	if _, ok := BrowserViewCopiedMessage(""); !ok {
		t.Error("empty copied text rejected, want legal")
	}
	if _, ok := BrowserViewPageCopiedMessage(""); ok {
		t.Error("empty pageCopied text accepted")
	}
	message, ok = BrowserViewPageCopiedMessage("hello page")
	if !ok || browserViewDecode(t, message)["type"] != "pageCopied" {
		t.Errorf("pageCopied = %v, %v", message, ok)
	}
	if _, ok := BrowserViewPageCopiedMessage(overBound); ok {
		t.Error("oversized pageCopied accepted")
	}
}

func TestBrowserViewContextMenuProjection(t *testing.T) {
	link := "https://example.com/page"
	image := "https://example.com/img.png"

	menu, ok := BrowserViewProjectContextMenu(
		[]string{"paste", "copy-link", "bogus", "copy", "copy-image-address", "select-all"}, &link, &image)
	if !ok {
		t.Fatal("projection rejected")
	}
	wantItems := []string{"copy-link", "copy-image-address", "copy", "paste", "select-all"}
	if strings.Join(menu.Items, ",") != strings.Join(wantItems, ",") {
		t.Errorf("items = %v, want canonical order %v", menu.Items, wantItems)
	}

	// Without link/image the link items drop (contract filter).
	menu, ok = BrowserViewProjectContextMenu([]string{"copy-link", "copy-image-address", "cut"}, nil, nil)
	if !ok || strings.Join(menu.Items, ",") != "cut" {
		t.Errorf("no-url projection = %v, %v; want [cut]", menu.Items, ok)
	}

	// Bounds: >32 listed items, or a URL over the menu bound.
	long := make([]string, BrowserViewContextMenuMaxList+1)
	for i := range long {
		long[i] = "copy"
	}
	if _, ok := BrowserViewProjectContextMenu(long, &link, nil); ok {
		t.Error("33 listed items accepted")
	}
	hugeURL := strings.Repeat("a", BrowserViewContextMenuURLMax+1)
	if _, ok := BrowserViewProjectContextMenu([]string{"copy-link"}, &hugeURL, nil); ok {
		t.Error("oversized link accepted")
	}

	message, ok := BrowserViewContextMenuMessage([]string{"copy-link", "copy"}, &link, nil)
	if !ok {
		t.Fatal("menu message rejected")
	}
	decoded := browserViewDecode(t, message)
	if decoded["type"] != "context-menu" || decoded["link"] != link {
		t.Errorf("menu message = %v", decoded)
	}
	if _, present := decoded["image"]; present {
		t.Errorf("menu message carries image %v, want absent", decoded["image"])
	}
	items, _ := decoded["items"].([]any)
	if len(items) != 2 {
		t.Errorf("menu items = %v, want 2", items)
	}
	// Empty projection still encodes an (empty) items array.
	message, ok = BrowserViewContextMenuMessage(nil, nil, nil)
	if !ok || !strings.Contains(string(message), `"items":[]`) {
		t.Errorf("empty menu message = %s, %v", message, ok)
	}
}

func TestBrowserViewDialogProjection(t *testing.T) {
	dialog := BrowserViewDialog{ID: "d1", Type: "confirm", Message: "Delete tab?"}
	if !dialog.Valid() {
		t.Fatal("contract dialog invalid")
	}
	message, ok := BrowserViewDialogMessage(&dialog)
	if !ok {
		t.Fatal("dialog message rejected")
	}
	decoded := browserViewDecode(t, message)
	nested, _ := decoded["dialog"].(map[string]any)
	if decoded["type"] != "dialog" || nested["id"] != "d1" || nested["type"] != "confirm" || nested["message"] != "Delete tab?" {
		t.Errorf("dialog message = %v", decoded)
	}

	// Nil dialog is the dialog-closed message.
	message, ok = BrowserViewDialogMessage(nil)
	if !ok {
		t.Fatal("nil dialog rejected")
	}
	decoded = browserViewDecode(t, message)
	if decoded["type"] != "dialog" || decoded["dialog"] != nil {
		t.Errorf("nil dialog message = %v", decoded)
	}

	invalid := []BrowserViewDialog{
		{ID: "", Type: "alert", Message: "x"},
		{ID: strings.Repeat("a", 129), Type: "alert", Message: "x"},
		{ID: "d1", Type: "prompt", Message: "x"},
		{ID: "d1", Type: "alert", Message: strings.Repeat("a", BrowserViewDialogMessageMax+1)},
	}
	for _, candidate := range invalid {
		if candidate.Valid() {
			t.Errorf("dialog %+v accepted, want invalid", candidate)
		}
		if _, ok := BrowserViewDialogMessage(&candidate); ok {
			t.Errorf("dialog message for %+v accepted", candidate)
		}
	}
	atBound := BrowserViewDialog{ID: "d1", Type: "alert", Message: strings.Repeat("a", BrowserViewDialogMessageMax)}
	if !atBound.Valid() {
		t.Error("dialog at the message bound rejected")
	}
}

func TestBrowserViewInputForHost(t *testing.T) {
	sequence := uint32(7)
	cases := []struct {
		name                    string
		input                   BrowserViewInput
		namesFrames, clipboard  bool
		wantForward, wantSeqNil bool
	}{
		{"ack forwarded with frame-point", BrowserViewInput{Type: "ack", Sequence: &sequence}, true, false, true, false},
		{"ack dropped without frame-point", BrowserViewInput{Type: "ack", Sequence: &sequence}, false, true, false, false},
		{"paste dropped without clipboard", BrowserViewInput{Type: "paste", Text: "x"}, true, false, false, false},
		{"copy forwarded with clipboard", BrowserViewInput{Type: "copy"}, false, true, true, true},
		{"cut dropped without clipboard", BrowserViewInput{Type: "cut", Text: "x"}, false, false, false, false},
		{"pointer sequence stripped without frame-point", BrowserViewInput{Type: "pointer", Sequence: &sequence}, false, true, true, true},
		{"pointer sequence kept with frame-point", BrowserViewInput{Type: "pointer", Sequence: &sequence}, true, false, true, false},
		{"pointer without sequence untouched", BrowserViewInput{Type: "pointer"}, false, false, true, true},
		{"key untouched", BrowserViewInput{Type: "key"}, false, false, true, true},
		{"dialog answer untouched", BrowserViewInput{Type: "dialog", ID: "d1", Accept: true}, false, false, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, forward := BrowserViewInputForHost(tc.input, tc.namesFrames, tc.clipboard)
			if forward != tc.wantForward {
				t.Fatalf("forward = %v, want %v", forward, tc.wantForward)
			}
			if !forward {
				return
			}
			if (got.Sequence == nil) != tc.wantSeqNil {
				t.Errorf("sequence nil = %v, want %v", got.Sequence == nil, tc.wantSeqNil)
			}
		})
	}
	// Stripping must not mutate the caller's pointer.
	original := uint32(9)
	in := BrowserViewInput{Type: "pointer", Sequence: &original}
	if _, forward := BrowserViewInputForHost(in, false, false); !forward || in.Sequence == nil || *in.Sequence != 9 {
		t.Errorf("input mutated: %+v", in)
	}
}

func TestBrowserViewInputConstructors(t *testing.T) {
	if _, ok := BrowserViewAckInput(0); ok {
		t.Error("ack sequence 0 accepted")
	}
	ack, ok := BrowserViewAckInput(42)
	if !ok || ack.Type != "ack" || ack.Sequence == nil || *ack.Sequence != 42 {
		t.Errorf("ack = %+v, %v", ack, ok)
	}
	if _, ok := BrowserViewPasteInput(""); ok {
		t.Error("empty paste accepted")
	}
	if _, ok := BrowserViewPasteInput(strings.Repeat("a", BrowserViewMaxClipboardText+1)); ok {
		t.Error("oversized paste accepted")
	}
	if paste, ok := BrowserViewPasteInput("hello"); !ok || paste.Type != "paste" || paste.Text != "hello" {
		t.Errorf("paste = %+v, %v", paste, ok)
	}
	if cut, ok := BrowserViewCutInput("hello"); !ok || cut.Type != "cut" {
		t.Errorf("cut = %+v, %v", cut, ok)
	}
	if copyInput := BrowserViewCopyInput(); copyInput.Type != "copy" {
		t.Errorf("copy = %+v", copyInput)
	}
	if _, ok := BrowserViewDialogInput("", true); ok {
		t.Error("dialog answer without id accepted")
	}
	if answer, ok := BrowserViewDialogInput("d1", false); !ok || answer.Type != "dialog" || answer.Accept {
		t.Errorf("dialog answer = %+v, %v", answer, ok)
	}
}

func TestBrowserViewValidStreamPath(t *testing.T) {
	cases := []struct {
		sessionID, path string
		want            bool
	}{
		{"s1", "/v1/browser/view/sessions/s1/stream", true},
		{"AbC_9-x", "/v1/browser/view/sessions/AbC_9-x/stream?cursor=1", true},
		{"s1", "/v1/browser/view/sessions/s2/stream", false},
		{"s1", "/v1/browser/view/sessions//stream", false},
		{"s1", "/v1/browser/view/sessions/s1/other", false},
		{"s1", "/v1/browser/view/sessions/s1", false},
		// Contract parity: browserViewStreamSessionId runs on the
		// URL pathname, so an absolute URL with this pathname also
		// decodes (decodeBrowserViewSessionResponse accepts it).
		{"s1", "https://example.com/v1/browser/view/sessions/s1/stream", true},
		{"", "/v1/browser/view/sessions//stream", false},
		{strings.Repeat("a", 65), "/v1/browser/view/sessions/" + strings.Repeat("a", 65) + "/stream", false},
		{"s.1", "/v1/browser/view/sessions/s.1/stream", false},
	}
	for _, tc := range cases {
		if got := BrowserViewValidStreamPath(tc.sessionID, tc.path); got != tc.want {
			t.Errorf("ValidStreamPath(%q, %q) = %v, want %v", tc.sessionID, tc.path, got, tc.want)
		}
	}
}

// --- attach / handlers -------------------------------------------------------

type browserViewFakeProducer struct {
	caps      []string
	session   BrowserViewSession
	createErr error
	closed    bool
	closeErr  error

	creates []BrowserViewSessionRequest
	closes  []string
}

func (p *browserViewFakeProducer) BrowserViewCapabilities() []string { return p.caps }

func (p *browserViewFakeProducer) CreateBrowserViewSession(_ context.Context, in BrowserViewSessionRequest) (BrowserViewSession, error) {
	p.creates = append(p.creates, in)
	return p.session, p.createErr
}

func (p *browserViewFakeProducer) CloseBrowserViewSession(_ context.Context, sessionID, _ string) (bool, error) {
	p.closes = append(p.closes, sessionID)
	return p.closed, p.closeErr
}

func browserViewNine() []string {
	return append([]string{BrowserViewCapability}, browserViewSubCapabilities...)
}

func TestBrowserViewAttachWithoutProducer(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithBrowserViewCapabilities(BrowserViewOptions{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without a producer", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	for _, capability := range router.Capabilities() {
		if browserViewContains(browserViewNine(), capability) {
			t.Errorf("capabilities announce %q without a producer", capability)
		}
	}
	// The honest headless surface: exact Bun unavailable text on
	// all three session routes, before any body validation.
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/v1/browser/view/sessions", `{"tabId":"t1"}`},
		{"POST", "/v1/browser/view/sessions", `{}`},
		{"DELETE", "/v1/browser/view/sessions/s1", ``},
		{"GET", "/v1/browser/view/sessions/s1/stream", ``},
	} {
		result := router.Dispatch(context.Background(), tc.method, tc.path, json.RawMessage(tc.body))
		browserEmptyExpect(t, result, 404, browserEmptyViewUnavailableText)
	}

	// A typed-nil producer is no producer (must not announce/panic).
	router2 := NewRouter(newFakeStore(), "test")
	var typedNil *browserViewFakeProducer
	if announced := router2.WithBrowserViewCapabilities(BrowserViewOptions{Producer: typedNil}); len(announced) != 0 {
		t.Fatalf("typed-nil producer announced %v", announced)
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate() with typed-nil = %v", err)
	}
}

func TestBrowserViewAttachAfterBrowserEmptyKeepsFallthrough(t *testing.T) {
	// Production order (daemon.go calls WithBrowserEmpty first):
	// browser_empty already announces the nine strings by Bun
	// fallthrough; this attach adds no new announcement without a
	// producer and must not disturb the existing surface.
	router := newBrowserEmptyRouter()
	announced := router.WithBrowserViewCapabilities(BrowserViewOptions{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none newly announced", announced)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	result := router.Dispatch(context.Background(), "POST", "/v1/browser/view/sessions", json.RawMessage(`{"tabId":"t1"}`))
	browserEmptyExpect(t, result, 404, browserEmptyViewUnavailableText)
}

func TestBrowserViewAttachWithProducerGatesSubCaps(t *testing.T) {
	producer := &browserViewFakeProducer{
		caps:    []string{BrowserViewDialogCapability, BrowserViewCursorCapability, "browser-view-bogus"},
		session: BrowserViewSession{ID: "s1", TabID: "t1", StreamPath: "/v1/browser/view/sessions/s1/stream"},
		closed:  true,
	}
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithBrowserViewCapabilities(BrowserViewOptions{Producer: producer})
	want := []string{BrowserViewCapability, BrowserViewCursorCapability, BrowserViewDialogCapability}
	if strings.Join(announced, ",") != strings.Join(want, ",") {
		t.Fatalf("announced = %v, want %v (contract order, bogus ignored)", announced, want)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() = %v", err)
	}
	for _, capability := range want {
		if !browserViewContains(router.Capabilities(), capability) {
			t.Errorf("Capabilities() missing %q (have %v)", capability, router.Capabilities())
		}
	}
	for _, sub := range browserViewSubCapabilities {
		if sub == BrowserViewCursorCapability || sub == BrowserViewDialogCapability {
			continue
		}
		if browserViewContains(router.Capabilities(), sub) {
			t.Errorf("undeclared sub-capability %q announced", sub)
		}
	}

	// Create: producer sees member/session/tab; 201 with the
	// validated session projection.
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser/view/sessions",
		browserEmptyPeer(), json.RawMessage(`{"tabId":"t1"}`))
	browserEmptyExpect(t, result, 201, `"streamPath":"/v1/browser/view/sessions/s1/stream"`)
	if len(producer.creates) != 1 {
		t.Fatalf("creates = %v, want 1 call", producer.creates)
	}
	created := producer.creates[0]
	if created.MemberID != "m1" || created.TeamSessionID != "s1" || created.TabID != "t1" {
		t.Errorf("create request = %+v, want member m1 / session s1 / tab t1", created)
	}

	// Close: 204 when the producer closed it.
	result = router.DispatchPeer(context.Background(), "DELETE", "/v1/browser/view/sessions/s1",
		browserEmptyPeer(), nil)
	if result.Status != 204 {
		t.Errorf("close status = %d, want 204 (body %s)", result.Status, browserEmptyBodyText(t, result))
	}
	if len(producer.closes) != 1 || producer.closes[0] != "s1" {
		t.Errorf("closes = %v, want [s1]", producer.closes)
	}

	// The stream route stays honestly unavailable even with a
	// producer: no WebSocket transport in the frame dispatcher.
	result = router.Dispatch(context.Background(), "GET", "/v1/browser/view/sessions/s1/stream", nil)
	browserEmptyExpect(t, result, 404, browserEmptyViewUnavailableText)

	// Idempotent second attach with the same producer.
	again := router.WithBrowserViewCapabilities(BrowserViewOptions{Producer: producer})
	if strings.Join(again, ",") != strings.Join(want, ",") {
		t.Errorf("second attach announced = %v, want %v", again, want)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate() after second attach = %v", err)
	}
}

func TestBrowserViewProducerFailureModes(t *testing.T) {
	peer := browserEmptyPeer()

	// Producer error on create → masked 500 class.
	router := NewRouter(newFakeStore(), "test")
	router.WithBrowserViewCapabilities(BrowserViewOptions{Producer: &browserViewFakeProducer{
		createErr: errors.New("boom"),
	}})
	result := router.DispatchPeer(context.Background(), "POST", "/v1/browser/view/sessions", peer, json.RawMessage(`{"tabId":"t1"}`))
	if result.Status != 500 {
		t.Errorf("create error status = %d, want 500 (body %s)", result.Status, browserEmptyBodyText(t, result))
	}
	if strings.Contains(browserEmptyBodyText(t, result), "boom") {
		t.Errorf("create error leaks producer text: %s", browserEmptyBodyText(t, result))
	}

	// Invalid tabId → 400 with the contract decoder text, producer
	// never called.
	producer := &browserViewFakeProducer{}
	router = NewRouter(newFakeStore(), "test")
	router.WithBrowserViewCapabilities(BrowserViewOptions{Producer: producer})
	for _, body := range []string{`{}`, `{"tabId":""}`, `{"tabId":123}`, `not json`} {
		result := router.DispatchPeer(context.Background(), "POST", "/v1/browser/view/sessions", peer, json.RawMessage(body))
		if result.Status != 400 {
			t.Errorf("body %s: status %d, want 400", body, result.Status)
		}
	}
	if len(producer.creates) != 0 {
		t.Errorf("producer called %d times on invalid bodies, want 0", len(producer.creates))
	}
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser/view/sessions", peer, json.RawMessage(`{}`))
	browserEmptyExpect(t, result, 400, browserViewInvalidRequestText)

	// Producer answer failing the response decoder (stream path
	// naming a different session) → 500.
	router = NewRouter(newFakeStore(), "test")
	router.WithBrowserViewCapabilities(BrowserViewOptions{Producer: &browserViewFakeProducer{
		session: BrowserViewSession{ID: "s1", TabID: "t1", StreamPath: "/v1/browser/view/sessions/other/stream"},
	}})
	result = router.DispatchPeer(context.Background(), "POST", "/v1/browser/view/sessions", peer, json.RawMessage(`{"tabId":"t1"}`))
	if result.Status != 500 {
		t.Errorf("invalid producer answer status = %d, want 500", result.Status)
	}

	// Close of an unknown session → 404 not-found text; oversized
	// session id → 400.
	router = NewRouter(newFakeStore(), "test")
	router.WithBrowserViewCapabilities(BrowserViewOptions{Producer: &browserViewFakeProducer{closed: false}})
	result = router.DispatchPeer(context.Background(), "DELETE", "/v1/browser/view/sessions/gone", peer, nil)
	browserEmptyExpect(t, result, 404, browserViewSessionNotFoundText)
	result = router.DispatchPeer(context.Background(), "DELETE",
		"/v1/browser/view/sessions/"+strings.Repeat("a", 129), peer, nil)
	if result.Status != 400 {
		t.Errorf("oversized session id status = %d, want 400", result.Status)
	}

	// Close producer error → 500.
	router = NewRouter(newFakeStore(), "test")
	router.WithBrowserViewCapabilities(BrowserViewOptions{Producer: &browserViewFakeProducer{
		closeErr: errors.New("boom"),
	}})
	result = router.DispatchPeer(context.Background(), "DELETE", "/v1/browser/view/sessions/s1", peer, nil)
	if result.Status != 500 {
		t.Errorf("close error status = %d, want 500", result.Status)
	}
}
