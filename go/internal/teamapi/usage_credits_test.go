package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Hermetic tests for the usage/credits lane (usage_credits.go +
// usage_credits_routes.go). Fixtures are local to this file so the
// lane compiles standalone against the committed package helpers
// (newFakeStore).

func usageCreditsAnnounced(router *Router, name string) bool {
	for _, cap := range router.Capabilities() {
		if cap == name {
			return true
		}
	}
	return false
}

func usageCreditsDispatch(t *testing.T, router *Router, method, path, body string) Result {
	t.Helper()
	var raw json.RawMessage
	if body != "" {
		raw = json.RawMessage(body)
	}
	return router.Dispatch(context.Background(), method, path, raw)
}

func decodeUsageCreditsBody[T any](t *testing.T, res Result) T {
	t.Helper()
	encoded, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal result body: %v (%+v)", err, res.Body)
	}
	var out T
	if err := json.Unmarshal(encoded, &out); err != nil {
		t.Fatalf("decode result body %s: %v", encoded, err)
	}
	return out
}

type usageCreditsWire struct {
	Accounts []UsageCreditAccount `json:"accounts"`
}

func TestUsageCreditsNilSeamHonestEmptyUnannounced(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithUsageCredits(UsageCreditsDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without a credits producer or Dir", announced)
	}
	if usageCreditsAnnounced(router, UsageCreditsCapability) {
		t.Fatal("usage-credits-v1 announced without a producer")
	}
	if usageCreditsAnnounced(router, MediaApprovalCreditsCapability) {
		t.Fatal("media-approval-credits-v1 announced without a Dir")
	}
	// Deferred modules are declared but never announced.
	for _, name := range deferredUsageCreditsCapabilities() {
		if usageCreditsAnnounced(router, name) {
			t.Fatalf("%s announced without a producer", name)
		}
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Nil seam: honest empty accounts, rendered [] not null.
	res := usageCreditsDispatch(t, router, "POST", "/v1/usage-credits/list", `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if got := decodeUsageCreditsBody[usageCreditsWire](t, res); len(got.Accounts) != 0 {
		t.Fatalf("nil-seam accounts = %+v, want empty", got.Accounts)
	}
	encoded, _ := json.Marshal(res.Body)
	if !strings.Contains(string(encoded), `"accounts":[]`) {
		t.Fatalf("list wire = %s, want accounts rendered []", encoded)
	}

	// Non-empty garbage body on the list: 400 (codec empty request).
	if res := usageCreditsDispatch(t, router, "POST", "/v1/usage-credits/list", `{"x":1}`); res.Status != 400 {
		t.Fatalf("list with body status = %d, want 400", res.Status)
	}

	// No Dir: the media-approval routes are not attached at all.
	if res := usageCreditsDispatch(t, router, "POST", "/v1/admin/host/media-approval-credits", `{}`); res.Status != 404 {
		t.Fatalf("media settings without Dir status = %d, want 404", res.Status)
	}
}

func TestUsageCreditsSeamServesSanitizedAndAnnounces(t *testing.T) {
	astral64 := strings.Repeat("\U0001F600", 32) // 32 astral runes = 64 UTF-16 units: at the cap.
	astral66 := strings.Repeat("\U0001F600", 33) // 66 UTF-16 units: over string(64).
	rows := []UsageCreditAccount{
		{Provider: "opencode", AccountID: "default", Available: true},
		{Provider: astral64, AccountID: "a0123456789abcdef", Available: false},
		{Provider: astral66, AccountID: "default", Available: true},                // provider over string(64) UTF-16.
		{Provider: "opencode", AccountID: "nope", Available: true},                 // bad account id.
		{Provider: "opencode", AccountID: "a0123456789abcde", Available: true},     // 15 hex digits.
		{Provider: "opencode", AccountID: "a0123456789abcdef0", Available: true},   // 17 hex digits.
		{Provider: "", AccountID: "default", Available: true},                      // empty provider dropped.
		{Provider: strings.Repeat("p", 65), AccountID: "default", Available: true}, // 65 UTF-16 units.
	}
	credits := func(ctx context.Context) ([]UsageCreditAccount, error) {
		return rows, nil
	}
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithUsageCredits(UsageCreditsDeps{Credits: credits})
	if len(announced) != 1 || announced[0] != UsageCreditsCapability {
		t.Fatalf("announced = %v, want [%s]", announced, UsageCreditsCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after WithUsageCredits: %v", err)
	}
	if !usageCreditsAnnounced(router, UsageCreditsCapability) {
		t.Fatal("usage-credits-v1 not announced with a producer wired")
	}

	res := usageCreditsDispatch(t, router, "POST", "/v1/usage-credits/list", `{}`)
	if res.Status != 200 {
		t.Fatalf("list status = %d, want 200 (%v)", res.Status, res.Body)
	}
	got := decodeUsageCreditsBody[usageCreditsWire](t, res)
	if len(got.Accounts) != 2 {
		t.Fatalf("accounts = %+v, want only the 2 codec-valid rows", got.Accounts)
	}
	if got.Accounts[0].Provider != "opencode" || got.Accounts[0].AccountID != "default" || !got.Accounts[0].Available {
		t.Fatalf("first account = %+v, want opencode/default/true", got.Accounts[0])
	}
	if got.Accounts[1].Provider != astral64 || got.Accounts[1].AccountID != "a0123456789abcdef" || got.Accounts[1].Available {
		t.Fatalf("second account = %+v, want the astral-64 row", got.Accounts[1])
	}
}

func TestUsageCreditsSeamErrorAndCap(t *testing.T) {
	// A producer *Error surfaces with its own status, never as
	// fabricated rows.
	failing := func(ctx context.Context) ([]UsageCreditAccount, error) {
		return nil, errInvalid("producer failed")
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithUsageCredits(UsageCreditsDeps{Credits: failing})
	if res := usageCreditsDispatch(t, router, "POST", "/v1/usage-credits/list", `{}`); res.Status != 400 {
		t.Fatalf("failing producer status = %d, want 400 (the producer *Error)", res.Status)
	}

	// Cap: 641 valid rows serve exactly UsageCreditsListCap (640).
	many := make([]UsageCreditAccount, 0, UsageCreditsListCap+1)
	for i := 0; i < UsageCreditsListCap+1; i++ {
		many = append(many, UsageCreditAccount{Provider: "opencode", AccountID: "default", Available: true})
	}
	router2 := NewRouter(newFakeStore(), "test")
	router2.WithUsageCredits(UsageCreditsDeps{Credits: func(ctx context.Context) ([]UsageCreditAccount, error) {
		return many, nil
	}})
	res := usageCreditsDispatch(t, router2, "POST", "/v1/usage-credits/list", `{}`)
	if res.Status != 200 {
		t.Fatalf("capped list status = %d, want 200", res.Status)
	}
	if got := decodeUsageCreditsBody[usageCreditsWire](t, res); len(got.Accounts) != UsageCreditsListCap {
		t.Fatalf("accounts len = %d, want cap %d", len(got.Accounts), UsageCreditsListCap)
	}
}

func readMediaApproval(t *testing.T, router *Router) MediaApprovalCreditsSetting {
	t.Helper()
	res := usageCreditsDispatch(t, router, "POST", "/v1/admin/host/media-approval-credits", `{}`)
	if res.Status != 200 {
		t.Fatalf("media settings status = %d, want 200 (%v)", res.Status, res.Body)
	}
	return decodeUsageCreditsBody[MediaApprovalCreditsSetting](t, res)
}

func assertMediaApproval(t *testing.T, got MediaApprovalCreditsSetting, agents, askWhenBlocked bool, credits int, imageModel, videoModel *string) {
	t.Helper()
	if got.Agents != agents || got.AskWhenBlocked != askWhenBlocked || got.Credits != credits {
		t.Fatalf("setting = %+v, want agents=%v askWhenBlocked=%v credits=%d", got, agents, askWhenBlocked, credits)
	}
	assertModel := func(name string, actual, want *string) {
		if (actual == nil) != (want == nil) {
			t.Fatalf("%s = %v, want %v (setting %+v)", name, actual, want, got)
		}
		if actual != nil && *actual != *want {
			t.Fatalf("%s = %q, want %q", name, *actual, *want)
		}
	}
	assertModel("imageModel", got.ImageModel, imageModel)
	assertModel("videoModel", got.VideoModel, videoModel)
}

func usageCreditsStrPtr(value string) *string { return &value }

func TestMediaApprovalCreditsDefaultUpdateAndValidation(t *testing.T) {
	dir := t.TempDir()
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithUsageCredits(UsageCreditsDeps{Dir: dir})
	if len(announced) != 1 || announced[0] != MediaApprovalCreditsCapability {
		t.Fatalf("announced = %v, want [%s]", announced, MediaApprovalCreditsCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Bun default before any file exists.
	assertMediaApproval(t, readMediaApproval(t, router), true, true, 50, nil, nil)

	// Partial updates merge; absent fields keep stored values.
	res := usageCreditsDispatch(t, router, "POST", "/v1/admin/host/media-approval-credits/update",
		`{"credits":7,"agents":false}`)
	if res.Status != 200 {
		t.Fatalf("update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	assertMediaApproval(t, decodeUsageCreditsBody[MediaApprovalCreditsSetting](t, res), false, true, 7, nil, nil)
	assertMediaApproval(t, readMediaApproval(t, router), false, true, 7, nil, nil)

	// The persisted file carries the Bun name and shape.
	encoded, err := os.ReadFile(filepath.Join(dir, mediaApprovalCreditsPreferenceFile))
	if err != nil {
		t.Fatalf("read preference file: %v", err)
	}
	var file map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &file); err != nil {
		t.Fatalf("preference file is not an object: %v", err)
	}
	var version int
	if err := json.Unmarshal(file["version"], &version); err != nil || version != 1 {
		t.Fatalf("preference file version = %s, want 1", file["version"])
	}
	var credits int
	if err := json.Unmarshal(file["credits"], &credits); err != nil || credits != 7 {
		t.Fatalf("preference file credits = %s, want 7", file["credits"])
	}

	// Model ids: a valid id and the 80-char boundary store; null clears.
	model80 := strings.Repeat("a", 80)
	res = usageCreditsDispatch(t, router, "POST", "/v1/admin/host/media-approval-credits/update",
		`{"imageModel":"gpt-image-2.6","videoModel":"`+model80+`","askWhenBlocked":false}`)
	if res.Status != 200 {
		t.Fatalf("model update status = %d, want 200 (%v)", res.Status, res.Body)
	}
	assertMediaApproval(t, decodeUsageCreditsBody[MediaApprovalCreditsSetting](t, res),
		false, false, 7, usageCreditsStrPtr("gpt-image-2.6"), usageCreditsStrPtr(model80))

	res = usageCreditsDispatch(t, router, "POST", "/v1/admin/host/media-approval-credits/update", `{"imageModel":null}`)
	if res.Status != 200 {
		t.Fatalf("clear-model update status = %d, want 200", res.Status)
	}
	assertMediaApproval(t, decodeUsageCreditsBody[MediaApprovalCreditsSetting](t, res),
		false, false, 7, nil, usageCreditsStrPtr(model80))

	// Empty update is a no-op returning the current setting (Bun parity).
	res = usageCreditsDispatch(t, router, "POST", "/v1/admin/host/media-approval-credits/update", `{}`)
	if res.Status != 200 {
		t.Fatalf("empty update status = %d, want 200", res.Status)
	}
	assertMediaApproval(t, decodeUsageCreditsBody[MediaApprovalCreditsSetting](t, res),
		false, false, 7, nil, usageCreditsStrPtr(model80))

	// Codec violations: 400 each, stored setting unchanged.
	invalids := []string{
		`{"credits":-1}`,
		`{"credits":100001}`,
		`{"credits":2.5}`,
		`{"credits":"7"}`,
		`{"credits":true}`,
		`{"credits":null}`,
		`{"agents":"yes"}`,
		`{"agents":null}`,
		`{"askWhenBlocked":1}`,
		`{"imageModel":"Bad_Model"}`,
		`{"imageModel":""}`,
		`{"imageModel":7}`,
		`{"videoModel":"` + strings.Repeat("a", 81) + `"}`,
		`{"credits":7,"bogus":1}`,
	}
	for _, body := range invalids {
		if res := usageCreditsDispatch(t, router, "POST", "/v1/admin/host/media-approval-credits/update", body); res.Status != 400 {
			t.Errorf("update %s status = %d, want 400", body, res.Status)
		}
	}
	assertMediaApproval(t, readMediaApproval(t, router), false, false, 7, nil, usageCreditsStrPtr(model80))

	// Boundary credits values are accepted.
	for _, credits := range []int{MediaApprovalCreditsMin, MediaApprovalCreditsMax} {
		body, _ := json.Marshal(map[string]int{"credits": credits})
		res := usageCreditsDispatch(t, router, "POST", "/v1/admin/host/media-approval-credits/update", string(body))
		if res.Status != 200 {
			t.Fatalf("boundary credits %d status = %d, want 200", credits, res.Status)
		}
		if got := decodeUsageCreditsBody[MediaApprovalCreditsSetting](t, res); got.Credits != credits {
			t.Fatalf("boundary credits %d stored = %d", credits, got.Credits)
		}
	}

	// Admin-only: a remote member peer gets 403 on both routes.
	ctx := context.Background()
	member := PeerContext{SessionID: "sess-1", MemberID: "member-1", Protocol: 10, Role: "member"}
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/host/media-approval-credits", member, json.RawMessage(`{}`)); res.Status != 403 {
		t.Fatalf("member settings status = %d, want 403", res.Status)
	}
	if res := router.DispatchPeer(ctx, "POST", "/v1/admin/host/media-approval-credits/update", member, json.RawMessage(`{"credits":1}`)); res.Status != 403 {
		t.Fatalf("member update status = %d, want 403", res.Status)
	}
}

func TestMediaApprovalCreditsStoreFileDecode(t *testing.T) {
	storeFor := func(t *testing.T, contents string) MediaApprovalCreditsSetting {
		t.Helper()
		path := filepath.Join(t.TempDir(), mediaApprovalCreditsPreferenceFile)
		if contents != "" {
			if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
				t.Fatalf("seed preference file: %v", err)
			}
		}
		return (&MediaApprovalCreditsStore{Path: path}).Load()
	}

	// Missing file: the Bun default.
	assertMediaApproval(t, storeFor(t, ""), true, true, 50, nil, nil)
	// Corrupt JSON: default.
	assertMediaApproval(t, storeFor(t, `{nope`), true, true, 50, nil, nil)
	// Wrong version: default.
	assertMediaApproval(t, storeFor(t, `{"version":2,"credits":9}`), true, true, 50, nil, nil)
	// Missing credits: default (credits is required in the file decode).
	assertMediaApproval(t, storeFor(t, `{"version":1,"agents":false}`), true, true, 50, nil, nil)
	// Out-of-range credits: default.
	assertMediaApproval(t, storeFor(t, `{"version":1,"credits":100001}`), true, true, 50, nil, nil)
	// Absent flags/models take the parse defaults (true/true/null).
	assertMediaApproval(t, storeFor(t, `{"version":1,"credits":9}`), true, true, 9, nil, nil)
	// Null flags read as true (the Bun ?? spelling); stored values win otherwise.
	assertMediaApproval(t, storeFor(t,
		`{"version":1,"credits":3,"agents":null,"askWhenBlocked":false,"imageModel":"magi-2","videoModel":null}`),
		true, false, 3, usageCreditsStrPtr("magi-2"), nil)
	// A malformed flag or model invalidates the whole file.
	assertMediaApproval(t, storeFor(t, `{"version":1,"credits":3,"agents":"yes"}`), true, true, 50, nil, nil)
	assertMediaApproval(t, storeFor(t, `{"version":1,"credits":3,"videoModel":"Bad"}`), true, true, 50, nil, nil)
}
