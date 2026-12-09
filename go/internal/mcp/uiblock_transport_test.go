package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/mcp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/turns"
)

// Hermetic tests for the ui-block transport hold (lane
// uiblock_transport): no network (the one ServeHTTP case drives
// the handler with httptest recorders, in-process), no userData,
// no real keys. The consumers are the REAL turns A/B consumers
// wired onto the hold exactly as the coordinator lines in
// docs/lanes/uiblock_transport.md prescribe — this external test
// package is also the compile-time proof that
// *mcp.UiBlockTransportHold satisfies turns.UiBlockAnswerTransport
// / UiBlockExpireTransport and that the A adapter is a plain
// struct conversion (mcp cannot import turns: import cycle).

var _ turns.UiBlockAnswerTransport = (*mcp.UiBlockTransportHold)(nil)
var _ turns.UiBlockExpireTransport = (*mcp.UiBlockTransportHold)(nil)
var _ turns.UiBlockAnswerTransport = mcp.UiBlockTransportFanout{}
var _ turns.UiBlockExpireTransport = mcp.UiBlockTransportFanout{}

type uiblockTransportRecorder struct {
	mu       sync.Mutex
	surfaced []turns.UiBlockSurfaced
}

func (r *uiblockTransportRecorder) add(s turns.UiBlockSurfaced) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.surfaced = append(r.surfaced, s)
}

func (r *uiblockTransportRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.surfaced)
}

func uiblockTransportObserve(t *testing.T, p *turns.UiBlockProducer, toolCallID, name, argsJSON string) turns.UiBlockOutcome {
	t.Helper()
	var args map[string]any
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		t.Fatalf("decode args: %v", err)
	}
	return p.ObserveToolCall(context.Background(), "agent1", "thread1", "turn1", turns.ToolCallObservation{
		ToolCallID: toolCallID,
		Name:       name,
		RawInput:   args,
	})
}

func uiblockTransportWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

type uiblockTransportCall struct {
	value any
	err   error
}

func uiblockTransportCallAsync(tool mcp.Tool, ctx context.Context, args map[string]any) <-chan uiblockTransportCall {
	done := make(chan uiblockTransportCall, 1)
	go func() {
		value, err := tool.Call(ctx, args)
		done <- uiblockTransportCall{value: value, err: err}
	}()
	return done
}

func uiblockTransportAwait(t *testing.T, done <-chan uiblockTransportCall) uiblockTransportCall {
	t.Helper()
	select {
	case call := <-done:
		return call
	case <-time.After(2 * time.Second):
		t.Fatal("tool call did not return")
		return uiblockTransportCall{}
	}
}

const uiblockTransportConfirmPreviewArgs = `{"blockId":"send-card","block":{"type":"confirm","title":"Send this?","preview":"Hi Ann","fields":[{"label":"To","value":"ann@example.com"}],"actions":[{"id":"send","label":"Send"},{"id":"edit_preview","label":"Edit"},{"id":"cancel","label":"Cancel"}]}}`

func TestUiBlockTransportHoldAnswerExpireAndGuards(t *testing.T) {
	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})

	if err := hold.Register(""); !errors.Is(err, mcp.ErrUiBlockTransportInvalidID) {
		t.Fatalf("Register empty: %v", err)
	}
	if err := hold.Register("tc-1"); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if err := hold.Register("tc-1"); !errors.Is(err, mcp.ErrUiBlockTransportDuplicate) {
		t.Fatalf("Register duplicate: %v", err)
	}
	if _, err := hold.Wait(context.Background(), "tc-other"); !errors.Is(err, mcp.ErrUiBlockTransportUnknownPending) {
		t.Fatalf("Wait unknown: %v", err)
	}

	waitDone := make(chan struct {
		result mcp.UiBlockTransportResult
		err    error
	}, 1)
	go func() {
		result, err := hold.Wait(context.Background(), "tc-1")
		waitDone <- struct {
			result mcp.UiBlockTransportResult
			err    error
		}{result, err}
	}()
	uiblockTransportWaitFor(t, "pending tc-1", func() bool { return hold.Pending("tc-1") })

	preview := "edited draft"
	answers := map[string][]string{"action": {"Send"}}
	if err := hold.Answer(context.Background(), "tc-1", answers, &preview); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	answers["action"][0] = "MUTATED"
	preview = "MUTATED"

	select {
	case got := <-waitDone:
		if got.err != nil {
			t.Fatalf("Wait: %v", got.err)
		}
		if got.result.Answers["action"][0] != "Send" {
			t.Fatalf("settled answers must be a copy: %v", got.result.Answers)
		}
		if got.result.Preview == nil || *got.result.Preview != "edited draft" {
			t.Fatalf("settled preview must be a copy: %v", got.result.Preview)
		}
		if !got.result.Success || got.result.Expired {
			t.Fatalf("settled flags: %+v", got.result)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not return after Answer")
	}

	if err := hold.Answer(context.Background(), "tc-1", nil, nil); !errors.Is(err, mcp.ErrUiBlockTransportUnknownPending) {
		t.Fatalf("second Answer: %v", err)
	}
	if hold.Pending("tc-1") || hold.Len() != 0 {
		t.Fatalf("settled entry must be removed: pending=%v len=%d", hold.Pending("tc-1"), hold.Len())
	}

	// Expiry settles Expired (turn-end release).
	if err := hold.Register("tc-exp"); err != nil {
		t.Fatalf("Register exp: %v", err)
	}
	expDone := uiblockTransportCallAsync(mcp.Tool{Call: func(ctx context.Context, _ map[string]any) (any, error) {
		return hold.Wait(ctx, "tc-exp")
	}}, context.Background(), nil)
	uiblockTransportWaitFor(t, "pending tc-exp", func() bool { return hold.Pending("tc-exp") })
	if err := hold.Expire(context.Background(), "tc-exp"); err != nil {
		t.Fatalf("Expire: %v", err)
	}
	got := uiblockTransportAwait(t, expDone)
	if got.err != nil {
		t.Fatalf("Wait after Expire: %v", got.err)
	}
	result, ok := got.value.(mcp.UiBlockTransportResult)
	if !ok || !result.Expired || result.Success {
		t.Fatalf("expired result: %+v", got.value)
	}

	// A-facet delivery shape + unknown delivery.
	if err := hold.DeliverToolResult("tc-none", mcp.UiBlockToolResult{Success: true, Text: `{}`}); !errors.Is(err, mcp.ErrUiBlockTransportUnknownPending) {
		t.Fatalf("DeliverToolResult unknown: %v", err)
	}

	// Close settles live holds and refuses new ones.
	if err := hold.Register("tc-close"); err != nil {
		t.Fatalf("Register close: %v", err)
	}
	hold.Close()
	if !hold.Closed() {
		t.Fatal("Closed() = false after Close")
	}
	if err := hold.Register("tc-after"); !errors.Is(err, mcp.ErrUiBlockTransportClosed) {
		t.Fatalf("Register after Close: %v", err)
	}
	if _, err := hold.Wait(context.Background(), "tc-close"); !errors.Is(err, mcp.ErrUiBlockTransportClosed) {
		t.Fatalf("Wait settled by Close: %v", err)
	}
	hold.Close() // idempotent
}

func TestUiBlockTransportToolWithConsumerBPreviewEditAndExpire(t *testing.T) {
	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	rec := &uiblockTransportRecorder{}
	now := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	consumerB := turns.NewUiBlockAnswerConsumer(turns.UiBlockAnswerConsumerOptions{
		Transport: hold,
		Now:       func() time.Time { return now },
	})
	producer := turns.NewUiBlockProducer(turns.UiBlockProducerOptions{
		Sink: func(s turns.UiBlockSurfaced) {
			rec.add(s)
			consumerB.Observe(s)
		},
		NewID: func() string { return "block-fixed" },
	})

	surfaced := make(chan struct{})
	var surfacedOnce sync.Once
	tool := hold.Tool(mcp.UiBlockTransportToolDef{
		Name: "ask_ui",
		RequestID: func(_ context.Context, _ map[string]any) string {
			return "tc-1"
		},
		Surface: func(ctx context.Context, requestID string, args map[string]any) error {
			out := producer.ObserveToolCall(ctx, "agent1", "thread1", "turn1", turns.ToolCallObservation{
				ToolCallID: requestID,
				Name:       "ask_ui",
				RawInput:   args,
			})
			if out.Block == nil {
				return errors.New("producer refused: " + out.Refusal)
			}
			surfacedOnce.Do(func() { close(surfaced) })
			return nil
		},
	})

	var args map[string]any
	if err := json.Unmarshal([]byte(uiblockTransportConfirmPreviewArgs), &args); err != nil {
		t.Fatal(err)
	}
	done := uiblockTransportCallAsync(tool, context.Background(), args)
	<-surfaced
	if rec.count() != 1 {
		t.Fatalf("producer must surface exactly one card, got %d", rec.count())
	}
	if _, ok := consumerB.Pending("tc-1"); !ok {
		t.Fatal("consumer B must register the surfaced card")
	}

	result, err := consumerB.Answer(context.Background(), turns.UiBlockBAnswerRequest{
		RequestID: "tc-1", PeerID: "phone-1", PeerName: "Deivi", Privileged: true,
		Answers: map[string][]string{"action": {"Send"}, "_preview": {"Hi Ann — edited"}},
	})
	if err != nil {
		t.Fatalf("consumer B Answer: %v", err)
	}
	if result.Preview == nil || *result.Preview != "Hi Ann — edited" {
		t.Fatalf("consumer must split the preview edit: %+v", result)
	}

	call := uiblockTransportAwait(t, done)
	if call.err != nil {
		t.Fatalf("tool call: %v", call.err)
	}
	value, ok := call.value.(map[string]any)
	if !ok {
		t.Fatalf("tool value type %T, want map", call.value)
	}
	if value["requestId"] != "tc-1" || value["preview"] != "Hi Ann — edited" {
		t.Fatalf("tool value: %v", value)
	}
	encoded, _ := json.Marshal(value)
	if strings.Contains(string(encoded), "_preview") {
		t.Fatalf("tool value must not carry the _preview key: %s", encoded)
	}

	// Expiry through the same consumer releases a second held call.
	if out := uiblockTransportObserve(t, producer, "tc-exp", "ask_ui", uiblockTransportConfirmPreviewArgs); out.Block == nil {
		t.Fatalf("producer refused exp card: %q", out.Refusal)
	}
	waitDone := make(chan uiblockTransportCall, 1)
	go func() {
		v, err := hold.Call(context.Background(), "tc-exp")
		waitDone <- uiblockTransportCall{value: v, err: err}
	}()
	uiblockTransportWaitFor(t, "pending tc-exp", func() bool { return hold.Pending("tc-exp") })
	if _, err := consumerB.Expire(context.Background(), "tc-exp"); err != nil {
		t.Fatalf("consumer B Expire: %v", err)
	}
	expCall := uiblockTransportAwait(t, waitDone)
	if expCall.err != nil {
		t.Fatalf("expired wait: %v", expCall.err)
	}
	if result, ok := expCall.value.(mcp.UiBlockTransportResult); !ok || !result.Expired {
		t.Fatalf("expired wait result: %+v", expCall.value)
	}
}

func TestUiBlockTransportToolViaConsumerALocation(t *testing.T) {
	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	// The coordinator's one-line adapter, verbatim: the field-
	// identical struct conversion is the whole bridge between
	// turns.UiBlockAResponder and this package.
	responder := turns.UiBlockAResponderFunc(func(requestID string, result turns.UiBlockAToolResult) {
		_ = hold.DeliverToolResult(requestID, mcp.UiBlockToolResult(result))
	})
	consumerA := turns.NewUiBlockAFacetConsumer(turns.UiBlockAFacetConsumerOptions{
		Responder:   responder,
		DetachAfter: -1, // no detach timer in tests
	})
	producer := turns.NewUiBlockProducer(turns.UiBlockProducerOptions{
		Sink:  consumerA.Sink(),
		NewID: func() string { return "block-loc" },
	})

	surfaced := make(chan struct{})
	var surfacedOnce sync.Once
	tool := hold.Tool(mcp.UiBlockTransportToolDef{
		Name: "request_location",
		RequestID: func(_ context.Context, _ map[string]any) string {
			return "tc-loc"
		},
		Surface: func(ctx context.Context, requestID string, args map[string]any) error {
			out := producer.ObserveToolCall(ctx, "agent1", "thread1", "turn1", turns.ToolCallObservation{
				ToolCallID: requestID,
				Name:       "request_location",
				RawInput:   args,
			})
			if out.Block == nil {
				return errors.New("producer refused: " + out.Refusal)
			}
			surfacedOnce.Do(func() { close(surfaced) })
			return nil
		},
	})

	done := uiblockTransportCallAsync(tool, context.Background(), map[string]any{"reason": "Weather near you?"})
	<-surfaced
	if _, ok := consumerA.Pending("tc-loc"); !ok {
		t.Fatal("consumer A must register the location pending")
	}

	encoded := teamapi.EncodeSharedLocationAnswer(teamapi.SharedLocation{
		Latitude: -23.55, Longitude: -46.63, CapturedAt: "2026-01-01T09:59:00.000Z",
	})
	resolved, err := consumerA.RespondAnswers(context.Background(), "tc-loc",
		map[string][]string{"location": {encoded}}, turns.UiBlockAResponderInfo{})
	if err != nil {
		t.Fatalf("consumer A RespondAnswers: %v", err)
	}
	if !resolved.Delivered {
		t.Fatalf("A consumer must report delivery through the hold: %+v", resolved)
	}

	call := uiblockTransportAwait(t, done)
	if call.err != nil {
		t.Fatalf("tool call: %v", call.err)
	}
	raw, ok := call.value.(json.RawMessage)
	if !ok {
		t.Fatalf("A text must ride verbatim as RawMessage, got %T", call.value)
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("tool payload: %v (%s)", err, raw)
	}
	if payload["status"] != "shared" || payload["latitude"] != -23.55 || payload["longitude"] != -46.63 {
		t.Fatalf("tool payload: %v", payload)
	}
}

func TestUiBlockTransportTimeoutAndCancel(t *testing.T) {
	// Hold timeout.
	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{Timeout: 25 * time.Millisecond})
	tool := hold.Tool(mcp.UiBlockTransportToolDef{
		Name:      "ask_ui",
		RequestID: func(_ context.Context, _ map[string]any) string { return "tc-timeout" },
	})
	_, err := tool.Call(context.Background(), map[string]any{})
	if !errors.Is(err, mcp.ErrUiBlockTransportTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v, want Timeout+DeadlineExceeded", err)
	}
	if hold.Len() != 0 {
		t.Fatalf("timed-out entry must settle and be removed, len=%d", hold.Len())
	}
	if err := hold.Answer(context.Background(), "tc-timeout", nil, nil); !errors.Is(err, mcp.ErrUiBlockTransportUnknownPending) {
		t.Fatalf("late Answer after timeout: %v", err)
	}

	// Caller cancellation.
	hold2 := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	surfaced := make(chan struct{})
	var once sync.Once
	tool2 := hold2.Tool(mcp.UiBlockTransportToolDef{
		Name:      "ask_ui",
		RequestID: func(_ context.Context, _ map[string]any) string { return "tc-cancel" },
		Surface: func(_ context.Context, _ string, _ map[string]any) error {
			once.Do(func() { close(surfaced) })
			return nil
		},
	})
	done := uiblockTransportCallAsync(tool2, ctx, map[string]any{})
	<-surfaced
	cancel()
	call := uiblockTransportAwait(t, done)
	if !errors.Is(call.err, mcp.ErrUiBlockTransportCancelled) || !errors.Is(call.err, context.Canceled) {
		t.Fatalf("cancel err = %v, want Cancelled+Canceled", call.err)
	}

	// CancelAll settles every live hold.
	hold3 := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	for _, id := range []string{"a", "b"} {
		if err := hold3.Register(id); err != nil {
			t.Fatal(err)
		}
	}
	if n := hold3.CancelAll(nil); n != 2 || hold3.Len() != 0 {
		t.Fatalf("CancelAll n=%d len=%d, want 2/0", n, hold3.Len())
	}
	if _, err := hold3.Wait(context.Background(), "a"); !errors.Is(err, mcp.ErrUiBlockTransportUnknownPending) {
		t.Fatalf("Wait after CancelAll: %v", err)
	}
}

func TestUiBlockTransportStatusMappingWithRealConsumerErrors(t *testing.T) {
	mapping := mcp.UiBlockStatusMapping{
		Conflict: []error{
			turns.ErrUiBlockBNotPending,
			turns.ErrUiBlockBClaimed,
			turns.ErrUiBlockAUnknownPending,
			turns.ErrUiBlockABusy,
		},
		Invalid: []error{
			turns.ErrUiBlockBInvalidAnswer,
			turns.ErrUiBlockAInvalidAnswer,
		},
		Forbidden: []error{
			turns.ErrUiBlockBForbidden,
			turns.ErrUiBlockANotPrivileged,
		},
	}

	// Transport's own sentinels map without any registration.
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"nil", nil, http.StatusNoContent},
		{"unknown", mcp.ErrUiBlockTransportUnknownPending, http.StatusConflict},
		{"duplicate", mcp.ErrUiBlockTransportDuplicate, http.StatusConflict},
		{"timeout", mcp.ErrUiBlockTransportTimeout, http.StatusConflict},
		{"cancelled", mcp.ErrUiBlockTransportCancelled, http.StatusConflict},
		{"closed", mcp.ErrUiBlockTransportClosed, http.StatusConflict},
		{"invalid id", mcp.ErrUiBlockTransportInvalidID, http.StatusBadRequest},
		{"unmapped", errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		if got := mapping.Status(tc.err); got != tc.want {
			t.Errorf("%s: Status = %d, want %d", tc.name, got, tc.want)
		}
	}
	wrapped := mapping.Wrap(mcp.ErrUiBlockTransportUnknownPending)
	var typed *mcp.UiBlockTransportError
	if !errors.As(wrapped, &typed) || typed.Status != http.StatusConflict || !errors.Is(wrapped, mcp.ErrUiBlockTransportUnknownPending) {
		t.Fatalf("Wrap: %#v", wrapped)
	}

	// Real consumer B errors through the real consumer.
	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	consumerB := turns.NewUiBlockAnswerConsumer(turns.UiBlockAnswerConsumerOptions{Transport: hold})
	producer := turns.NewUiBlockProducer(turns.UiBlockProducerOptions{
		Sink:  consumerB.Sink(),
		NewID: func() string { return "block-map" },
	})

	// 409: unknown request.
	_, err := consumerB.Answer(context.Background(), turns.UiBlockBAnswerRequest{RequestID: "nope"})
	if !errors.Is(err, turns.ErrUiBlockBNotPending) {
		t.Fatalf("unknown answer err = %v, want NotPending", err)
	}
	if got := mapping.Status(err); got != http.StatusConflict {
		t.Fatalf("unknown answer status = %d, want 409", got)
	}

	// 400: invalid option label; card stays pending.
	if out := uiblockTransportObserve(t, producer, "tc-1", "ask_ui", uiblockTransportConfirmPreviewArgs); out.Block == nil {
		t.Fatalf("producer refused: %q", out.Refusal)
	}
	_, err = consumerB.Answer(context.Background(), turns.UiBlockBAnswerRequest{
		RequestID: "tc-1", Answers: map[string][]string{"action": {"Bogus"}},
	})
	if !errors.Is(err, turns.ErrUiBlockBInvalidAnswer) {
		t.Fatalf("invalid answer err = %v, want InvalidAnswer", err)
	}
	if got := mapping.Status(err); got != http.StatusBadRequest {
		t.Fatalf("invalid answer status = %d, want 400", got)
	}
	if _, ok := consumerB.Pending("tc-1"); !ok {
		t.Fatal("invalid answer must keep the card pending")
	}

	// 403: unprivileged answer to a danger confirm's primary action.
	danger := `{"blockId":"danger-card","block":{"type":"confirm","title":"Delete it?","danger":true,"actions":[{"id":"delete","label":"Delete","style":"primary"},{"id":"cancel","label":"Cancel"}]}}`
	if out := uiblockTransportObserve(t, producer, "tc-danger", "ask_ui", danger); out.Block == nil {
		t.Fatalf("producer refused danger card: %q", out.Refusal)
	}
	_, err = consumerB.Answer(context.Background(), turns.UiBlockBAnswerRequest{
		RequestID: "tc-danger", Answers: map[string][]string{"action": {"Delete"}},
	})
	if !errors.Is(err, turns.ErrUiBlockBForbidden) {
		t.Fatalf("forbidden answer err = %v, want Forbidden", err)
	}
	if got := mapping.Status(err); got != http.StatusForbidden {
		t.Fatalf("forbidden answer status = %d, want 403", got)
	}

	// 409: second answer after the first resolved (claimed).
	if err := hold.Register("tc-1"); err != nil {
		t.Fatal(err)
	}
	waitDone := make(chan error, 1)
	go func() {
		_, err := hold.Wait(context.Background(), "tc-1")
		waitDone <- err
	}()
	uiblockTransportWaitFor(t, "pending tc-1", func() bool { return hold.Pending("tc-1") })
	if _, err := consumerB.Answer(context.Background(), turns.UiBlockBAnswerRequest{
		RequestID: "tc-1", Privileged: true, Answers: map[string][]string{"action": {"Send"}},
	}); err != nil {
		t.Fatalf("first valid answer: %v", err)
	}
	if err := <-waitDone; err != nil {
		t.Fatalf("hold wait: %v", err)
	}
	_, err = consumerB.Answer(context.Background(), turns.UiBlockBAnswerRequest{
		RequestID: "tc-1", Privileged: true, Answers: map[string][]string{"action": {"Send"}},
	})
	if !errors.Is(err, turns.ErrUiBlockBClaimed) {
		t.Fatalf("second answer err = %v, want Claimed", err)
	}
	if got := mapping.Status(err); got != http.StatusConflict {
		t.Fatalf("second answer status = %d, want 409", got)
	}
}

func TestUiBlockTransportFanout(t *testing.T) {
	holdA := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	holdB := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	fanout := mcp.UiBlockTransportFanout{Transports: []mcp.UiBlockAnswerTransport{holdA, holdB}}

	if err := fanout.Answer(context.Background(), "nowhere", nil, nil); !errors.Is(err, mcp.ErrUiBlockTransportUnknownPending) {
		t.Fatalf("fanout empty err = %v", err)
	}
	if err := (mcp.UiBlockTransportFanout{}).Answer(context.Background(), "nowhere", nil, nil); !errors.Is(err, mcp.ErrUiBlockTransportUnknownPending) {
		t.Fatalf("fanout no transports err = %v", err)
	}

	if err := holdB.Register("tc-fan"); err != nil {
		t.Fatal(err)
	}
	done := make(chan uiblockTransportCall, 1)
	go func() {
		v, err := holdB.Wait(context.Background(), "tc-fan")
		done <- uiblockTransportCall{value: v, err: err}
	}()
	uiblockTransportWaitFor(t, "pending tc-fan", func() bool { return holdB.Pending("tc-fan") })
	if err := fanout.Answer(context.Background(), "tc-fan", map[string][]string{"action": {"Send"}}, nil); err != nil {
		t.Fatalf("fanout Answer: %v", err)
	}
	call := uiblockTransportAwait(t, done)
	if call.err != nil {
		t.Fatalf("fanout wait: %v", call.err)
	}

	// Expire falls back to the empty answer for transports
	// without an expire seam, and uses Expire where present.
	plain := &uiblockTransportFakeTransport{}
	fanout2 := mcp.UiBlockTransportFanout{Transports: []mcp.UiBlockAnswerTransport{plain}}
	if err := fanout2.Expire(context.Background(), "tc-plain"); err != nil {
		t.Fatalf("fanout expire fallback: %v", err)
	}
	if len(plain.answers) != 1 || len(plain.answers[0]) != 0 {
		t.Fatalf("fallback must deliver the empty skip map: %v", plain.answers)
	}
}

type uiblockTransportFakeTransport struct {
	answers []map[string][]string
}

func (f *uiblockTransportFakeTransport) Answer(_ context.Context, _ string, answers map[string][]string, _ *string) error {
	f.answers = append(f.answers, answers)
	return nil
}

type uiblockTransportFakeAnnouncer struct {
	mu    sync.Mutex
	names []string
	calls int
}

func (f *uiblockTransportFakeAnnouncer) AnnounceUiBlockCapabilities(names []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.names = append([]string(nil), names...)
}

func TestUiBlockTransportCapabilitiesGate(t *testing.T) {
	// Drift pin: this package restates the capability strings
	// (import cycle); they must equal teamapi's consts.
	pairs := []struct{ got, want string }{
		{mcp.UiBlockVaultCapability, teamapi.UiBlockVaultCapability},
		{mcp.UiBlockHealthCapability, teamapi.UiBlockHealthCapability},
		{mcp.UiBlockLocationCapability, teamapi.UiBlockLocationCapability},
		{mcp.UiBlockAutoAnswerCapability, teamapi.UiBlockAutoAnswerCapability},
		{mcp.UiBlockPreviewEditCapability, teamapi.UiBlockPreviewEditCapability},
	}
	for _, pair := range pairs {
		if pair.got != pair.want {
			t.Fatalf("capability drift: mcp %q != teamapi %q", pair.got, pair.want)
		}
	}

	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	cases := []struct {
		name      string
		announcer mcp.UiBlockCapabilityAnnouncer
		hold      *mcp.UiBlockTransportHold
		wiring    mcp.UiBlockTransportWiring
		want      []string
	}{
		{"nil announcer", nil, hold, mcp.UiBlockTransportWiring{ConsumerA: true, ConsumerB: true}, nil},
		{"nil hold", &uiblockTransportFakeAnnouncer{}, nil, mcp.UiBlockTransportWiring{ConsumerA: true, ConsumerB: true}, nil},
		{"no consumers", &uiblockTransportFakeAnnouncer{}, hold, mcp.UiBlockTransportWiring{}, nil},
		{"A only", &uiblockTransportFakeAnnouncer{}, hold, mcp.UiBlockTransportWiring{ConsumerA: true},
			[]string{"ui-block-vault-v1", "ui-block-health-v1", "ui-block-location-v1"}},
		{"B only", &uiblockTransportFakeAnnouncer{}, hold, mcp.UiBlockTransportWiring{ConsumerB: true},
			[]string{"ui-block-auto-answer-v1", "ui-block-preview-edit-v1"}},
		{"A and B", &uiblockTransportFakeAnnouncer{}, hold, mcp.UiBlockTransportWiring{ConsumerA: true, ConsumerB: true},
			[]string{"ui-block-vault-v1", "ui-block-health-v1", "ui-block-location-v1", "ui-block-auto-answer-v1", "ui-block-preview-edit-v1"}},
	}
	for _, tc := range cases {
		got := mcp.WithUiBlockCapabilities(tc.announcer, tc.hold, tc.wiring)
		if strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: announced %v, want %v", tc.name, got, tc.want)
			continue
		}
		if fake, ok := tc.announcer.(*uiblockTransportFakeAnnouncer); ok {
			wantCalls := 0
			if len(tc.want) > 0 {
				wantCalls = 1
			}
			if fake.calls != wantCalls {
				t.Errorf("%s: announcer calls = %d, want %d", tc.name, fake.calls, wantCalls)
			}
		}
	}

	closed := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	closed.Close()
	fake := &uiblockTransportFakeAnnouncer{}
	if got := mcp.WithUiBlockCapabilities(fake, closed, mcp.UiBlockTransportWiring{ConsumerA: true, ConsumerB: true}); got != nil || fake.calls != 0 {
		t.Fatalf("closed hold must announce nothing: %v calls=%d", got, fake.calls)
	}

	all := mcp.UiBlockFacetCapabilities()
	all[0] = "mutated"
	if again := mcp.UiBlockFacetCapabilities(); again[0] != "ui-block-vault-v1" {
		t.Fatalf("UiBlockFacetCapabilities must return a copy: %v", again)
	}
}

func TestUiBlockTransportBridgeServeHTTP(t *testing.T) {
	hold := mcp.NewUiBlockTransportHold(mcp.UiBlockTransportHoldOptions{})
	surfaced := make(chan struct{})
	var once sync.Once
	tool := hold.Tool(mcp.UiBlockTransportToolDef{
		Name:        "ask_ui",
		Description: "Ask the user.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		RequestID:   func(_ context.Context, _ map[string]any) string { return "tc-http" },
		Surface: func(_ context.Context, _ string, _ map[string]any) error {
			once.Do(func() { close(surfaced) })
			return nil
		},
	})
	server := mcp.New("openbot", "test", []mcp.Tool{tool}, nil)
	defer server.Close()
	if err := server.Listen(); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	servers := server.Servers()
	if len(servers) != 1 || len(servers[0].Headers) != 1 {
		t.Fatalf("Servers: %+v", servers)
	}
	token := servers[0].Headers[0].Value

	body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"ask_ui","arguments":{"title":"Ship it?"}}}`
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	req.Header.Set("Authorization", token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	served := make(chan struct{})
	go func() {
		server.ServeHTTP(rec, req)
		close(served)
	}()
	<-surfaced
	if err := hold.Answer(context.Background(), "tc-http", map[string][]string{"action": {"Send"}}, nil); err != nil {
		t.Fatalf("Answer: %v", err)
	}
	select {
	case <-served:
	case <-time.After(2 * time.Second):
		t.Fatal("ServeHTTP did not return")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var rpc struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rpc); err != nil {
		t.Fatalf("decode rpc: %v (%s)", err, rec.Body.String())
	}
	if rpc.Result.IsError || len(rpc.Result.Content) != 1 {
		t.Fatalf("rpc result: %+v", rpc.Result)
	}
	var text struct {
		RequestID string              `json:"requestId"`
		Answers   map[string][]string `json:"answers"`
	}
	if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &text); err != nil {
		t.Fatalf("decode tool text: %v (%s)", err, rpc.Result.Content[0].Text)
	}
	if text.RequestID != "tc-http" || text.Answers["action"][0] != "Send" {
		t.Fatalf("tool text: %s", rpc.Result.Content[0].Text)
	}
}
