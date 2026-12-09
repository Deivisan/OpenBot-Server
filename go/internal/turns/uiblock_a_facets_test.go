package turns

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// Hermetic tests for the ui-block facet answer consumers (lane
// uiblock_a): fake tool-call observations through the real
// producer, a fake producer for the ACP seam, a real vault in
// t.TempDir(), manual timers (no sleeps), zero network/keys.

// --- fakes ---------------------------------------------------------------

type uiBlockAFakeTimers struct {
	callbacks []func()
	stopped   []bool
}

func (t *uiBlockAFakeTimers) afterFunc(_ time.Duration, f func()) func() bool {
	index := len(t.callbacks)
	t.callbacks = append(t.callbacks, f)
	t.stopped = append(t.stopped, false)
	return func() bool {
		if t.stopped[index] {
			return false
		}
		t.stopped[index] = true
		return true
	}
}

func (t *uiBlockAFakeTimers) fire(index int) {
	if index >= 0 && index < len(t.callbacks) && !t.stopped[index] {
		t.callbacks[index]()
	}
}

func (t *uiBlockAFakeTimers) count() int { return len(t.callbacks) }

type uiBlockAFakeResponder struct {
	calls []struct {
		requestID string
		result    UiBlockAToolResult
	}
}

func (r *uiBlockAFakeResponder) RespondTool(requestID string, result UiBlockAToolResult) {
	r.calls = append(r.calls, struct {
		requestID string
		result    UiBlockAToolResult
	}{requestID: requestID, result: result})
}

type uiBlockAFakeSaver struct {
	calls []UiBlockAVaultEntered
	err   error
	saved teamapi.UiVaultSavedItem
}

func (s *uiBlockAFakeSaver) AddEntered(_ context.Context, _ string, item UiBlockAVaultEntered) (teamapi.UiVaultSavedItem, error) {
	s.calls = append(s.calls, item)
	if s.err != nil {
		return teamapi.UiVaultSavedItem{}, s.err
	}
	if s.saved.ID != "" {
		return s.saved, nil
	}
	return teamapi.UiVaultSavedItem{ID: "fake-id", Name: "Fake item"}, nil
}

type uiBlockAFixture struct {
	consumer  *UiBlockAFacetConsumer
	producer  *UiBlockProducer
	responder *uiBlockAFakeResponder
	timers    *uiBlockAFakeTimers
	resolved  []UiBlockAResolved
	next      []UiBlockSurfaced
}

func newUiBlockAFixture(t *testing.T, saver UiBlockAVaultSaver) *uiBlockAFixture {
	t.Helper()
	f := &uiBlockAFixture{
		responder: &uiBlockAFakeResponder{},
		timers:    &uiBlockAFakeTimers{},
	}
	f.consumer = NewUiBlockAFacetConsumer(UiBlockAFacetConsumerOptions{
		Responder:            f.responder,
		VaultSaver:           saver,
		DetachHealthLocation: true,
		Now: func() time.Time {
			return time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
		},
		AfterFunc: f.timers.afterFunc,
		Next: func(s UiBlockSurfaced) {
			f.next = append(f.next, s)
		},
		OnResolved: func(r UiBlockAResolved) {
			f.resolved = append(f.resolved, r)
		},
	})
	seq := 0
	f.producer = NewUiBlockProducer(UiBlockProducerOptions{
		Sink: f.consumer.Sink(),
		Now: func() time.Time {
			return time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
		},
		NewID: func() string {
			seq++
			return "block-a-" + string(rune('a'+seq-1))
		},
		VaultReady: func() bool { return true },
	})
	f.consumer.opts.Producer = f.producer
	return f
}

func (f *uiBlockAFixture) observe(name, argsJSON, toolCallID string) UiBlockOutcome {
	var decoded any
	if err := json.Unmarshal([]byte(argsJSON), &decoded); err != nil {
		panic(err)
	}
	obs := uiBlockObs(name, decoded)
	obs.ToolCallID = toolCallID
	return f.producer.ObserveToolCall(context.Background(), "agent1", "thread1", "turn1", obs)
}

func uiBlockAToolResultValue(t *testing.T, result UiBlockAToolResult) map[string]any {
	t.Helper()
	var decoded map[string]any
	if err := json.Unmarshal([]byte(result.Text), &decoded); err != nil {
		t.Fatalf("tool result not JSON: %v (%q)", err, result.Text)
	}
	return decoded
}

func uiBlockAResolvedJSON(t *testing.T, block teamapi.ConversationUiBlock) string {
	t.Helper()
	encoded, err := json.Marshal(block)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// uiBlockAProjectWithClaim mirrors the teamapi read attach for one
// message: base projection, then one facet re-attach by claim.
func uiBlockAProjectWithClaim(t *testing.T, messageID string, block teamapi.ConversationUiBlock, facet string) map[string]any {
	t.Helper()
	source := map[string]any{"messages": []any{
		map[string]any{"id": messageID, "uiBlock": uiBlockADecodeJSON(t, uiBlockAResolvedJSON(t, block))},
	}}
	projected := map[string]any{"messages": []any{
		map[string]any{"id": messageID},
	}}
	out, err := teamapi.WithConversationUiBlocks(projected, source)
	if err != nil {
		t.Fatalf("base projection: %v", err)
	}
	switch facet {
	case "vault":
		teamapi.AddUiBlockVaultRequests(out, source)
	case "health":
		teamapi.AddUiBlockHealthRequests(out, source)
	case "location":
		teamapi.AddUiBlockLocationRequests(out, source)
	}
	record := out.(map[string]any)
	messages := record["messages"].([]any)
	return messages[0].(map[string]any)["uiBlock"].(map[string]any)
}

func uiBlockADecodeJSON(t *testing.T, text string) any {
	t.Helper()
	var decoded any
	if err := json.Unmarshal([]byte(text), &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

// --- location --------------------------------------------------------------

func TestUiBlockAFacetLocationSharedAndClaim(t *testing.T) {
	f := newUiBlockAFixture(t, nil)
	out := f.observe("request_location", `{"reason":"Weather near you?"}`, "tc-loc")
	if out.Block == nil || !out.Block.Location {
		t.Fatalf("producer outcome: %+v", out)
	}
	if len(f.next) != 1 {
		t.Fatalf("Next sink must still see the block: %d", len(f.next))
	}
	view, ok := f.consumer.Pending("tc-loc")
	if !ok || view.Facet != UiBlockAFacetLocation || view.BlockID != out.Block.BlockID {
		t.Fatalf("pending view: %+v ok=%v", view, ok)
	}
	if view.MessageID != "question-prompt:turn1:tc-loc" {
		t.Fatalf("message id: %s", view.MessageID)
	}
	encoded := teamapi.EncodeSharedLocationAnswer(teamapi.SharedLocation{
		Latitude: -23.55, Longitude: -46.63, CapturedAt: "2026-01-01T09:59:00.000Z",
	})
	resolved, err := f.consumer.RespondAnswers(context.Background(), "tc-loc",
		map[string][]string{"location": {encoded}}, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Status != teamapi.UiBlockStatusAnswered || !resolved.Delivered {
		t.Fatalf("resolved: %+v", resolved)
	}
	value := uiBlockAToolResultValue(t, resolved.ToolResult)
	if value["status"] != "shared" || value["latitude"] != -23.55 || value["longitude"] != -46.63 {
		t.Fatalf("tool result: %v", value)
	}
	if next, _ := value["next"].(string); !strings.Contains(next, "Use it only for this request") {
		t.Fatalf("next note: %v", value["next"])
	}
	if len(f.responder.calls) != 1 || f.responder.calls[0].requestID != "tc-loc" {
		t.Fatalf("responder calls: %+v", f.responder.calls)
	}
	// Secret hygiene: the stored-read normalize strips the secret
	// location value from the persisted response.
	if resolved.Block.State.Response != nil {
		if _, present := resolved.Block.State.Response.Values["location"]; present {
			t.Fatalf("secret location answer leaked into resolved block: %+v", resolved.Block.State.Response)
		}
	}
	if resolved.Block.State.Outcome == nil || *resolved.Block.State.Outcome != "Location shared" {
		t.Fatalf("outcome: %+v", resolved.Block.State.Outcome)
	}
	if strings.Contains(uiBlockAResolvedJSON(t, resolved.Block), "-23.55") {
		t.Fatal("coordinates leaked into persisted block")
	}
	// Claim: base strips location; claimed facet re-attaches it.
	base := uiBlockAProjectWithClaim(t, view.MessageID, resolved.Block, "")
	if _, present := base["location"]; present {
		t.Fatalf("base projection must strip location: %v", base)
	}
	claimed := uiBlockAProjectWithClaim(t, view.MessageID, resolved.Block, "location")
	if claimed["location"] != true {
		t.Fatalf("claimed projection must carry location:true: %v", claimed)
	}
	if f.consumer.Len() != 0 {
		t.Fatalf("pending must be consumed: %d", f.consumer.Len())
	}
}

func TestUiBlockAFacetLocationPlaceDeclinedAndInvalidKey(t *testing.T) {
	// Free-text place: shared + place.
	f := newUiBlockAFixture(t, nil)
	f.observe("request_location", `{"reason":"Where?"}`, "tc-place")
	resolved, err := f.consumer.RespondAnswers(context.Background(), "tc-place",
		map[string][]string{"location": {"Lisbon, Portugal"}}, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	value := uiBlockAToolResultValue(t, resolved.ToolResult)
	if value["status"] != "shared" || value["place"] != "Lisbon, Portugal" {
		t.Fatalf("place result: %v", value)
	}
	// Empty answer: declined, state closed (no response).
	f2 := newUiBlockAFixture(t, nil)
	f2.observe("request_location", `{"reason":"Where?"}`, "tc-empty")
	resolved2, err := f2.consumer.RespondAnswers(context.Background(), "tc-empty",
		map[string][]string{}, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	value2 := uiBlockAToolResultValue(t, resolved2.ToolResult)
	if value2["status"] != "declined" {
		t.Fatalf("declined result: %v", value2)
	}
	if resolved2.Status != teamapi.UiBlockStatusClosed {
		t.Fatalf("empty answer must close without response: %+v", resolved2)
	}
	// Unknown answer key: invalid (Bun promptAnswerMismatch), pending kept.
	f3 := newUiBlockAFixture(t, nil)
	f3.observe("request_location", `{"reason":"Where?"}`, "tc-bad")
	if _, err := f3.consumer.RespondAnswers(context.Background(), "tc-bad",
		map[string][]string{"bogus": {"x"}}, UiBlockAResponderInfo{}); !errors.Is(err, ErrUiBlockAInvalidAnswer) {
		t.Fatalf("bogus key err: %v", err)
	}
	if _, ok := f3.consumer.Pending("tc-bad"); !ok {
		t.Fatal("invalid answer must keep the pending")
	}
	// Stray _preview on a non-editable form: invalid edit split.
	if _, err := f3.consumer.RespondAnswers(context.Background(), "tc-bad",
		map[string][]string{"_preview": {"x"}}, UiBlockAResponderInfo{}); !errors.Is(err, ErrUiBlockAInvalidAnswer) {
		t.Fatalf("stray preview err: %v", err)
	}
}

// --- vault -----------------------------------------------------------------

func TestUiBlockAFacetVaultRespondAndSaveRealVault(t *testing.T) {
	dir := t.TempDir()
	v, err := vault.New(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := newUiBlockAFixture(t, NewVaultUiBlockASaver(v))
	out := f.observe("request_vault_item",
		`{"kind":"card","title":"Card for the flight","label":"Work card","nameOnCard":"Ann Example","expMonth":3,"expYear":2031}`,
		"tc-card")
	if out.Block == nil || out.Block.Vault == nil {
		t.Fatalf("producer outcome: %+v", out)
	}
	view, _ := f.consumer.Pending("tc-card")
	resolved, err := f.consumer.RespondAnswers(context.Background(), "tc-card", map[string][]string{
		"label":        {"Work card"},
		"nameOnCard":   {"Ann Example"},
		"number":       {"4111 1111 1111 1111"},
		"expiry":       {"03/31"},
		"securityCode": {"123"},
	}, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	value := uiBlockAToolResultValue(t, resolved.ToolResult)
	if value["status"] != "saved" || value["name"] != "Work card" || value["kind"] != "card" {
		t.Fatalf("vault tool result: %v", value)
	}
	state := v.State()
	if len(state.Items) != 1 || state.Items[0].Kind != vault.KindCard || state.Items[0].Label != "Work card" {
		t.Fatalf("vault state: %+v", state.Items)
	}
	if value["id"] != state.Items[0].ID {
		t.Fatalf("tool result id %v must match saved item %s", value["id"], state.Items[0].ID)
	}
	if resolved.Saved == nil || resolved.Saved.ID != state.Items[0].ID ||
		resolved.Saved.Brand == nil || *resolved.Saved.Brand != "visa" ||
		resolved.Saved.Last4 == nil || *resolved.Saved.Last4 != "1111" {
		t.Fatalf("saved stamp: %+v", resolved.Saved)
	}
	if resolved.Block.Vault == nil || resolved.Block.Vault.Saved == nil ||
		resolved.Block.Vault.Saved.ID != state.Items[0].ID {
		t.Fatalf("resolved vault facet: %+v", resolved.Block.Vault)
	}
	if resolved.Block.State.Status != teamapi.UiBlockStatusAnswered {
		t.Fatalf("state: %+v", resolved.Block.State)
	}
	if resolved.Block.State.Outcome == nil || *resolved.Block.State.Outcome != "Saved to Vault: Work card" {
		t.Fatalf("outcome: %+v", resolved.Block.State.Outcome)
	}
	encoded := uiBlockAResolvedJSON(t, resolved.Block)
	if strings.Contains(encoded, "4111") || strings.Contains(encoded, `"123"`) {
		t.Fatal("card secrets leaked into the resolved block")
	}
	// Claim: base strips vault; claimed facet carries vault.saved.
	base := uiBlockAProjectWithClaim(t, view.MessageID, resolved.Block, "")
	if _, present := base["vault"]; present {
		t.Fatalf("base must strip vault: %v", base)
	}
	claimed := uiBlockAProjectWithClaim(t, view.MessageID, resolved.Block, "vault")
	vaultFacet, _ := claimed["vault"].(map[string]any)
	if vaultFacet == nil {
		t.Fatalf("claimed vault facet missing: %v", claimed)
	}
	savedFacet, _ := vaultFacet["saved"].(map[string]any)
	if savedFacet == nil || savedFacet["last4"] != "1111" || savedFacet["brand"] != "visa" {
		t.Fatalf("saved facet: %v", vaultFacet)
	}
}

func TestUiBlockAFacetVaultSkippedAndSaveFailureKeepsPending(t *testing.T) {
	// No savable values: skipped, closed without response (frozen).
	saver := &uiBlockAFakeSaver{}
	f := newUiBlockAFixture(t, saver)
	f.observe("request_vault_item", `{"kind":"login","title":"Site login"}`, "tc-skip")
	resolved, err := f.consumer.RespondAnswers(context.Background(), "tc-skip",
		map[string][]string{}, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	value := uiBlockAToolResultValue(t, resolved.ToolResult)
	if value["status"] != "skipped" || resolved.Saved != nil {
		t.Fatalf("skipped result: %v saved=%+v", value, resolved.Saved)
	}
	if resolved.Status != teamapi.UiBlockStatusClosed {
		t.Fatalf("unsaved vault must freeze closed: %+v", resolved)
	}
	if len(saver.calls) != 0 {
		t.Fatalf("saver must not be called for empty form: %+v", saver.calls)
	}
	// Saver failure: error surfaces, pending stays, retry succeeds.
	saver.err = errors.New("vault: sealed write failed")
	f2 := newUiBlockAFixture(t, saver)
	f2.observe("request_vault_item", `{"kind":"login","title":"Site login"}`, "tc-retry")
	answers := map[string][]string{
		"website":  {"example.com"},
		"username": {"ann"},
		"password": {"hunter2"},
	}
	if _, err := f2.consumer.RespondAnswers(context.Background(), "tc-retry", answers, UiBlockAResponderInfo{}); err == nil {
		t.Fatal("saver failure must surface")
	}
	if _, ok := f2.consumer.Pending("tc-retry"); !ok {
		t.Fatal("failed save must keep the pending")
	}
	saver.err = nil
	saver.saved = teamapi.UiVaultSavedItem{ID: "id-1", Name: "example.com"}
	resolved2, err := f2.consumer.RespondAnswers(context.Background(), "tc-retry", answers, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if resolved2.Saved == nil || resolved2.Saved.ID != "id-1" {
		t.Fatalf("retry saved: %+v", resolved2.Saved)
	}
	if len(saver.calls) != 2 || saver.calls[0].Password != "hunter2" {
		t.Fatalf("saver calls: %+v", saver.calls)
	}
	// Bad expiry through the real adapter: error, pending kept.
	v2, err := vault.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f3 := newUiBlockAFixture(t, NewVaultUiBlockASaver(v2))
	f3.observe("request_vault_item", `{"kind":"card","title":"Card"}`, "tc-exp")
	if _, err := f3.consumer.RespondAnswers(context.Background(), "tc-exp", map[string][]string{
		"number": {"5500005555555559"}, "expiry": {"abc"},
	}, UiBlockAResponderInfo{}); err == nil {
		t.Fatal("unparseable expiry must fail the save")
	}
	if _, ok := f3.consumer.Pending("tc-exp"); !ok {
		t.Fatal("bad expiry must keep the pending")
	}
	if len(v2.State().Items) != 0 {
		t.Fatalf("nothing may be saved on bad expiry: %+v", v2.State().Items)
	}
}

// --- health ----------------------------------------------------------------

func uiBlockAHealthReadProducer(t *testing.T, f *uiBlockAFixture) {
	t.Helper()
	out := f.observe("read_health",
		`{"reason":"How active were you?","types":["steps","heartRate","sleep","workouts"],"start":"2025-12-25T10:00:00Z","interval":"day"}`,
		"tc-read")
	if out.Block == nil || out.Block.Health == nil || out.Block.Health.Action != "read" {
		t.Fatalf("read producer: %+v", out)
	}
}

func TestUiBlockAFacetHealthReadShaping(t *testing.T) {
	f := newUiBlockAFixture(t, nil)
	uiBlockAHealthReadProducer(t, f)
	answer := `{"v":1,"timeZone":"Europe/Lisbon","buckets":["2025-12-31","2026-01-01"],` +
		`"totals":{"steps":[100,null]},` +
		`"ranges":{"heartRate":[[70,60,80],null]},` +
		`"latest":{"heartRate":[72,"2026-01-01T09:00:00.000Z"]},` +
		`"sleep":[[400,420,10,60,30,20],null],` +
		`"workouts":[["running","2026-01-01T08:00:00.000Z",30,null,5000]]}`
	resolved, err := f.consumer.RespondAnswers(context.Background(), "tc-read",
		map[string][]string{"health": {answer}}, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	value := uiBlockAToolResultValue(t, resolved.ToolResult)
	if value["status"] != "shared" || value["timeZone"] != "Europe/Lisbon" || value["interval"] != "day" {
		t.Fatalf("health read result: %v", value)
	}
	data, _ := value["data"].(map[string]any)
	steps, _ := data["steps"].(map[string]any)
	if steps["unit"] != "count" {
		t.Fatalf("steps entry: %v", steps)
	}
	stepValues, _ := steps["values"].([]any)
	if len(stepValues) != 1 {
		t.Fatalf("null buckets must be skipped: %v", stepValues)
	}
	heart, _ := data["heartRate"].(map[string]any)
	latest, _ := heart["latest"].(map[string]any)
	if latest["value"] != float64(72) {
		t.Fatalf("heartRate latest: %v", heart)
	}
	sleep, _ := data["sleep"].(map[string]any)
	sleepValues, _ := sleep["values"].([]any)
	if len(sleepValues) != 1 {
		t.Fatalf("sleep rows: %v", sleepValues)
	}
	workouts, _ := data["workouts"].(map[string]any)
	list, _ := workouts["list"].([]any)
	if len(list) != 1 {
		t.Fatalf("workouts: %v", workouts)
	}
	if _, present := value["noData"]; present {
		t.Fatalf("noData must be omitted when every type has data: %v", value)
	}
	if resolved.Block.State.Outcome == nil || *resolved.Block.State.Outcome != "Health data shared" {
		t.Fatalf("outcome: %+v", resolved.Block.State.Outcome)
	}
	// Claim projection for the health facet on a second fixture.
	f2 := newUiBlockAFixture(t, nil)
	uiBlockAHealthReadProducer(t, f2)
	resolved2, err := f2.consumer.RespondAnswers(context.Background(), "tc-read",
		map[string][]string{"health": {"typed words"}}, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	value2 := uiBlockAToolResultValue(t, resolved2.ToolResult)
	if value2["status"] != "shared" || value2["text"] != "typed words" {
		t.Fatalf("undecodable read must share raw text: %v", value2)
	}
	view, _ := f2.consumer.PendingByBlock(resolved2.Block.BlockID)
	_ = view
	// The health request rides only for claimants.
	msgID := "question-prompt:turn1:tc-read"
	base := uiBlockAProjectWithClaim(t, msgID, resolved2.Block, "")
	if _, present := base["health"]; present {
		t.Fatalf("base must strip health: %v", base)
	}
	claimed := uiBlockAProjectWithClaim(t, msgID, resolved2.Block, "health")
	healthFacet, _ := claimed["health"].(map[string]any)
	if healthFacet == nil || healthFacet["action"] != "read" {
		t.Fatalf("claimed health facet: %v", claimed)
	}
}

func TestUiBlockAFacetHealthWriteOutcomes(t *testing.T) {
	cases := []struct {
		name    string
		answer  string
		status  string
		outcome string
	}{
		{name: "saved", answer: `{"v":1,"results":["saved"]}`, status: "saved", outcome: "Saved to Apple Health"},
		{name: "denied", answer: `{"v":1,"results":["denied"]}`, status: "saved", outcome: ""},
		{name: "typed words", answer: "some words", status: "notSaved", outcome: ""},
		{name: "empty", answer: "", status: "declined", outcome: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUiBlockAFixture(t, nil)
			out := f.observe("write_health", `{"reason":"Log it","entries":[{"type":"steps","value":5000}]}`, "tc-write")
			if out.Block == nil || out.Block.Health == nil {
				t.Fatalf("producer: %+v", out)
			}
			answers := map[string][]string{}
			if tc.answer != "" {
				answers["health"] = []string{tc.answer}
			}
			resolved, err := f.consumer.RespondAnswers(context.Background(), "tc-write", answers, UiBlockAResponderInfo{})
			if err != nil {
				t.Fatal(err)
			}
			value := uiBlockAToolResultValue(t, resolved.ToolResult)
			if value["status"] != tc.status {
				t.Fatalf("status: %v want %s (full %v)", value["status"], tc.status, value)
			}
			if tc.status == "saved" {
				entries, _ := value["entries"].([]any)
				if len(entries) != 1 {
					t.Fatalf("entries: %v", value)
				}
			}
			outcome := ""
			if resolved.Block.State.Outcome != nil {
				outcome = *resolved.Block.State.Outcome
			}
			if outcome != tc.outcome {
				t.Fatalf("outcome %q want %q", outcome, tc.outcome)
			}
		})
	}
}

func TestUiBlockAFacetHealthDecodeRejects(t *testing.T) {
	bad := []string{
		`{"v":2,"timeZone":"UTC","buckets":["2026-01-01"]}`,
		`{"v":1,"timeZone":"","buckets":["2026-01-01"]}`,
		`{"v":1,"timeZone":"UTC","buckets":["2026/01/01"]}`,
		`{"v":1,"timeZone":"UTC","buckets":[],"totals":{},"ranges":{},"latest":{}}`,
		`{"v":1,"timeZone":"UTC","buckets":["2026-01-01"],"totals":{"steps":[1,2]},"ranges":{},"latest":{}}`,
		`{"v":1,"timeZone":"UTC","buckets":["2026-01-01"],"totals":{"bogus":[1]},"ranges":{},"latest":{}}`,
		`{"v":1,"timeZone":"UTC","buckets":["2026-01-01"],"totals":{},"ranges":{"heartRate":[[1,2]]},"latest":{}}`,
		`{"v":1,"timeZone":"UTC","buckets":["2026-01-01"],"totals":{},"ranges":{},"latest":{},"workouts":[["bogus","2026-01-01T00:00:00.000Z",1,null,null]]}`,
	}
	for _, text := range bad {
		if _, ok := uiBlockADecodeHealthReadAnswer(text); ok {
			t.Fatalf("must reject read answer: %s", text)
		}
	}
	long := strings.Repeat("x", uiBlockAHealthAnswerLimit+1)
	if _, ok := uiBlockADecodeHealthReadAnswer(long); ok {
		t.Fatal("must reject over-limit read answer")
	}
	if _, ok := uiBlockADecodeHealthWriteAnswer(`{"v":1,"results":["saved","denied"]}`, 1); ok {
		t.Fatal("must reject write results length mismatch")
	}
	if _, ok := uiBlockADecodeHealthWriteAnswer(`{"v":1,"results":["bogus"]}`, 1); ok {
		t.Fatal("must reject unknown write result")
	}
	if results, ok := uiBlockADecodeHealthWriteAnswer(`{"v":1,"results":["denied"]}`, 1); !ok || len(results) != 1 {
		t.Fatalf("valid write answer: %v ok=%v", results, ok)
	}
}

// --- lifecycle: detach, late answer, expiry --------------------------------

func TestUiBlockAFacetDetachThenLateAnswer(t *testing.T) {
	saver := &uiBlockAFakeSaver{saved: teamapi.UiVaultSavedItem{ID: "id-9", Name: "example.com"}}
	f := newUiBlockAFixture(t, saver)
	f.observe("request_vault_item", `{"kind":"login","title":"Site login"}`, "tc-late")
	if f.timers.count() != 1 {
		t.Fatalf("vault pending must arm the detach timer: %d", f.timers.count())
	}
	f.timers.fire(0)
	view, ok := f.consumer.Pending("tc-late")
	if !ok || !view.Detached {
		t.Fatalf("after timer fire: %+v ok=%v", view, ok)
	}
	if len(f.responder.calls) != 1 {
		t.Fatalf("detach must answer waiting once: %+v", f.responder.calls)
	}
	waiting := uiBlockAToolResultValue(t, f.responder.calls[0].result)
	if waiting["status"] != "waiting" || !strings.Contains(waiting["next"].(string), "has not answered") {
		t.Fatalf("waiting result: %v", waiting)
	}
	resolved, err := f.consumer.RespondAnswers(context.Background(), "tc-late", map[string][]string{
		"website": {"example.com"}, "password": {"pw"},
	}, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if !resolved.Late || resolved.Delivered {
		t.Fatalf("detached answer must be late, not delivered: %+v", resolved)
	}
	if len(f.responder.calls) != 1 {
		t.Fatalf("late answer must not re-answer the tool call: %+v", f.responder.calls)
	}
	if !strings.Contains(resolved.LateText, "example.com") || !strings.Contains(resolved.LateText, "> Site login") {
		t.Fatalf("vault late text: %q", resolved.LateText)
	}
	if len(f.resolved) != 1 || !f.resolved[0].Late {
		t.Fatalf("resolved sink: %+v", f.resolved)
	}
}

func TestUiBlockAFacetExpireAndExpireDetachedInChat(t *testing.T) {
	f := newUiBlockAFixture(t, nil)
	f.observe("request_location", `{"reason":"Where?"}`, "tc-exp")
	resolved, ok := f.consumer.Expire("tc-exp")
	if !ok || resolved.Status != teamapi.UiBlockStatusExpired || !resolved.Delivered {
		t.Fatalf("expire: %+v ok=%v", resolved, ok)
	}
	if resolved.Block.State.Status != teamapi.UiBlockStatusExpired {
		t.Fatalf("expired block state: %+v", resolved.Block.State)
	}
	expiredValue := uiBlockAToolResultValue(t, resolved.ToolResult)
	if expiredValue["status"] != "expired" || resolved.ToolResult.Success {
		t.Fatalf("expired tool result: %v success=%v", expiredValue, resolved.ToolResult.Success)
	}
	if _, ok := f.consumer.Expire("tc-exp"); ok {
		t.Fatal("second expire must be a no-op")
	}
	if _, err := f.consumer.RespondAnswers(context.Background(), "tc-exp",
		map[string][]string{}, UiBlockAResponderInfo{}); !errors.Is(err, ErrUiBlockAUnknownPending) {
		t.Fatalf("respond after expire: %v", err)
	}
	// A new card in the same chat expires detached pendings there.
	saver := &uiBlockAFakeSaver{}
	f2 := newUiBlockAFixture(t, saver)
	f2.observe("request_vault_item", `{"kind":"login","title":"One"}`, "tc-old")
	f2.timers.fire(0) // detach tc-old
	if view, _ := f2.consumer.Pending("tc-old"); !view.Detached {
		t.Fatalf("tc-old must be detached: %+v", view)
	}
	f2.observe("request_vault_item", `{"kind":"login","title":"Two"}`, "tc-new")
	if _, ok := f2.consumer.Pending("tc-old"); ok {
		t.Fatal("surfacing a new card must expire the detached one in the chat")
	}
	if _, ok := f2.consumer.Pending("tc-new"); !ok {
		t.Fatal("new pending must be registered")
	}
	expiredCount := 0
	for _, item := range f2.resolved {
		if item.Status == teamapi.UiBlockStatusExpired {
			expiredCount++
		}
	}
	if expiredCount != 1 {
		t.Fatalf("resolved sink must see exactly one expiry: %+v", f2.resolved)
	}
}

// --- preview edit + generic shape ------------------------------------------

func TestUiBlockAFacetPreviewEditApplied(t *testing.T) {
	preview := "draft text"
	confirm := true
	_ = confirm
	block := teamapi.ConversationUiBlock{
		Version: teamapi.UiBlockVersion,
		BlockID: "confirm-1",
		Spec: teamapi.UiBlockSpec{Type: teamapi.UiBlockTypeConfirm, Confirm: &teamapi.UiConfirmBlock{
			Type: teamapi.UiBlockTypeConfirm, Title: "Send?",
			Preview: &preview,
			Actions: []teamapi.UiAction{
				{ID: "send", Label: "Send"},
				{ID: "edit_preview", Label: "Edit preview"},
			},
		}},
		State: teamapi.UiBlockState{Status: teamapi.UiBlockStatusPending},
	}
	normalized, ok := teamapi.NormalizeConversationUiBlockValue(block)
	if !ok {
		t.Fatal("fixture block must normalize")
	}
	f := newUiBlockAFixture(t, nil)
	surfaced := UiBlockSurfaced{
		AgentID: "agent1", ThreadID: "thread1", TurnID: "turn1", ToolCallID: "tc-confirm",
		Block: *normalized, Questions: teamapi.UiBlockFallbackQuestions(&normalized.Spec),
	}
	// White-box: register directly (generic pendings are not facet
	// pendings; Surface would pass this through to Next only).
	f.consumer.pendings["tc-confirm"] = &uiBlockAPending{surfaced: surfaced, facet: ""}
	resolved, err := f.consumer.RespondAnswers(context.Background(), "tc-confirm", map[string][]string{
		"action":   {"Send"},
		"_preview": {"edited text"},
	}, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Block.Spec.Confirm == nil || resolved.Block.Spec.Confirm.Preview == nil ||
		*resolved.Block.Spec.Confirm.Preview != "edited text" {
		t.Fatalf("edited preview must be applied to the resolved block: %+v", resolved.Block.Spec.Confirm)
	}
	value := uiBlockAToolResultValue(t, resolved.ToolResult)
	if value["preview"] != "edited text" || !strings.Contains(value["next"].(string), "edited the preview") {
		t.Fatalf("generic edited result: %v", value)
	}
}

func TestUiBlockAFacetRespondResponseShape(t *testing.T) {
	f := newUiBlockAFixture(t, nil)
	f.observe("request_location", `{"reason":"Where?"}`, "tc-shape")
	// Non-string value for a text field: invalid shape.
	bad := &teamapi.UiBlockResponse{ActionID: "submit", Values: map[string]any{"location": 42}}
	if _, err := f.consumer.RespondResponse(context.Background(), "tc-shape", bad, UiBlockAResponderInfo{}); !errors.Is(err, ErrUiBlockAInvalidAnswer) {
		t.Fatalf("shape err: %v", err)
	}
	if _, ok := f.consumer.Pending("tc-shape"); !ok {
		t.Fatal("invalid shape must keep the pending")
	}
	// Valid direct response goes through conversion.
	good := &teamapi.UiBlockResponse{ActionID: "submit", Values: map[string]any{"location": "Porto"}}
	resolved, err := f.consumer.RespondResponse(context.Background(), "tc-shape", good, UiBlockAResponderInfo{})
	if err != nil {
		t.Fatal(err)
	}
	value := uiBlockAToolResultValue(t, resolved.ToolResult)
	if value["status"] != "shared" || value["place"] != "Porto" {
		t.Fatalf("direct response result: %v", value)
	}
}

// --- producer / ACP seam -----------------------------------------------------

type uiBlockAFakeProducer struct {
	consumer *UiBlockAFacetConsumer
	seen     []ToolCallObservation
}

func (p *uiBlockAFakeProducer) ObserveToolCall(_ context.Context, agentID, threadID, turnID string, obs ToolCallObservation) UiBlockOutcome {
	p.seen = append(p.seen, obs)
	// A real producer would sink from its own derivation; the fake
	// surfaces one location block through the consumer sink.
	block := teamapi.ConversationUiBlock{
		Version: teamapi.UiBlockVersion, BlockID: "fake-block",
		Spec: teamapi.UiBlockSpec{Type: teamapi.UiBlockTypeForm, Form: &teamapi.UiFormBlock{
			Type: teamapi.UiBlockTypeForm, Title: "Where?",
			Fields: []teamapi.UiFormField{{
				ID: teamapi.UiLocationFieldID, Kind: "text",
				Label:  func() *string { s := "Your location"; return &s }(),
				Secret: func() *bool { b := true; return &b }(),
			}},
			Submit: func() *string { s := "Share"; return &s }(),
		}},
		State:    teamapi.UiBlockState{Status: teamapi.UiBlockStatusPending},
		Location: true,
	}
	normalized, ok := teamapi.NormalizeConversationUiBlockValue(block)
	if !ok {
		return UiBlockOutcome{Refusal: "fake block invalid"}
	}
	p.consumer.Surface(UiBlockSurfaced{
		AgentID: agentID, ThreadID: threadID, TurnID: turnID,
		ToolCallID: obs.ToolCallID, Block: *normalized,
	})
	return UiBlockOutcome{Block: normalized}
}

func TestUiBlockAFacetProducerSeamFakeAndACP(t *testing.T) {
	f := newUiBlockAFixture(t, nil)
	fake := &uiBlockAFakeProducer{consumer: f.consumer}
	f.consumer.opts.Producer = fake
	out := f.consumer.ObserveToolCall(context.Background(), "agent1", "thread1", "turn1",
		ToolCallObservation{ToolCallID: "tc-fake", Name: "request_location", Status: "pending", UpdateKind: "tool_call"})
	if out.Block == nil {
		t.Fatalf("fake producer outcome: %+v", out)
	}
	if _, ok := f.consumer.Pending("tc-fake"); !ok {
		t.Fatal("fake-producer surfaced block must register a pending")
	}
	// ACP seam: update -> observation mapping reaches the producer.
	sink := f.consumer.ACPSink("agent1", "thread1", "turn1")
	sink(acp.ToolCallUpdate{
		UpdateKind: acp.ToolCallSessionUpdate, ToolCallID: "tc-acp",
		Name: "request_location", Status: "pending",
		RawInput: map[string]any{"reason": "Where?"},
	})
	if len(fake.seen) != 2 || fake.seen[1].ToolCallID != "tc-acp" || fake.seen[1].Name != "request_location" {
		t.Fatalf("ACP observations: %+v", fake.seen)
	}
	if _, ok := f.consumer.Pending("tc-acp"); !ok {
		t.Fatal("ACP-surfaced block must register a pending")
	}
	// Nil-producer consumer: observe is a no-op, nil receiver safe.
	lonely := NewUiBlockAFacetConsumer(UiBlockAFacetConsumerOptions{})
	if out := lonely.ObserveToolCall(context.Background(), "a", "t", "turn", ToolCallObservation{}); out.Block != nil || out.Refusal != "" {
		t.Fatalf("nil producer outcome: %+v", out)
	}
	var nilConsumer *UiBlockAFacetConsumer
	if nilConsumer.Len() != 0 {
		t.Fatal("nil consumer Len must be 0")
	}
	nilConsumer.Surface(UiBlockSurfaced{}) // must not panic
}

func TestUiBlockAFacetEnteredVaultItemMapping(t *testing.T) {
	login, ok := uiBlockAEnteredVaultItem("login", map[string]any{
		"website": " example.com ", "username": " ann ", "password": "pw",
	})
	if !ok || login.Website != "example.com" || login.Password != "pw" {
		t.Fatalf("login mapping: %+v ok=%v", login, ok)
	}
	if _, ok := uiBlockAEnteredVaultItem("login", map[string]any{"username": "ann"}); ok {
		t.Fatal("login without website/password must not save")
	}
	card, ok := uiBlockAEnteredVaultItem("card", map[string]any{
		"number": "4111", "expiry": "3/31", "securityCode": " 9 ",
	})
	if !ok || card.ExpMonth != 3 || card.ExpYear != 2031 || card.SecurityCode != "9" {
		t.Fatalf("card mapping: %+v ok=%v", card, ok)
	}
	month, year, okExpiry := uiBlockAEnteredExpiry("12 / 2030")
	if !okExpiry || month != 12 || year != 2030 {
		t.Fatalf("expiry parse: %d/%d ok=%v", month, year, okExpiry)
	}
	if _, ok := uiBlockAEnteredVaultItem("contact", map[string]any{"label": "  "}); ok {
		t.Fatal("blank contact must not save")
	}
	if brand := uiBlockACardBrandDigits("5500005555555559"); brand != "mastercard" {
		t.Fatalf("mastercard brand: %s", brand)
	}
	if brand := uiBlockACardBrandDigits("6011111111111117"); brand != "discover" {
		t.Fatalf("discover brand: %s", brand)
	}
}

type uiBlockAFakeResolvedStore struct {
	updates []struct {
		threadID, messageID string
		block               *teamapi.ConversationUiBlock
	}
}

func (s *uiBlockAFakeResolvedStore) UpdateMessageUiBlock(_ context.Context, threadID, messageID string, block *teamapi.ConversationUiBlock, _ *string) error {
	s.updates = append(s.updates, struct {
		threadID, messageID string
		block               *teamapi.ConversationUiBlock
	}{threadID: threadID, messageID: messageID, block: block})
	return nil
}

func TestUiBlockAFacetDriverBridgeAndProducerConstructor(t *testing.T) {
	store := newFakeUiBlockStore()
	resolvedStore := &uiBlockAFakeResolvedStore{}
	d := &Driver{}
	consumer, producer := d.NewUiBlockAFacetProducer(store, UiBlockAFacetConsumerOptions{
		VaultSaver: &uiBlockAFakeSaver{},
		OnResolved: UiBlockAPersistResolvedSink(resolvedStore, nil),
		Now: func() time.Time {
			return time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
		},
	}, UiBlockProducerOptions{
		Now: func() time.Time {
			return time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
		},
		NewID: func() string { return "driver-block" },
	}, UiBlockPersistOptions{})
	obs := uiBlockObs("request_location", uiBlockDecode(t, `{"reason":"Where?"}`))
	obs.ToolCallID = "tc-driver"
	out := producer.ObserveToolCall(context.Background(), "agent1", "thread1", "turn1", obs)
	if out.Block == nil {
		t.Fatalf("producer outcome: %+v", out)
	}
	if len(store.inserts) != 1 {
		t.Fatalf("chained persistent sink must insert the card: %d", len(store.inserts))
	}
	if _, ok := consumer.Pending("tc-driver"); !ok {
		t.Fatal("consumer must hold the facet pending")
	}
	// Bridge: quoted JSON string id -> plain key.
	handled, err := d.respondUiBlockAFacetPrompt(json.RawMessage(`"tc-driver"`),
		map[string][]string{"location": {"Porto"}})
	if !handled || err != nil {
		t.Fatalf("bridge: handled=%v err=%v", handled, err)
	}
	if len(resolvedStore.updates) != 1 {
		t.Fatalf("resolved sink must persist once: %d", len(resolvedStore.updates))
	}
	update := resolvedStore.updates[0]
	if update.threadID != "thread1" || update.messageID != "question-prompt:turn1:tc-driver" {
		t.Fatalf("persist target: %+v", update)
	}
	if update.block.State.Status != teamapi.UiBlockStatusAnswered {
		t.Fatalf("persisted state: %+v", update.block.State)
	}
	// Unknown id falls through to the ACP holds path.
	handled, err = d.respondUiBlockAFacetPrompt(json.RawMessage(`"tc-unknown"`), map[string][]string{})
	if handled || err != nil {
		t.Fatalf("unknown id must fall through: handled=%v err=%v", handled, err)
	}
	// Numeric id decode (pendingKey parity).
	if key := uiBlockARequestKey(json.RawMessage(`42`)); key != "42" {
		t.Fatalf("numeric key: %q", key)
	}
}
