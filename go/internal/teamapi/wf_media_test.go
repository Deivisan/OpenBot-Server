package teamapi

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/files"
)

// Hermetic coverage for WithWfMediaCapabilities (lane wf_media):
// fakes for the catalog/credit/accounts seams, the real builtin
// fixed catalog, and a real *files.Store behind the keeper.
// Zero network, zero real userData.

// --- fakes ------------------------------------------------------------------

type wfMediaFakeCatalog struct {
	models []WfMediaCatalogModel
	price  *float64
	err    error
	gotReq WfMediaPriceRequest
}

func (f *wfMediaFakeCatalog) WfMediaCatalog(_ context.Context, _ string) ([]WfMediaCatalogModel, error) {
	return f.models, f.err
}

func (f *wfMediaFakeCatalog) WfMediaPrice(_ context.Context, req WfMediaPriceRequest) (*float64, error) {
	f.gotReq = req
	return f.price, f.err
}

type wfMediaFakeCredit struct {
	models      []WfMediaCatalogModel
	unavailable []WfMediaUnavailableModel
	balance     *WfMediaBalance
	available   bool
}

func (f *wfMediaFakeCredit) WfMediaCreditCatalog(_ context.Context) ([]WfMediaCatalogModel, []WfMediaUnavailableModel, error) {
	return f.models, f.unavailable, nil
}

func (f *wfMediaFakeCredit) WfMediaCreditBalance(_ context.Context) (*WfMediaBalance, error) {
	return f.balance, nil
}

func (f *wfMediaFakeCredit) WfMediaCreditAvailable() bool { return f.available }

type wfMediaFakeAccounts struct {
	providers WfMediaProviders
	credits   WfMediaCredits
	only      string
}

func (f *wfMediaFakeAccounts) WfMediaProviders() WfMediaProviders { return f.providers }

func (f *wfMediaFakeAccounts) WfMediaCredits(_ context.Context, only string) (WfMediaCredits, error) {
	f.only = only
	return f.credits, nil
}

func wfMediaStrPtr(value string) *string { return &value }
func wfMediaIntPtr(value int64) *int64   { return &value }
func wfMediaFloatPtr(value float64) *float64 {
	return &value
}

func wfMediaRouter(t *testing.T, deps WfMediaDeps) *Router {
	t.Helper()
	router := NewRouter(newFakeStore(), "test")
	router.WithWfMediaCapabilities(deps)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	return router
}

func wfMediaDispatch(t *testing.T, router *Router, path, body string) Result {
	t.Helper()
	return router.Dispatch(context.Background(), "POST", path, json.RawMessage(body))
}

func wfMediaAnnouncedSet(router *Router) map[string]bool {
	out := map[string]bool{}
	for _, name := range router.Capabilities() {
		out[name] = true
	}
	return out
}

func wfMediaErrorMessage(t *testing.T, result Result) string {
	t.Helper()
	body := workflowBody(t, result)
	errobj, _ := body["error"].(map[string]any)
	message, _ := errobj["message"].(string)
	return message
}

// --- unwired: honest empty, nothing announced --------------------------------

func TestWfMediaUnwiredHonestEmpty(t *testing.T) {
	router := wfMediaRouter(t, WfMediaDeps{})
	announced := wfMediaAnnouncedSet(router)
	for _, name := range []string{
		WfMediaCatalogCapability, WfMediaCreditCapability, WfMediaCreditUnavailableCapability,
		WfMediaSunraCapability, WfMediaHiggsfieldCapability, WfMediaServiceAccountCapability,
		WfMediaCapability, WfMediaAccountCapability, WfMediaClipsCapability,
		WfMediaSizeCapability, WfMediaTransparentCapability, RoutExtVideoGenerationCapability,
	} {
		if announced[name] {
			t.Errorf("%s announced without a producer", name)
		}
		def := whatsappCapsDef(t, router, name)
		if def.Announced {
			t.Errorf("def %s marked announced", name)
		}
	}

	emptyModels := []struct {
		path string
		key  string
	}{
		{WfMediaCatalogRoute, "models"},
		{WfMediaCreditCatalogRoute, "models"},
		{WfMediaCreditUnavailableRoute, "models"},
	}
	for _, tc := range emptyModels {
		res := wfMediaDispatch(t, router, tc.path, `{}`)
		if res.Status != 200 {
			t.Fatalf("%s: status %d, want 200", tc.path, res.Status)
		}
		body := workflowBody(t, res)
		list, ok := body[tc.key].([]any)
		if !ok || len(list) != 0 {
			t.Fatalf("%s: %s = %v, want []", tc.path, tc.key, body[tc.key])
		}
	}

	res := wfMediaDispatch(t, router, WfMediaPriceRoute,
		`{"model":"sunra-x","kind":"image","aspect":"1:1","duration":6,"resolution":null,"transparent":false}`)
	if res.Status != 200 || workflowBody(t, res)["credits"] != nil {
		t.Fatalf("price unwired: status %d body %v, want {credits: null}", res.Status, res.Body)
	}

	for path, key := range map[string]string{
		WfMediaCreditCreditsRoute:       "openbot",
		WfMediaSunraProvidersRoute:      "sunra",
		WfMediaSunraCreditsRoute:        "sunra",
		WfMediaHiggsfieldProvidersRoute: "higgsfield",
		WfMediaHiggsfieldCreditsRoute:   "higgsfield",
	} {
		res := wfMediaDispatch(t, router, path, `{}`)
		if res.Status != 200 {
			t.Fatalf("%s: status %d, want 200", path, res.Status)
		}
		value := workflowBody(t, res)[key]
		wantFalse := strings.HasSuffix(path, "providers")
		if wantFalse && value != false {
			t.Fatalf("%s: %s = %v, want false", path, key, value)
		}
		if !wantFalse && value != nil {
			t.Fatalf("%s: %s = %v, want null", path, key, value)
		}
	}

	for _, path := range []string{WfMediaServiceAccountsRoute, WfMediaServiceCreditsRoute} {
		res := wfMediaDispatch(t, router, path, `{}`)
		if res.Status != 200 {
			t.Fatalf("%s: status %d, want 200", path, res.Status)
		}
		list, ok := workflowBody(t, res)["accounts"].([]any)
		if !ok || len(list) != 0 {
			t.Fatalf("%s: accounts = %v, want []", path, res.Body)
		}
	}

	// Non-empty bodies on the empty-body routes are invalid.
	if res := wfMediaDispatch(t, router, WfMediaCatalogRoute, `{"x":1}`); res.Status != 400 {
		t.Fatalf("catalog with body: status %d, want 400", res.Status)
	}

	// Keep-picture without a keeper: honest 400 unsupported.
	res = wfMediaDispatch(t, router, WfMediaKeepPictureRoute, `{"draftId":"abc"}`)
	if res.Status != 400 || !strings.Contains(wfMediaErrorMessage(t, res), "cannot run image") {
		t.Fatalf("keep-picture unwired: status %d body %v", res.Status, res.Body)
	}
}

// --- builtin catalog ---------------------------------------------------------

func TestWfMediaBuiltinCatalogAnnounces(t *testing.T) {
	if WfMediaCatalogCapability != "workflows-media-catalog-v1" ||
		WfMediaCapability != "workflows-media-v1" ||
		RoutExtVideoGenerationCapability != "video-generation-v1" {
		t.Fatalf("capability names drifted: %q %q %q",
			WfMediaCatalogCapability, WfMediaCapability, RoutExtVideoGenerationCapability)
	}
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithWfMediaCapabilities(WfMediaDeps{Catalog: WfMediaBuiltinCatalogSource{}})
	if !reflect.DeepEqual(announced, []string{WfMediaCatalogCapability}) {
		t.Fatalf("announced = %v, want [%s]", announced, WfMediaCatalogCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !wfMediaAnnouncedSet(router)[WfMediaCatalogCapability] {
		t.Fatal("catalog capability not in Capabilities()")
	}
	// Idempotent: a second attach returns the same announcement.
	again := router.WithWfMediaCapabilities(WfMediaDeps{})
	if !reflect.DeepEqual(again, announced) {
		t.Fatalf("second attach announced = %v, want %v", again, announced)
	}
	if got := whatsappCapsDefCount(router, WfMediaCatalogCapability); got != 1 {
		t.Fatalf("catalog defs = %d, want 1", got)
	}

	res := wfMediaDispatch(t, router, WfMediaCatalogRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("catalog: status %d body %v", res.Status, res.Body)
	}
	raw, _ := json.Marshal(res.Body)
	var decoded struct {
		Models []WfMediaCatalogModel `json:"models"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	if len(decoded.Models) == 0 {
		t.Fatal("builtin catalog is empty")
	}
	byID := map[string]WfMediaCatalogModel{}
	for _, model := range decoded.Models {
		byID[model.ID] = model
		if model.Provider != "sunra" && model.Provider != "higgsfield" {
			t.Fatalf("model %s provider %q, want service provider", model.ID, model.Provider)
		}
		if len(model.Kinds) != 1 {
			t.Fatalf("model %s kinds = %v, want single fixed kind", model.ID, model.Kinds)
		}
		for _, aspect := range model.Aspects {
			if !wfMediaV1Aspects[aspect] {
				t.Fatalf("model %s aspect %q outside the v1 set", model.ID, aspect)
			}
		}
	}
	nano, ok := byID["sunra-nano-banana-pro"]
	if !ok {
		t.Fatalf("sunra-nano-banana-pro missing from %v", byID)
	}
	if nano.ProviderModel != "nano-banana-pro" || !reflect.DeepEqual(nano.Resolutions, []string{"1K", "2K", "4K"}) {
		t.Fatalf("nano = %+v", nano)
	}
	veo := byID["sunra-veo-3.1"]
	if !reflect.DeepEqual(veo.Durations, []int64{4, 6, 8}) {
		t.Fatalf("veo durations = %v, want [4 6 8]", veo.Durations)
	}
	gpt := byID["higgsfield-gpt_image_2_6"]
	if !gpt.Transparent {
		t.Fatalf("higgsfield-gpt_image_2_6 transparent = false, want true: %+v", gpt)
	}
	// The v1 wire carries no options/inputs/modes keys.
	if strings.Contains(string(raw), `"options"`) || strings.Contains(string(raw), `"inputs"`) {
		t.Fatalf("v1 catalog leaks v2 fields: %s", raw)
	}

	// The builtin source never quotes (no sign-in).
	res = wfMediaDispatch(t, router, WfMediaPriceRoute,
		`{"model":"sunra-nano-banana-pro","kind":"image","aspect":"16:9","duration":6,"resolution":"2K","transparent":true}`)
	if res.Status != 200 || workflowBody(t, res)["credits"] != nil {
		t.Fatalf("builtin price: status %d body %v, want {credits: null}", res.Status, res.Body)
	}
}

// --- fake catalog: v1 filtering + price validation ---------------------------

func TestWfMediaCatalogFilteringAndPrice(t *testing.T) {
	fake := &wfMediaFakeCatalog{
		price: wfMediaFloatPtr(12.5),
		models: []WfMediaCatalogModel{
			{ID: "openbot-x", Provider: "openbot", ProviderModel: "x", Name: "X", Maker: "M",
				Kinds: []string{"image"}, Aspects: []string{"1:1"}},
			{ID: "sunra-wide", Provider: "sunra", ProviderModel: "wide", Name: "Wide", Maker: "S",
				Kinds: []string{"image"}, Aspects: []string{"21:9", "16:9"},
				Options: []WfMediaOption{{Name: "audio", Kind: "switch", Values: []string{"on", "off"}, Default: "on"}}},
			{ID: "higgsfield-only21", Provider: "higgsfield", ProviderModel: "y", Name: "Y", Maker: "H",
				Kinds: []string{"video"}, Aspects: []string{"3:4"}},
		},
	}
	router := wfMediaRouter(t, WfMediaDeps{Catalog: fake})

	res := wfMediaDispatch(t, router, WfMediaCatalogRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("catalog: status %d", res.Status)
	}
	raw, _ := json.Marshal(res.Body)
	var decoded struct {
		Models []WfMediaCatalogModel `json:"models"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(decoded.Models) != 1 || decoded.Models[0].ID != "sunra-wide" {
		t.Fatalf("filtered models = %+v, want only sunra-wide", decoded.Models)
	}
	if !reflect.DeepEqual(decoded.Models[0].Aspects, []string{"16:9"}) {
		t.Fatalf("aspects = %v, want [16:9]", decoded.Models[0].Aspects)
	}
	if decoded.Models[0].Options != nil {
		t.Fatalf("v1 model carries options: %+v", decoded.Models[0])
	}

	res = wfMediaDispatch(t, router, WfMediaPriceRoute,
		`{"model":"sunra-wide","kind":"image","aspect":"21:9","duration":0,"resolution":null,"transparent":true,"options":[{"name":"audio","value":"off"}]}`)
	if res.Status != 200 {
		t.Fatalf("price: status %d body %v", res.Status, res.Body)
	}
	if got := workflowBody(t, res)["credits"]; got != float64(12.5) {
		t.Fatalf("credits = %v, want 12.5", got)
	}
	if fake.gotReq.Model != "sunra-wide" || fake.gotReq.Resolution != nil || !fake.gotReq.Transparent ||
		len(fake.gotReq.Options) != 1 || fake.gotReq.Options[0].Value != "off" {
		t.Fatalf("seam request = %+v", fake.gotReq)
	}

	invalid := []struct {
		name string
		body string
	}{
		{"missing transparent", `{"model":"m","kind":"image","aspect":"1:1","duration":6,"resolution":null}`},
		{"bad kind", `{"model":"m","kind":"audio","aspect":"1:1","duration":6,"resolution":null,"transparent":false}`},
		{"bad aspect", `{"model":"m","kind":"image","aspect":"2:1","duration":6,"resolution":null,"transparent":false}`},
		{"negative duration", `{"model":"m","kind":"image","aspect":"1:1","duration":-1,"resolution":null,"transparent":false}`},
		{"fractional duration", `{"model":"m","kind":"image","aspect":"1:1","duration":1.5,"resolution":null,"transparent":false}`},
		{"long resolution", `{"model":"m","kind":"image","aspect":"1:1","duration":6,"resolution":"12345678901234567","transparent":false}`},
		{"non-bool transparent", `{"model":"m","kind":"image","aspect":"1:1","duration":6,"resolution":null,"transparent":"yes"}`},
		{"extra key", `{"model":"m","kind":"image","aspect":"1:1","duration":6,"resolution":null,"transparent":false,"x":1}`},
		{"bad option value", `{"model":"m","kind":"image","aspect":"1:1","duration":6,"resolution":null,"transparent":false,"options":[{"name":"audio"}]}`},
		{"empty model", `{"model":"","kind":"image","aspect":"1:1","duration":6,"resolution":null,"transparent":false}`},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			res := wfMediaDispatch(t, router, WfMediaPriceRoute, tc.body)
			if res.Status != 400 {
				t.Fatalf("status %d body %v, want 400", res.Status, res.Body)
			}
			if message := wfMediaErrorMessage(t, res); message != wfMediaPriceInvalidText {
				t.Fatalf("message = %q, want %q", message, wfMediaPriceInvalidText)
			}
		})
	}

	// A seam failure surfaces as host_error, not a fabricated price.
	failing := wfMediaRouter(t, WfMediaDeps{Catalog: &wfMediaFakeCatalog{err: errors.New("boom")}})
	res = wfMediaDispatch(t, failing, WfMediaCatalogRoute, `{}`)
	if res.Status != 500 {
		t.Fatalf("catalog seam error: status %d, want 500", res.Status)
	}
}

// --- credit + accounts seams -------------------------------------------------

func TestWfMediaCreditAndAccountsSeams(t *testing.T) {
	quota := wfMediaIntPtr(90)
	credit := &wfMediaFakeCredit{
		models: []WfMediaCatalogModel{
			{ID: "openbot-vid", Provider: "openbot", ProviderModel: "vid", Name: "Vid", Maker: "OpenBot",
				Kinds: []string{"video"}, Aspects: []string{"21:9"}, Durations: []int64{5},
				Options: []WfMediaOption{{Name: "audio", Kind: "switch", Values: []string{"on", "off"}, Default: "on"}},
				Inputs:  []string{"frames"}},
		},
		unavailable: []WfMediaUnavailableModel{{ID: "openbot-old", Name: "Old", Kinds: []string{"image"}}},
		balance:     &WfMediaBalance{Available: 42, Quota: quota},
		available:   true,
	}
	accounts := &wfMediaFakeAccounts{
		providers: WfMediaProviders{
			Sunra: true, Higgsfield: false,
			Accounts: []WfMediaServiceAccount{
				{Provider: "sunra", ID: "acc1", Name: wfMediaStrPtr("Main")},
				{Provider: "higgsfield", ID: "acc2", Name: nil},
			},
		},
		credits: WfMediaCredits{
			Sunra: &WfMediaBalance{Available: 7, Quota: nil},
			Accounts: []WfMediaServiceAccountCredits{
				{Provider: "sunra", ID: "acc1", Name: wfMediaStrPtr("Main"), Credits: &WfMediaBalance{Available: 7}},
				{Provider: "higgsfield", ID: "acc2", Credits: nil},
			},
		},
	}
	router := NewRouter(newFakeStore(), "test")
	announced := router.WithWfMediaCapabilities(WfMediaDeps{Credit: credit, Accounts: accounts})
	want := []string{
		WfMediaCreditCapability, WfMediaCreditUnavailableCapability,
		WfMediaSunraCapability, WfMediaHiggsfieldCapability, WfMediaServiceAccountCapability,
	}
	if !reflect.DeepEqual(announced, want) {
		t.Fatalf("announced = %v, want %v", announced, want)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	res := wfMediaDispatch(t, router, WfMediaCreditCatalogRoute, `{}`)
	if res.Status != 200 {
		t.Fatalf("credit catalog: status %d", res.Status)
	}
	raw, _ := json.Marshal(res.Body)
	var catalog struct {
		Models []WfMediaCatalogModel `json:"models"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatalf("decode credit catalog: %v", err)
	}
	if len(catalog.Models) != 1 || len(catalog.Models[0].Options) != 1 ||
		!reflect.DeepEqual(catalog.Models[0].Inputs, []string{"frames"}) {
		t.Fatalf("credit models = %+v", catalog.Models)
	}

	res = wfMediaDispatch(t, router, WfMediaCreditUnavailableRoute, `{}`)
	body := workflowBody(t, res)
	unavailable, _ := body["models"].([]any)
	if len(unavailable) != 1 {
		t.Fatalf("unavailable = %v, want one row", body["models"])
	}

	res = wfMediaDispatch(t, router, WfMediaCreditCreditsRoute, `{}`)
	balance, _ := workflowBody(t, res)["openbot"].(map[string]any)
	if balance["available"] != float64(42) || balance["quota"] != float64(90) {
		t.Fatalf("openbot balance = %v", balance)
	}

	res = wfMediaDispatch(t, router, WfMediaSunraProvidersRoute, `{}`)
	if workflowBody(t, res)["sunra"] != true {
		t.Fatalf("sunra providers = %v", res.Body)
	}
	res = wfMediaDispatch(t, router, WfMediaHiggsfieldProvidersRoute, `{}`)
	if workflowBody(t, res)["higgsfield"] != false {
		t.Fatalf("higgsfield providers = %v", res.Body)
	}
	if accounts.only != "" && accounts.only != "sunra" && accounts.only != "higgsfield" {
		t.Fatalf("seam only = %q", accounts.only)
	}

	res = wfMediaDispatch(t, router, WfMediaSunraCreditsRoute, `{}`)
	sunraBalance, _ := workflowBody(t, res)["sunra"].(map[string]any)
	if sunraBalance["available"] != float64(7) || sunraBalance["quota"] != nil {
		t.Fatalf("sunra balance = %v", sunraBalance)
	}
	if accounts.only != "sunra" {
		t.Fatalf("sunra credits seam only = %q, want sunra", accounts.only)
	}

	res = wfMediaDispatch(t, router, WfMediaServiceAccountsRoute, `{}`)
	list, _ := workflowBody(t, res)["accounts"].([]any)
	if len(list) != 2 {
		t.Fatalf("service accounts = %v, want 2 rows", list)
	}

	res = wfMediaDispatch(t, router, WfMediaServiceCreditsRoute, `{}`)
	list, _ = workflowBody(t, res)["accounts"].([]any)
	if len(list) != 2 {
		t.Fatalf("service credits = %v, want 2 rows", list)
	}
	second, _ := list[1].(map[string]any)
	if second["credits"] != nil {
		t.Fatalf("unread account credits = %v, want null", second["credits"])
	}
}

// --- keep-picture over the files store ---------------------------------------

func TestWfMediaKeepPictureFilesKeeper(t *testing.T) {
	store := files.New(t.TempDir())
	pictureID := saveExtrasAttachment(t, store, "pic.png", "image/png", []byte("not really a png"))
	textID := saveExtrasAttachment(t, store, "note.txt", "text/plain", []byte("hello"))
	clipID := saveExtrasAttachment(t, store, "clip.mp4", "video/mp4", []byte("fake mp4"))

	router := NewRouter(newFakeStore(), "test")
	announced := router.WithWfMediaCapabilities(WfMediaDeps{
		Keeper: WfMediaFilesKeeper{Files: store},
	})
	if !reflect.DeepEqual(announced, []string{WfMediaCapability}) {
		t.Fatalf("announced = %v, want [%s]", announced, WfMediaCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	res := wfMediaDispatch(t, router, WfMediaKeepPictureRoute, `{"draftId":"`+pictureID+`"}`)
	if res.Status != 200 {
		t.Fatalf("keep picture: status %d body %v", res.Status, res.Body)
	}
	if got := workflowBody(t, res)["fileId"]; got != pictureID {
		t.Fatalf("fileId = %v, want the draft id %s (Go single-record store)", got, pictureID)
	}

	// Clips ride WORKFLOW_ASSET_TYPES in Bun keepPicture.
	res = wfMediaDispatch(t, router, WfMediaKeepPictureRoute, `{"draftId":"`+clipID+`"}`)
	if res.Status != 200 {
		t.Fatalf("keep clip: status %d body %v", res.Status, res.Body)
	}

	res = wfMediaDispatch(t, router, WfMediaKeepPictureRoute, `{"draftId":"`+textID+`"}`)
	if res.Status != 400 || !strings.Contains(wfMediaErrorMessage(t, res), "MP4 or MOV") {
		t.Fatalf("keep text: status %d body %v, want asset-type 400", res.Status, res.Body)
	}

	res = wfMediaDispatch(t, router, WfMediaKeepPictureRoute, `{"draftId":"no-such-draft"}`)
	if res.Status != 400 || !strings.Contains(wfMediaErrorMessage(t, res), "no longer on the server") {
		t.Fatalf("keep missing: status %d body %v, want picture-missing 400", res.Status, res.Body)
	}

	for name, body := range map[string]string{
		"missing field": `{}`,
		"extra key":     `{"draftId":"x","extra":1}`,
		"empty id":      `{"draftId":""}`,
		"non-string id": `{"draftId":3}`,
	} {
		t.Run(name, func(t *testing.T) {
			res := wfMediaDispatch(t, router, WfMediaKeepPictureRoute, body)
			if res.Status != 400 {
				t.Fatalf("status %d body %v, want 400", res.Status, res.Body)
			}
		})
	}
}

// --- markers never announce ---------------------------------------------------

func TestWfMediaMarkersStayUnannounced(t *testing.T) {
	store := files.New(t.TempDir())
	router := NewRouter(newFakeStore(), "test")
	router.WithWfMediaCapabilities(WfMediaDeps{
		Catalog:  WfMediaBuiltinCatalogSource{},
		Credit:   &wfMediaFakeCredit{available: true},
		Accounts: &wfMediaFakeAccounts{},
		Keeper:   WfMediaFilesKeeper{Files: store},
	})
	announced := wfMediaAnnouncedSet(router)
	for _, name := range []string{
		WfMediaAccountCapability, WfMediaClipsCapability, WfMediaSizeCapability,
		WfMediaTransparentCapability, RoutExtVideoGenerationCapability,
	} {
		if announced[name] {
			t.Errorf("marker %s announced without an executable producer", name)
		}
		whatsappCapsDef(t, router, name)
	}
	for _, name := range wfMediaRoutedOrder {
		if !announced[name] {
			t.Errorf("routed %s not announced with every seam wired", name)
		}
	}
}
