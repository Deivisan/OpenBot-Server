package teamapi

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// crmEmailRouter builds a router with CRM + email attached
// over a temp dir (SQLite + JSON files), hermetically: fake
// DNS and a fake HTTP transport for detect.
func crmEmailRouter(t *testing.T) (*Router, string, *int, *int) {
	t.Helper()
	return crmEmailRouterAt(t, "")
}

type fakeEmailDNS struct {
	mx    []*net.MX
	mxErr error
	srv   map[string][]*net.SRV
}

func (f fakeEmailDNS) LookupMX(ctx context.Context, name string) ([]*net.MX, error) {
	return f.mx, f.mxErr
}

func (f fakeEmailDNS) LookupSRV(ctx context.Context, service, proto, name string) (string, []*net.SRV, error) {
	if records, ok := f.srv[service]; ok {
		return "", records, nil
	}
	return "", nil, &net.DNSError{Err: "no such host", Name: name}
}

type fakeRoundTripper struct {
	status int
	body   string
	header http.Header
}

func (f fakeRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	header := f.header
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{
		StatusCode: f.status,
		Body:       io.NopCloser(strings.NewReader(f.body)),
		Header:     header,
		Request:    req,
	}, nil
}

func crmEmailRouterAt(t *testing.T, accountFile string) (*Router, string, *int, *int) {
	t.Helper()
	dir := t.TempDir()
	if accountFile != "" {
		if err := os.WriteFile(filepath.Join(dir, EmailAccountsFile), []byte(accountFile), 0o644); err != nil {
			t.Fatalf("write accounts fixture: %v", err)
		}
	}
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	crmStore, err := NewCrmStore(db, dir)
	if err != nil {
		t.Fatalf("NewCrmStore: %v", err)
	}
	emailStore, err := LoadEmailStore(dir)
	if err != nil {
		t.Fatalf("LoadEmailStore: %v", err)
	}
	crmChanged, emailChanged := 0, 0
	router := NewRouter(newFakeStore(), "test")
	router.WithCrmEmail(CrmEmailDeps{
		Crm:            crmStore,
		Email:          emailStore,
		OnCrmChanged:   func() { crmChanged++ },
		OnEmailChanged: func() { emailChanged++ },
		Now: func() time.Time {
			return time.UnixMilli(1_700_000_000_000).UTC()
		},
		DNS:        fakeEmailDNS{mxErr: &net.DNSError{Err: "no such host"}},
		HTTPClient: &http.Client{Transport: fakeRoundTripper{status: 404}},
	})
	return router, dir, &crmChanged, &emailChanged
}

// crmEmailCall dispatches and decodes the JSON body into a map.
func crmEmailCall(t *testing.T, router *Router, path, body string) (int, map[string]any) {
	t.Helper()
	result := router.Dispatch(context.Background(), "POST", path, json.RawMessage(body))
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal body %s: %v", raw, err)
	}
	return result.Status, decoded
}

func crmEmailCallPeer(t *testing.T, router *Router, peer PeerContext, path, body string) (int, map[string]any) {
	t.Helper()
	result := router.DispatchPeer(context.Background(), "POST", path, peer, json.RawMessage(body))
	raw, err := json.Marshal(result.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal body %s: %v", raw, err)
	}
	return result.Status, decoded
}

func crmEmailOK(t *testing.T, path string, status int, body map[string]any) {
	t.Helper()
	if status != 200 {
		t.Fatalf("%s: status %d body %v, want 200", path, status, body)
	}
}

func TestCrmEmailAnnouncements(t *testing.T) {
	router, _, _, _ := crmEmailRouter(t)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := map[string]bool{}
	for _, name := range router.Capabilities() {
		announced[name] = true
	}
	for _, want := range []string{EmailTemplatesCapability, EmailSignatureCardsCapability} {
		if !announced[want] {
			t.Fatalf("capabilities: %s not announced (got %v)", want, router.Capabilities())
		}
	}
	for _, unwanted := range []string{CrmCapability, EmailCapability, EmailDraftsCapability} {
		if announced[unwanted] {
			t.Fatalf("capabilities: %s announced with deferred routes", unwanted)
		}
	}
}

func TestCrmRoundTrip(t *testing.T) {
	router, _, crmChanged, _ := crmEmailRouter(t)

	status, body := crmEmailCall(t, router, CrmOverviewRoute, `{}`)
	crmEmailOK(t, "overview", status, body)
	statuses, _ := body["statuses"].([]any)
	if len(statuses) != 3 {
		t.Fatalf("overview statuses: %v, want the 3 built-ins", body["statuses"])
	}
	if first := statuses[0].(map[string]any); first["id"] != "lead" {
		t.Fatalf("first status: %v, want lead", first)
	}
	if body["tags"] == nil || body["sources"] == nil {
		t.Fatalf("overview missing tags/sources: %v", body)
	}

	// Admin gate: a remote member is refused before the handler.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: "member"}
	status, body = crmEmailCallPeer(t, router, member, CrmOverviewRoute, `{}`)
	if status != 403 {
		t.Fatalf("member overview: status %d body %v, want 403", status, body)
	}

	status, body = crmEmailCall(t, router, CrmSettingsRoute, `{}`)
	crmEmailOK(t, "settings", status, body)
	if body["enabled"] != false {
		t.Fatalf("settings: %v, want disabled", body)
	}
	status, body = crmEmailCall(t, router, CrmSetSettingsRoute, `{"enabled":true}`)
	crmEmailOK(t, "set-settings", status, body)
	if *crmChanged != 1 {
		t.Fatalf("crm changed events: %d, want 1", *crmChanged)
	}

	// Tag lifecycle.
	status, body = crmEmailCall(t, router, CrmApplyRoute, `{"kind":"tag-create","label":"vip"}`)
	crmEmailOK(t, "tag-create", status, body)
	tagID, _ := body["id"].(string)
	if tagID == "" {
		t.Fatalf("tag-create: %v, want id", body)
	}
	status, _ = crmEmailCall(t, router, CrmApplyRoute, `{"kind":"tag-create","label":"vip"}`)
	if status != 400 {
		t.Fatalf("duplicate tag-create: status %d, want 400", status)
	}

	// Customer + plan + payment flow.
	status, body = crmEmailCall(t, router, CrmApplyRoute,
		`{"kind":"customer-create","customer":{"name":"Acme","currency":"USD","tagIds":["`+tagID+`"]}}`)
	crmEmailOK(t, "customer-create", status, body)
	customerID, _ := body["id"].(string)
	if customerID == "" {
		t.Fatalf("customer-create: %v, want id", body)
	}

	oneCustomer := func() map[string]any {
		status, body := crmEmailCall(t, router, CrmCustomersRoute, `{}`)
		crmEmailOK(t, "customers", status, body)
		customers, _ := body["customers"].([]any)
		if len(customers) != 1 {
			t.Fatalf("customers: %v, want 1", body)
		}
		return customers[0].(map[string]any)
	}
	customer := oneCustomer()
	if customer["number"] != float64(1) || customer["revision"] != float64(1) {
		t.Fatalf("customer: %v, want number 1 revision 1", customer)
	}
	if tags, _ := customer["tagIds"].([]any); len(tags) != 1 || tags[0] != tagID {
		t.Fatalf("customer tagIds: %v, want [%s]", customer["tagIds"], tagID)
	}

	status, body = crmEmailCall(t, router, CrmApplyRoute,
		`{"kind":"plan-create","plan":{"customerId":"`+customerID+`","name":"Pro","amountMinor":1000,"every":"month","startsOn":"2026-01-15"}}`)
	crmEmailOK(t, "plan-create", status, body)
	customer = oneCustomer()
	if plans, _ := customer["plans"].([]any); len(plans) != 1 {
		t.Fatalf("plans: %v, want 1", customer["plans"])
	}
	if customer["openMinor"] != float64(1000) || customer["nextDueOn"] != "2026-01-15" {
		t.Fatalf("customer after plan: %v", customer)
	}

	status, body = crmEmailCall(t, router, CrmPaymentsRoute, `{"state":"open"}`)
	crmEmailOK(t, "payments open", status, body)
	payments, _ := body["payments"].([]any)
	if len(payments) != 1 {
		t.Fatalf("open payments: %v, want 1", body)
	}
	paymentID, _ := payments[0].(map[string]any)["id"].(string)

	status, body = crmEmailCall(t, router, CrmApplyRoute,
		`{"kind":"payment-paid","paymentIds":["`+paymentID+`"],"paidAt":"2026-01-16T10:00:00.000Z"}`)
	crmEmailOK(t, "payment-paid", status, body)
	customer = oneCustomer()
	if customer["paidMinor"] != float64(1000) {
		t.Fatalf("paidMinor: %v, want 1000", customer)
	}
	// The next monthly payment is generated on plan payment.
	if customer["openMinor"] != float64(1000) || customer["nextDueOn"] != "2026-02-15" {
		t.Fatalf("customer after paid: open %v next %v, want 1000/2026-02-15",
			customer["openMinor"], customer["nextDueOn"])
	}

	// Revision conflict, then a matching update.
	revision := int(customer["revision"].(float64))
	status, body = crmEmailCall(t, router, CrmApplyRoute,
		`{"kind":"customer-update","customerId":"`+customerID+`","patch":{"phone":"555"},"baseRevision":1}`)
	crmEmailOK(t, "customer-update conflict", status, body)
	if body["ok"] != false || body["conflict"] != "revision" {
		t.Fatalf("stale update: %v, want revision conflict", body)
	}
	status, body = crmEmailCall(t, router, CrmApplyRoute,
		`{"kind":"customer-update","customerId":"`+customerID+`","patch":{"phone":"555"},"baseRevision":`+itoa(revision)+`}`)
	crmEmailOK(t, "customer-update", status, body)
	if body["ok"] != true {
		t.Fatalf("matching update: %v, want ok", body)
	}
	customer = oneCustomer()
	if customer["phone"] != "555" {
		t.Fatalf("phone: %v, want 555", customer)
	}

	// Activity records the write history.
	status, body = crmEmailCall(t, router, CrmActivityRoute, `{"customerId":"`+customerID+`"}`)
	crmEmailOK(t, "activity", status, body)
	kinds := map[string]bool{}
	for _, item := range body["activity"].([]any) {
		kinds[item.(map[string]any)["kind"].(string)] = true
	}
	for _, want := range []string{"customer-created", "plan-created", "payment-paid", "field-changed"} {
		if !kinds[want] {
			t.Fatalf("activity kinds %v missing %s", kinds, want)
		}
	}

	// Unknown customer activity -> 404; invalid change -> 400;
	// deferred Stripe route -> honest 400.
	status, _ = crmEmailCall(t, router, CrmActivityRoute, `{"customerId":"nope"}`)
	if status != 404 {
		t.Fatalf("activity unknown: status %d, want 404", status)
	}
	status, _ = crmEmailCall(t, router, CrmApplyRoute, `{"kind":"bogus"}`)
	if status != 400 {
		t.Fatalf("bogus change: status %d, want 400", status)
	}
	status, _ = crmEmailCall(t, router, CrmSourceConnectRoute, `{"kind":"stripe","key":"sk_test_x"}`)
	if status != 400 {
		t.Fatalf("source-connect deferred: status %d, want 400", status)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	digits := []byte{}
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	if neg {
		return "-" + string(digits)
	}
	return string(digits)
}

const crmEmailAccountFixture = `{"version":1,"accounts":[` +
	`{"id":"acct-1","address":"ana@example.com","name":"Ana","hue":155,` +
	`"username":"ana@example.com",` +
	`"imap":{"host":"imap.example.com","port":993,"security":"tls"},` +
	`"smtp":{"host":"smtp.example.com","port":465,"security":"tls"},` +
	`"providerId":null,"savesSent":true,"aliases":[],"aliasesFound":true,` +
	`"catchAll":false,"secret":"c2VjcmV0"}]}`

func crmEmailEnable(t *testing.T, router *Router) {
	t.Helper()
	status, body := crmEmailCall(t, router, EmailSetSettingsRoute, `{"enabled":true}`)
	crmEmailOK(t, "email set-settings", status, body)
}

func crmEmailPNG1x1() string {
	header := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0, 0, 0, 13, 'I', 'H', 'D', 'R',
		0, 0, 0, 1, 0, 0, 0, 1,
		8, 6, 0, 0, 0,
	}
	return base64.StdEncoding.EncodeToString(header)
}

func TestEmailLocalSurfaces(t *testing.T) {
	router, _, _, emailChanged := crmEmailRouterAt(t, crmEmailAccountFixture)

	// Disabled gate: everything but settings answers 404.
	status, _ := crmEmailCall(t, router, EmailTemplatesRoute, `{}`)
	if status != 404 {
		t.Fatalf("templates while disabled: status %d, want 404", status)
	}
	status, body := crmEmailCall(t, router, EmailSettingsRoute, `{}`)
	crmEmailOK(t, "email settings", status, body)
	if body["enabled"] != false {
		t.Fatalf("email settings: %v, want disabled", body)
	}

	crmEmailEnable(t, router)
	if *emailChanged != 1 {
		t.Fatalf("email changed events: %d, want 1", *emailChanged)
	}

	// Overview shows the Bun-written account, folders empty.
	status, body = crmEmailCall(t, router, EmailOverviewRoute, `{}`)
	crmEmailOK(t, "overview", status, body)
	accounts, _ := body["accounts"].([]any)
	if len(accounts) != 1 {
		t.Fatalf("overview accounts: %v, want 1", body["accounts"])
	}
	account := accounts[0].(map[string]any)
	if account["address"] != "ana@example.com" || account["state"] != "ok" {
		t.Fatalf("overview account: %v", account)
	}
	if account["secret"] != nil {
		t.Fatalf("overview account leaks secret: %v", account)
	}
	if body["defaultAccountId"] != "acct-1" {
		t.Fatalf("defaultAccountId: %v, want acct-1", body["defaultAccountId"])
	}

	// Templates / signatures / cards / pictures.
	status, body = crmEmailCall(t, router, EmailSaveTemplateRoute,
		`{"id":null,"design":"card","color":"#aabbcc","logo":null,"picture":null,"name":"Hello","subject":"Hi","text":"Body"}`)
	crmEmailOK(t, "save-template", status, body)
	template, _ := body["template"].(map[string]any)
	if template["id"] == nil || template["updatedAt"] != float64(1_700_000_000_000) {
		t.Fatalf("saved template: %v", template)
	}
	status, body = crmEmailCall(t, router, EmailTemplatesRoute, `{}`)
	crmEmailOK(t, "templates", status, body)
	if templates, _ := body["templates"].([]any); len(templates) != 1 {
		t.Fatalf("templates: %v, want 1", body)
	}

	status, body = crmEmailCall(t, router, EmailSaveSignatureRoute,
		`{"id":null,"name":"Sig","text":"plain"}`)
	crmEmailOK(t, "save-signature", status, body)
	signatureID, _ := body["signature"].(map[string]any)["id"].(string)
	if signatureID == "" {
		t.Fatalf("save-signature: %v, want id", body)
	}

	status, body = crmEmailCall(t, router, EmailSaveSignatureCardRoute,
		`{"id":"`+signatureID+`","name":"Sig","card":{"color":"#112233","logo":null,`+
			`"fullName":"Ana","jobTitle":"CEO","lines":["Acme"],`+
			`"links":[{"label":"Site","url":"https://example.com"}]}}`)
	crmEmailOK(t, "save-signature-card", status, body)
	if text := body["signature"].(map[string]any)["text"]; text != "Ana\nCEO\nAcme\nSite: https://example.com" {
		t.Fatalf("card signature text: %q", text)
	}
	status, body = crmEmailCall(t, router, EmailSignatureCardsRoute, `{}`)
	crmEmailOK(t, "signature-cards", status, body)
	if cards, _ := body["cards"].([]any); len(cards) != 1 {
		t.Fatalf("cards: %v, want 1", body)
	}

	status, body = crmEmailCall(t, router, EmailAddPictureRoute,
		`{"type":"image/png","data":"`+crmEmailPNG1x1()+`"}`)
	crmEmailOK(t, "add-picture", status, body)
	picture, _ := body["picture"].(map[string]any)
	if picture["width"] != float64(1) || picture["height"] != float64(1) {
		t.Fatalf("picture: %v, want 1x1", picture)
	}
	pictureID, _ := picture["id"].(string)
	status, body = crmEmailCall(t, router, EmailPictureRoute, `{"id":"`+pictureID+`"}`)
	crmEmailOK(t, "picture", status, body)
	if body["type"] != "image/png" || body["data"] == nil {
		t.Fatalf("picture data: %v", body)
	}
	status, body = crmEmailCall(t, router, EmailAddPictureRoute,
		`{"type":"image/png","data":"AAAA"}`)
	crmEmailOK(t, "add-picture bad", status, body)
	if body["ok"] != false || body["error"] != "picture" {
		t.Fatalf("bad picture: %v, want picture error", body)
	}

	// Default signature requires the account to exist.
	status, body = crmEmailCall(t, router, EmailSetDefaultSignatureRoute,
		`{"accountId":"acct-1","signatureId":"`+signatureID+`"}`)
	crmEmailOK(t, "set-default-signature", status, body)
	if body["ok"] != true {
		t.Fatalf("set-default-signature: %v, want ok", body)
	}
	status, body = crmEmailCall(t, router, EmailSetDefaultSignatureRoute,
		`{"accountId":"acct-1","signatureId":"nope"}`)
	crmEmailOK(t, "set-default-signature unknown", status, body)
	if body["ok"] != false || body["error"] != "missing" {
		t.Fatalf("set-default-signature unknown: %v, want missing", body)
	}

	// Preference apply kinds are real and local.
	status, body = crmEmailCall(t, router, EmailApplyRoute, `{"kind":"tag-create","name":"Work","hue":120}`)
	crmEmailOK(t, "apply tag-create", status, body)
	tagID, _ := body["id"].(string)
	if !strings.HasPrefix(tagID, "$ob-work-") {
		t.Fatalf("tag id: %q, want $ob-work-…", tagID)
	}
	status, body = crmEmailCall(t, router, EmailApplyRoute, `{"kind":"tag-create","name":"Work","hue":10}`)
	crmEmailOK(t, "apply tag-create dup", status, body)
	if body["ok"] != false || body["error"] != "duplicate" {
		t.Fatalf("duplicate tag: %v, want duplicate", body)
	}
	status, body = crmEmailCall(t, router, EmailApplyRoute,
		`{"kind":"folder-order","accountId":"acct-1","paths":["INBOX","INBOX.Archive"]}`)
	crmEmailOK(t, "apply folder-order", status, body)
	if body["ok"] != true {
		t.Fatalf("folder-order: %v, want ok", body)
	}
	status, body = crmEmailCall(t, router, EmailOverviewRoute, `{}`)
	crmEmailOK(t, "overview after apply", status, body)
	order, _ := body["order"].(map[string]any)
	if folders, _ := order["folders"].([]any); len(folders) != 2 {
		t.Fatalf("overview order folders: %v, want 2", order)
	}

	// default-account is admin-only for remote members.
	member := PeerContext{SessionID: "s1", MemberID: "m1", Role: "member"}
	status, _ = crmEmailCallPeer(t, router, member, EmailApplyRoute,
		`{"kind":"default-account","accountId":"acct-1"}`)
	if status != 403 {
		t.Fatalf("member default-account: status %d, want 403", status)
	}
	status, body = crmEmailCall(t, router, EmailApplyRoute, `{"kind":"default-account","accountId":"acct-1"}`)
	crmEmailOK(t, "default-account", status, body)
	if body["ok"] != true || body["id"] != "acct-1" {
		t.Fatalf("default-account: %v, want ok acct-1", body)
	}

	// rule-set removal is local; setting a folder is deferred.
	status, body = crmEmailCall(t, router, EmailApplyRoute,
		`{"kind":"rule-set","accountId":"acct-1","address":"boss@example.com","folderPath":null}`)
	crmEmailOK(t, "rule-set remove", status, body)
	if body["ok"] != true {
		t.Fatalf("rule-set remove: %v, want ok", body)
	}
	status, body = crmEmailCall(t, router, EmailApplyRoute,
		`{"kind":"rule-set","accountId":"acct-1","address":"boss@example.com","folderPath":"INBOX.Archive"}`)
	crmEmailOK(t, "rule-set set deferred", status, body)
	if body["ok"] != false || body["error"] != "auth" {
		t.Fatalf("rule-set set: %v, want deferred auth", body)
	}
	// IMAP kinds are deferred with the requireAccess shape.
	status, body = crmEmailCall(t, router, EmailApplyRoute,
		`{"kind":"flags","accountId":"acct-1","refs":[{"folderPath":"INBOX","uid":1}],"seen":true}`)
	crmEmailOK(t, "apply flags deferred", status, body)
	if body["ok"] != false || body["error"] != "auth" {
		t.Fatalf("flags: %v, want deferred auth", body)
	}
	status, body = crmEmailCall(t, router, EmailApplyRoute,
		`{"kind":"flags","accountId":"ghost","refs":[{"folderPath":"INBOX","uid":1}],"seen":true}`)
	crmEmailOK(t, "apply flags missing account", status, body)
	if body["ok"] != false || body["error"] != "missing" {
		t.Fatalf("flags ghost: %v, want missing", body)
	}

	// List: unknown tag -> empty page; unknown account -> 404.
	status, body = crmEmailCall(t, router, EmailListRoute,
		`{"accountId":"acct-1","folderPath":"INBOX","tagId":"unknown-tag"}`)
	crmEmailOK(t, "list unknown tag", status, body)
	if threads, _ := body["threads"].([]any); len(threads) != 0 {
		t.Fatalf("list unknown tag: %v, want empty", body)
	}
	status, _ = crmEmailCall(t, router, EmailListRoute, `{"accountId":"ghost","folderPath":"INBOX"}`)
	if status != 404 {
		t.Fatalf("list ghost: status %d, want 404", status)
	}
	status, _ = crmEmailCall(t, router, EmailListRoute, `{"accountId":"acct-1","folderPath":"INBOX"}`)
	if status != 502 {
		t.Fatalf("list deferred: status %d, want 502", status)
	}

	// Send/drafts: honest IMAP/SMTP deferrals, never ok.
	sendBody := `{"accountId":"acct-1","from":"ana@example.com","to":["x@example.com"],` +
		`"cc":[],"subject":"Hi","text":"Body","replyTo":null}`
	status, body = crmEmailCall(t, router, EmailSendRoute, sendBody)
	crmEmailOK(t, "send deferred", status, body)
	if body["ok"] != false || body["error"] != "auth" {
		t.Fatalf("send: %v, want deferred auth", body)
	}
	status, body = crmEmailCall(t, router, EmailSendRoute,
		strings.Replace(sendBody, "ana@example.com", "stranger@example.com", 2))
	crmEmailOK(t, "send stranger", status, body)
	if body["ok"] != false || body["error"] != "missing" {
		t.Fatalf("send stranger: %v, want missing", body)
	}
	status, body = crmEmailCall(t, router, EmailSaveDraftRoute,
		`{"accountId":"acct-1","from":"ana@example.com","to":[],"cc":[],"subject":"","text":"draft","replyTo":null,"replaces":null}`)
	crmEmailOK(t, "save-draft deferred", status, body)
	if body["ok"] != false || body["error"] != "auth" {
		t.Fatalf("save-draft: %v, want deferred auth", body)
	}

	// enhance/suggest/attachment are declared-nil (honest 400).
	for _, route := range []string{EmailEnhanceRoute, EmailSuggestRoute, EmailAttachmentRoute} {
		status, _ = crmEmailCall(t, router, route, `{}`)
		if status != 400 {
			t.Fatalf("%s deferred: status %d, want 400", route, status)
		}
	}
}

func TestEmailAccountsLocalAndDeferred(t *testing.T) {
	router, _, _, _ := crmEmailRouterAt(t, crmEmailAccountFixture)
	crmEmailEnable(t, router)

	// add-account: duplicate is a real local refusal.
	status, body := crmEmailCall(t, router, EmailAddAccountRoute,
		`{"address":"ana@example.com","name":"Ana","username":"ana","password":"pw",`+
			`"imap":{"host":"imap.example.com","port":993,"security":"tls"},`+
			`"smtp":{"host":"smtp.example.com","port":465,"security":"tls"}}`)
	crmEmailOK(t, "add-account duplicate", status, body)
	if body["ok"] != false || body["error"] != "duplicate" {
		t.Fatalf("add duplicate: %v, want duplicate", body)
	}
	// New address: verification deferred, nothing saved.
	status, body = crmEmailCall(t, router, EmailAddAccountRoute,
		`{"address":"bob@example.com","name":"Bob","username":"bob","password":"pw",`+
			`"imap":{"host":"imap.example.com","port":993,"security":"tls"},`+
			`"smtp":{"host":"smtp.example.com","port":465,"security":"tls"}}`)
	crmEmailOK(t, "add-account deferred", status, body)
	if body["ok"] != false || body["error"] != "network" {
		t.Fatalf("add deferred: %v, want network", body)
	}
	status, body = crmEmailCall(t, router, EmailOverviewRoute, `{}`)
	crmEmailOK(t, "overview after deferred add", status, body)
	if accounts, _ := body["accounts"].([]any); len(accounts) != 1 {
		t.Fatalf("accounts after deferred add: %v, want still 1", body["accounts"])
	}

	// Local-only update (name/hue) writes through, secret kept.
	status, body = crmEmailCall(t, router, EmailUpdateAccountRoute,
		`{"accountId":"acct-1","name":"Ana Maria","hue":42}`)
	crmEmailOK(t, "update-account local", status, body)
	if body["ok"] != true {
		t.Fatalf("update local: %v, want ok", body)
	}
	account, _ := body["account"].(map[string]any)
	if account["name"] != "Ana Maria" || account["hue"] != float64(42) {
		t.Fatalf("updated account: %v", account)
	}
	// Server move without a password -> Bun's auth refusal.
	status, body = crmEmailCall(t, router, EmailUpdateAccountRoute,
		`{"accountId":"acct-1","imap":{"host":"imap.other.com","port":993,"security":"tls"}}`)
	crmEmailOK(t, "update-account moved", status, body)
	if body["ok"] != false || body["error"] != "auth" {
		t.Fatalf("update moved: %v, want auth", body)
	}
	// Password change needs re-verification -> deferred.
	status, body = crmEmailCall(t, router, EmailUpdateAccountRoute,
		`{"accountId":"acct-1","password":"newpw"}`)
	crmEmailOK(t, "update-account password", status, body)
	if body["ok"] != false || body["error"] != "network" {
		t.Fatalf("update password: %v, want deferred network", body)
	}
	// Unknown account -> missing.
	status, body = crmEmailCall(t, router, EmailUpdateAccountRoute,
		`{"accountId":"ghost","name":"X"}`)
	crmEmailOK(t, "update-account ghost", status, body)
	if body["ok"] != false || body["error"] != "missing" {
		t.Fatalf("update ghost: %v, want missing", body)
	}

	// Remove is a real local write.
	status, body = crmEmailCall(t, router, EmailRemoveAccountRoute, `{"accountId":"acct-1"}`)
	crmEmailOK(t, "remove-account", status, body)
	if body["ok"] != true {
		t.Fatalf("remove: %v, want ok", body)
	}
	status, body = crmEmailCall(t, router, EmailOverviewRoute, `{}`)
	crmEmailOK(t, "overview after remove", status, body)
	if accounts, _ := body["accounts"].([]any); len(accounts) != 0 {
		t.Fatalf("accounts after remove: %v, want 0", body["accounts"])
	}
	status, body = crmEmailCall(t, router, EmailRemoveAccountRoute, `{"accountId":"acct-1"}`)
	crmEmailOK(t, "remove-account again", status, body)
	if body["ok"] != false || body["error"] != "missing" {
		t.Fatalf("remove again: %v, want missing", body)
	}
}

func TestEmailDetectPresetsAndFallback(t *testing.T) {
	router, dir, _, _ := crmEmailRouter(t)
	_ = dir
	crmEmailEnable(t, router)

	// Preset path (no network): gmail domain.
	status, body := crmEmailCall(t, router, EmailDetectRoute, `{"address":"ana@gmail.com"}`)
	crmEmailOK(t, "detect gmail", status, body)
	if body["providerId"] != "gmail" || body["auth"] != "app-password" {
		t.Fatalf("detect gmail: %v", body)
	}
	imap, _ := body["imap"].(map[string]any)
	if imap["host"] != "imap.gmail.com" || imap["port"] != float64(993) {
		t.Fatalf("detect gmail imap: %v", imap)
	}
	helpURL, _ := body["helpUrl"].(string)
	if !strings.Contains(helpURL, "accounts.google.com/AccountChooser") {
		t.Fatalf("detect gmail helpUrl: %q, want AccountChooser", helpURL)
	}

	// Outlook regional domain pattern.
	status, body = crmEmailCall(t, router, EmailDetectRoute, `{"address":"a@hotmail.co.uk"}`)
	crmEmailOK(t, "detect outlook regional", status, body)
	if body["providerId"] != "outlook" {
		t.Fatalf("detect outlook: %v, want outlook", body)
	}

	// Unknown domain with fake DNS/HTTP failures -> NOTHING_FOUND.
	status, body = crmEmailCall(t, router, EmailDetectRoute, `{"address":"a@nowhere.example"}`)
	crmEmailOK(t, "detect nothing", status, body)
	if body["providerId"] != nil || body["imap"] != nil || body["auth"] != "password" {
		t.Fatalf("detect nothing: %v, want NOTHING_FOUND shape", body)
	}

	// Invalid address -> 400 before the gate would matter.
	status, _ = crmEmailCall(t, router, EmailDetectRoute, `{"address":"not-an-email"}`)
	if status != 400 {
		t.Fatalf("detect invalid: status %d, want 400", status)
	}
}

func TestEmailDetectMXPreset(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	crmStore, err := NewCrmStore(db, dir)
	if err != nil {
		t.Fatalf("NewCrmStore: %v", err)
	}
	emailStore, err := LoadEmailStore(dir)
	if err != nil {
		t.Fatalf("LoadEmailStore: %v", err)
	}
	router := NewRouter(newFakeStore(), "test")
	router.WithCrmEmail(CrmEmailDeps{
		Crm: crmStore, Email: emailStore,
		DNS: fakeEmailDNS{mx: []*net.MX{
			{Host: "smtp.mail.example.com.", Pref: 20},
			{Host: "aspmx.l.google.com.", Pref: 10},
		}},
		HTTPClient: &http.Client{Transport: fakeRoundTripper{status: 404}},
	})
	crmEmailEnable(t, router)
	status, body := crmEmailCall(t, router, EmailDetectRoute, `{"address":"a@company.example"}`)
	crmEmailOK(t, "detect mx", status, body)
	// Lowest MX priority host matches the google.com suffix.
	if body["providerId"] != "gmail" {
		t.Fatalf("detect mx: %v, want gmail preset via MX", body)
	}
}

func TestEmailAutoconfigParse(t *testing.T) {
	xml := `<?xml version="1.0" encoding="UTF-8"?>
<clientConfig version="1.1">
  <emailProvider id="example.com">
    <domain>example.com</domain>
    <incomingServer type="imap">
      <hostname>mail.%EMAILDOMAIN%</hostname>
      <port>993</port>
      <socketType>SSL</socketType>
      <username>%EMAILLOCALPART%</username>
    </incomingServer>
    <outgoingServer type="smtp">
      <hostname>smtp.example.com</hostname>
      <port>587</port>
      <socketType>STARTTLS</socketType>
    </outgoingServer>
  </emailProvider>
</clientConfig>`
	servers := emailParseAutoconfig(xml, "ana@example.com")
	if servers == nil {
		t.Fatal("autoconfig parse: nil, want servers")
	}
	if servers.imap.Host != "mail.example.com" || servers.imap.Security != "tls" {
		t.Fatalf("autoconfig imap: %+v", servers.imap)
	}
	if servers.smtp.Port != 587 || servers.smtp.Security != "starttls" {
		t.Fatalf("autoconfig smtp: %+v", servers.smtp)
	}
}
