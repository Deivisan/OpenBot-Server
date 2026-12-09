package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// fakeRetryDriver is the hermetic TurnRetryDriver seam: it records
// every forwarded call (including the model override) and answers a
// canned error.
type fakeRetryDriver struct {
	calls []fakeRetryCall
	err   error
}

type fakeRetryCall struct {
	agentID string
	turnID  string
	model   *RetryModelChoice
}

func (f *fakeRetryDriver) RetryTurn(ctx context.Context, agentID, turnID string, model *RetryModelChoice) error {
	call := fakeRetryCall{agentID: agentID, turnID: turnID}
	if model != nil {
		copied := *model
		if model.ProviderAccountID != nil {
			account := *model.ProviderAccountID
			copied.ProviderAccountID = &account
		}
		call.model = &copied
	}
	f.calls = append(f.calls, call)
	return f.err
}

func retryRouter(t *testing.T, driver TurnRetryDriver) *Router {
	t.Helper()
	fake := newFakeStore()
	fake.addAgent("a1", `{"id":"a1","name":"Rodin"}`)
	router := NewRouter(fake, "test")
	router.WithTurnRetry(fake, driver)
	return router
}

func TestTurnRetryForwardsToDriver(t *testing.T) {
	ctx := context.Background()
	driver := &fakeRetryDriver{}
	router := retryRouter(t, driver)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	found := false
	for _, cap := range router.Capabilities() {
		if cap == TurnRetryCapability {
			found = true
		}
	}
	if !found {
		t.Fatalf("capabilities %v: agent-turn-retry-v1 not announced with a driver", router.Capabilities())
	}

	plain := router.Dispatch(ctx, "POST", "/v1/agents/a1/retry-turn",
		json.RawMessage(`{"turnId":"t1"}`))
	if plain.Status != 204 {
		t.Fatalf("retry-turn: status %d body %v, want 204", plain.Status, plain.Body)
	}
	if len(driver.calls) != 1 {
		t.Fatalf("driver calls %d, want 1", len(driver.calls))
	}
	call := driver.calls[0]
	if call.agentID != "a1" || call.turnID != "t1" || call.model != nil {
		t.Fatalf("plain retry call %+v, want {a1 t1 nil}", call)
	}

	withModel := router.Dispatch(ctx, "POST", "/v1/agents/a1/retry-turn/model",
		json.RawMessage(`{"turnId":"t2","model":{"provider":"codex","model":"gpt-5","providerAccountId":"default"}}`))
	if withModel.Status != 204 {
		t.Fatalf("retry-turn/model: status %d body %v, want 204", withModel.Status, withModel.Body)
	}
	if len(driver.calls) != 2 {
		t.Fatalf("driver calls %d, want 2", len(driver.calls))
	}
	call = driver.calls[1]
	if call.agentID != "a1" || call.turnID != "t2" || call.model == nil {
		t.Fatalf("model retry call %+v, want model override", call)
	}
	if call.model.Provider != "codex" || call.model.Model != "gpt-5" ||
		call.model.ProviderAccountID == nil || *call.model.ProviderAccountID != "default" {
		t.Fatalf("model retry override %+v, want codex/gpt-5/default", call.model)
	}

	// The plain form ignores a model key entirely (Bun reads the
	// model only on the /model action).
	ignored := router.Dispatch(ctx, "POST", "/v1/agents/a1/retry-turn",
		json.RawMessage(`{"turnId":"t3","model":{"provider":"nope","model":"x"}}`))
	if ignored.Status != 204 {
		t.Fatalf("plain retry with stray model: status %d body %v, want 204", ignored.Status, ignored.Body)
	}
	if len(driver.calls) != 3 || driver.calls[2].model != nil || driver.calls[2].turnID != "t3" {
		t.Fatalf("plain retry calls %+v, want third call t3 with nil model", driver.calls)
	}
}

func TestTurnRetryValidation(t *testing.T) {
	ctx := context.Background()
	driver := &fakeRetryDriver{}
	router := retryRouter(t, driver)

	cases := []struct {
		name string
		path string
		body string
		want int
	}{
		{name: "unknown provider", path: "/v1/agents/a1/retry-turn/model",
			body: `{"turnId":"t1","model":{"provider":"nope","model":"gpt-5"}}`, want: 400},
		{name: "missing model", path: "/v1/agents/a1/retry-turn/model",
			body: `{"turnId":"t1"}`, want: 400},
		{name: "model not an object", path: "/v1/agents/a1/retry-turn/model",
			body: `{"turnId":"t1","model":"gpt-5"}`, want: 400},
		{name: "bad account", path: "/v1/agents/a1/retry-turn/model",
			body: `{"turnId":"t1","model":{"provider":"codex","model":"gpt-5","providerAccountId":"zzz"}}`, want: 400},
		{name: "bad model chars", path: "/v1/agents/a1/retry-turn/model",
			body: `{"turnId":"t1","model":{"provider":"codex","model":"-bad"}}`, want: 400},
		{name: "missing turnId", path: "/v1/agents/a1/retry-turn",
			body: `{}`, want: 400},
		{name: "over-long turnId", path: "/v1/agents/a1/retry-turn",
			body: `{"turnId":"` + strings.Repeat("t", 129) + `"}`, want: 400},
		{name: "unknown agent", path: "/v1/agents/a9/retry-turn",
			body: `{"turnId":"t1"}`, want: 404},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(driver.calls)
			result := router.Dispatch(ctx, "POST", tc.path, json.RawMessage(tc.body))
			if result.Status != tc.want {
				t.Fatalf("%s: status %d body %v, want %d", tc.name, result.Status, result.Body, tc.want)
			}
			if len(driver.calls) != before {
				t.Fatalf("%s: driver called on a refused request", tc.name)
			}
		})
	}
}

func TestTurnRetryDriverErrors(t *testing.T) {
	ctx := context.Background()

	unavailable := &fakeRetryDriver{err: ErrRetryUnavailable}
	router := retryRouter(t, unavailable)
	result := router.Dispatch(ctx, "POST", "/v1/agents/a1/retry-turn",
		json.RawMessage(`{"turnId":"t1"}`))
	if result.Status != 409 || convErrCode(t, result) != "retry_unavailable" {
		t.Fatalf("unavailable: status %d body %v, want 409 retry_unavailable", result.Status, result.Body)
	}

	broken := &fakeRetryDriver{err: errors.New("boom")}
	router = retryRouter(t, broken)
	result = router.Dispatch(ctx, "POST", "/v1/agents/a1/retry-turn",
		json.RawMessage(`{"turnId":"t1"}`))
	if result.Status != 500 {
		t.Fatalf("driver error: status %d body %v, want 500", result.Status, result.Body)
	}
}

func TestTurnRetryNilDriverGate(t *testing.T) {
	ctx := context.Background()
	router := retryRouter(t, nil)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, cap := range router.Capabilities() {
		if cap == TurnRetryCapability {
			t.Fatal("agent-turn-retry-v1 announced without a driver producer")
		}
	}
	result := router.Dispatch(ctx, "POST", "/v1/agents/a1/retry-turn",
		json.RawMessage(`{"turnId":"t1"}`))
	if result.Status != 400 || convErrCode(t, result) != "unsupported" {
		t.Fatalf("nil driver: status %d body %v, want 400 unsupported", result.Status, result.Body)
	}
	// Validation still runs before the gate (an invalid model is a
	// 400 invalid_request, not unsupported).
	bad := router.Dispatch(ctx, "POST", "/v1/agents/a1/retry-turn/model",
		json.RawMessage(`{"turnId":"t1","model":{"provider":"nope","model":"x"}}`))
	if bad.Status != 400 || convErrCode(t, bad) != "invalid_request" {
		t.Fatalf("nil driver bad model: status %d body %v, want 400 invalid_request", bad.Status, bad.Body)
	}
}
