package teamapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/extras"
	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// adminFixture builds a router with the admin routes attached over
// real temp-dir producers: agent a1 with a workspace folder skill and
// a local library skill, a vault, and the extras service.
func adminFixture(t *testing.T) (*Router, string, string) {
	t.Helper()
	userData := t.TempDir()
	workDir := t.TempDir()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"Rodin"}`)

	// Workspace folder skill for a1.
	skillDir := filepath.Join(workDir, "Agents", "a1", ".opencode", "skills", "my-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: my-skill\ndescription: My skill.\n---\n\nDo it.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Local library skill.
	localDir := filepath.Join(userData, "local-skills", "local-skill-11111111-1111-1111-1111-111111111111")
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "SKILL.md"), []byte("---\nname: local-one\ndescription: Local skill.\n---\n\nDo it locally.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, "revision.json"), []byte(`{"revision":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	v, err := vault.New(userData)
	if err != nil {
		t.Fatalf("vault.New: %v", err)
	}
	svc, warnings := extras.LoadService(userData)
	if len(warnings) != 0 {
		t.Fatalf("extras.LoadService warnings: %v", warnings)
	}
	svc.AgentExists = func(id string) bool { return id == "a1" }
	svc.KnownAgentIDs = []string{"a1"}
	svc.AgentSource = func(agentID string) (extras.TemplateAgent, bool) {
		if agentID != "a1" {
			return extras.TemplateAgent{}, false
		}
		return extras.TemplateAgent{ID: "a1", Name: "Rodin"}, true
	}

	router := NewRouter(store, "test")
	attached := router.AddAdminRoutes(AdminDeps{
		Store:   store,
		WorkDir: workDir,
		Skills: SkillsDeps{
			LibraryRoot: filepath.Join(userData, "local-skills"),
			HomeDir:     t.TempDir(),
			GitHub:      &skills.GitHubSource{Client: fakeGitHubClient{}},
			Learning:    &skills.LearningStore{Path: filepath.Join(userData, "openbot-skill-learning-v1.json")},
			Suggestions: &skills.SuggestionStore{Path: filepath.Join(userData, "openbot-skill-suggestions-v1.json")},
		},
		Vault:  v,
		Extras: svc,
	})
	router.WithVaultImport(v)
	if len(attached) == 0 {
		t.Fatal("AddAdminRoutes attached nothing")
	}
	return router, userData, workDir
}

// fakeGitHubClient serves one SKILL.md file for the GitHub read test.
type fakeGitHubClient struct{}

func (fakeGitHubClient) Do(req *http.Request) (*http.Response, error) {
	body := ""
	status := http.StatusOK
	switch {
	case strings.Contains(req.URL.String(), "/repos/o/r/contents/"):
		body = `[{"type":"file","name":"SKILL.md","path":"skills/foo/SKILL.md","download_url":"https://raw.githubusercontent.com/o/r/main/skills/foo/SKILL.md"}]`
	case strings.Contains(req.URL.String(), "raw.githubusercontent.com"):
		body = "---\nname: foo\ndescription: Foo skill.\n---\n\nDo the foo.\n"
	default:
		status = http.StatusNotFound
		body = `{"message":"not found"}`
	}
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     make(http.Header),
	}, nil
}

func decodeBody(t *testing.T, body any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func vaultItems(t *testing.T, result Result) []any {
	t.Helper()
	body := decodeBody(t, result.Body)
	items, ok := body["items"].([]any)
	if !ok {
		t.Fatalf("vault state has no items array: %v", result.Body)
	}
	return items
}

func TestAdminValidateAndCapabilities(t *testing.T) {
	router, _, _ := adminFixture(t)
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	announced := map[string]bool{}
	for _, cap := range router.Capabilities() {
		announced[cap] = true
	}
	for _, cap := range []string{
		"skill-library-v1", "skills-admin-v1", "skill-learning-v1",
		"skill-problems-v1", "skills-events-v1", "github-skills-v1",
		"vault-v1", "vault-v2", "vault-v3", "vault-v4",
		"dashboard-v1", "sidebar-pins-v1", "sidebar-folders-v1", "library-folders-v1",
	} {
		if !announced[cap] {
			t.Errorf("capability %q not announced: %v", cap, router.Capabilities())
		}
	}
	for _, cap := range []string{
		"agent-publish-v1", "agent-install-v1",
		"agent-import-v1", "hermes-import-v1",
	} {
		if announced[cap] {
			t.Errorf("capability %q announced, want unannounced", cap)
		}
	}
}

func TestAdminRoutes404BeforeAttach(t *testing.T) {
	router := NewRouter(threadFixture(), "test")
	for _, path := range []string{
		"/v1/admin/skills/list", "/v1/admin/vault/list",
	} {
		result := dispatch(t, router, "POST", path, `{}`)
		if result.Status != 404 {
			t.Errorf("%s status = %d, want 404 before attach", path, result.Status)
		}
	}
	for _, path := range []string{"/v1/dashboard", "/v1/sidebar-pins"} {
		result := dispatch(t, router, "GET", path, ``)
		if result.Status != 404 {
			t.Errorf("%s status = %d, want 404 before attach", path, result.Status)
		}
	}
}

func TestAdminSkillsListInstallSetEnabledUninstall(t *testing.T) {
	router, _, _ := adminFixture(t)

	listed := dispatch(t, router, "POST", "/v1/admin/skills/list", `{"agentId":"a1"}`)
	if listed.Status != 200 {
		t.Fatalf("list status = %d body %v, want 200", listed.Status, listed.Body)
	}
	var installed []map[string]any
	raw, _ := json.Marshal(listed.Body)
	if err := json.Unmarshal(raw, &installed); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(installed) != 1 || installed[0]["skillId"] != "workspace:my-skill" {
		t.Fatalf("list = %v, want one workspace:my-skill", listed.Body)
	}

	// Unknown agent answers 404.
	missing := dispatch(t, router, "POST", "/v1/admin/skills/list", `{"agentId":"nope"}`)
	if missing.Status != 404 {
		t.Errorf("unknown agent list status = %d, want 404", missing.Status)
	}

	installedRes := dispatch(t, router, "POST", "/v1/admin/skills/install", `{"agentId":"a1","skillId":"workspace:my-skill"}`)
	if installedRes.Status != 200 {
		t.Fatalf("install status = %d body %v, want 200", installedRes.Status, installedRes.Body)
	}
	body := decodeBody(t, installedRes.Body)
	if body["enabled"] != true {
		t.Errorf("install enabled = %v, want true", body["enabled"])
	}

	disabled := dispatch(t, router, "POST", "/v1/admin/skills/set-enabled", `{"agentId":"a1","skillId":"workspace:my-skill","enabled":false}`)
	if disabled.Status != 200 {
		t.Fatalf("set-enabled status = %d body %v, want 200", disabled.Status, disabled.Body)
	}
	if decodeBody(t, disabled.Body)["enabled"] != false {
		t.Errorf("set-enabled enabled = %v, want false", decodeBody(t, disabled.Body)["enabled"])
	}

	uninstalled := dispatch(t, router, "POST", "/v1/admin/skills/uninstall", `{"agentId":"a1","skillId":"workspace:my-skill"}`)
	if uninstalled.Status != 200 {
		t.Fatalf("uninstall status = %d body %v, want 200", uninstalled.Status, uninstalled.Body)
	}
	// A marketplace id the host cannot resolve answers an honest 400.
	market := dispatch(t, router, "POST", "/v1/admin/skills/install", `{"agentId":"a1","skillId":"marketplace:whatever"}`)
	if market.Status != 400 {
		t.Errorf("marketplace install status = %d, want 400", market.Status)
	}
}

func TestAdminSkillsLibrary(t *testing.T) {
	router, _, _ := adminFixture(t)

	// The library list is the skills package's union of the known
	// skills (workspace folder skills + home skills). Local bundles in
	// the root are NOT listed (Library.List never scans the root), so
	// the fixture's local skill does not appear here — see the
	// PERGUNTA in the lane report.
	listed := dispatch(t, router, "POST", "/v1/admin/skills/library/list", `{}`)
	if listed.Status != 200 {
		t.Fatalf("library list status = %d body %v, want 200", listed.Status, listed.Body)
	}
	body := decodeBody(t, listed.Body)
	skillsList, ok := body["skills"].([]any)
	if !ok || len(skillsList) != 1 {
		t.Fatalf("library list = %v, want 1 skill", listed.Body)
	}
	if skillsList[0].(map[string]any)["id"] != "workspace:my-skill" {
		t.Fatalf("library list = %v, want workspace:my-skill", listed.Body)
	}

	// Deleting an id that is not in the list answers 404.
	missing := dispatch(t, router, "POST", "/v1/admin/skills/library/delete", `{"skillIds":["workspace:nope"]}`)
	if missing.Status != 404 {
		t.Errorf("delete unknown status = %d, want 404", missing.Status)
	}
	// A local bundle still on disk deletes fine even though the list
	// never showed it.
	deletedLocal := dispatch(t, router, "POST", "/v1/admin/skills/library/delete", `{"skillIds":["local-skill-11111111-1111-1111-1111-111111111111"]}`)
	if deletedLocal.Status != 200 {
		t.Fatalf("delete local status = %d body %v, want 200", deletedLocal.Status, deletedLocal.Body)
	}
	again := dispatch(t, router, "POST", "/v1/admin/skills/library/list", `{}`)
	if len(decodeBody(t, again.Body)["skills"].([]any)) != 1 {
		t.Errorf("library list after local delete = %v, want 1 skill", again.Body)
	}
	deleted := dispatch(t, router, "POST", "/v1/admin/skills/library/delete", `{"skillIds":["workspace:my-skill"]}`)
	if deleted.Status != 200 {
		t.Fatalf("delete status = %d body %v, want 200", deleted.Status, deleted.Body)
	}
	empty := dispatch(t, router, "POST", "/v1/admin/skills/library/list", `{}`)
	if len(decodeBody(t, empty.Body)["skills"].([]any)) != 0 {
		t.Errorf("library list after delete = %v, want 0 skills", empty.Body)
	}
}

func TestAdminSkillsLearningAndSuggestions(t *testing.T) {
	router, _, _ := adminFixture(t)

	got := dispatch(t, router, "POST", "/v1/admin/host/skill-learning", `{}`)
	if got.Status != 200 {
		t.Fatalf("learning get status = %d body %v, want 200", got.Status, got.Body)
	}
	body := decodeBody(t, got.Body)
	if body["mode"] != "automatic" {
		t.Errorf("default mode = %v, want automatic", body["mode"])
	}
	if choices, ok := body["choices"].([]any); !ok || len(choices) != 3 {
		t.Errorf("choices = %v, want 3 modes", body["choices"])
	}
	updated := dispatch(t, router, "POST", "/v1/admin/host/skill-learning/update", `{"mode":"off"}`)
	if updated.Status != 200 || decodeBody(t, updated.Body)["mode"] != "off" {
		t.Fatalf("learning update = %d %v, want 200 off", updated.Status, updated.Body)
	}
	bad := dispatch(t, router, "POST", "/v1/admin/host/skill-learning/update", `{"mode":"bogus"}`)
	if bad.Status != 400 {
		t.Errorf("bad mode status = %d, want 400", bad.Status)
	}

	unknown := dispatch(t, router, "POST", "/v1/skill-suggestions/save", `{"agentId":"nope","messageId":"m1"}`)
	if unknown.Status != 404 {
		t.Errorf("suggestion unknown agent status = %d, want 404", unknown.Status)
	}
	first := dispatch(t, router, "POST", "/v1/skill-suggestions/save", `{"agentId":"a1","messageId":"m1"}`)
	if first.Status != 200 || decodeBody(t, first.Body)["saved"] != true {
		t.Fatalf("suggestion save = %d %v, want 200 saved=true", first.Status, first.Body)
	}
	second := dispatch(t, router, "POST", "/v1/skill-suggestions/save", `{"agentId":"a1","messageId":"m1"}`)
	if second.Status != 200 || decodeBody(t, second.Body)["saved"] != false {
		t.Fatalf("suggestion re-save = %d %v, want 200 saved=false", second.Status, second.Body)
	}
}

func TestAdminSkillsGitHubRead(t *testing.T) {
	router, _, _ := adminFixture(t)
	result := dispatch(t, router, "POST", "/v1/admin/skills/github/read", `{"link":"https://github.com/o/r/blob/main/skills/foo/SKILL.md"}`)
	if result.Status != 200 {
		t.Fatalf("github read status = %d body %v, want 200", result.Status, result.Body)
	}
	body := decodeBody(t, result.Body)
	if body["owner"] != "o" || body["repo"] != "r" {
		t.Errorf("github read body = %v, want owner o repo r", result.Body)
	}
	skillsList, ok := body["skills"].([]any)
	if !ok || len(skillsList) != 1 {
		t.Fatalf("github skills = %v, want 1 skill", body["skills"])
	}
	bad := dispatch(t, router, "POST", "/v1/admin/skills/github/read", `{"link":"https://example.com/x"}`)
	if bad.Status != 400 {
		t.Errorf("bad github link status = %d, want 400", bad.Status)
	}
}

func TestAdminVaultCRUDAndVersions(t *testing.T) {
	router, _, _ := adminFixture(t)

	// v1: save a login, reveal its password.
	saved := dispatch(t, router, "POST", "/v1/admin/vault/save", `{"kind":"login","id":null,"website":"https://example.com","username":"deivi","notes":"","password":"s3cret"}`)
	if saved.Status != 200 {
		t.Fatalf("vault save status = %d body %v, want 200", saved.Status, saved.Body)
	}
	items := vaultItems(t, saved)
	if len(items) != 1 {
		t.Fatalf("vault items = %v, want 1", saved.Body)
	}
	item := items[0].(map[string]any)
	if item["hasPassword"] != true {
		t.Errorf("login hasPassword = %v, want true", item["hasPassword"])
	}
	if _, ok := item["hasTwoStep"]; ok {
		t.Errorf("v1 login carries hasTwoStep, want stripped")
	}
	id, _ := item["id"].(string)
	revealed := dispatch(t, router, "POST", "/v1/admin/vault/reveal", `{"id":"`+id+`","field":"password"}`)
	if revealed.Status != 200 || decodeBody(t, revealed.Body)["value"] != "s3cret" {
		t.Fatalf("reveal = %d %v, want 200 s3cret", revealed.Status, revealed.Body)
	}
	// v1 has no `key` reveal field.
	keyReveal := dispatch(t, router, "POST", "/v1/admin/vault/reveal", `{"id":"`+id+`","field":"key"}`)
	if keyReveal.Status != 400 {
		t.Errorf("v1 key reveal status = %d, want 400", keyReveal.Status)
	}
	// v1 has no apiKey kind.
	apiKeyV1 := dispatch(t, router, "POST", "/v1/admin/vault/save", `{"kind":"apiKey","id":null,"name":"MY_KEY","notes":"","key":"k"}`)
	if apiKeyV1.Status != 400 {
		t.Errorf("v1 apiKey save status = %d, want 400", apiKeyV1.Status)
	}

	// v4: save an apiKey with an agent scope; v1 hides it, v3 strips
	// the scope, v4 keeps it.
	savedKey := dispatch(t, router, "POST", "/v1/admin/vault/v4/save", `{"kind":"apiKey","id":null,"name":"MY_KEY","notes":"","key":"k","agents":["a1"]}`)
	if savedKey.Status != 200 {
		t.Fatalf("v4 apiKey save status = %d body %v, want 200", savedKey.Status, savedKey.Body)
	}
	v1List := dispatch(t, router, "POST", "/v1/admin/vault/list", `{}`)
	if len(vaultItems(t, v1List)) != 1 {
		t.Errorf("v1 list items = %d, want 1 (apiKey hidden)", len(vaultItems(t, v1List)))
	}
	v3List := dispatch(t, router, "POST", "/v1/admin/vault/v3/list", `{}`)
	v3Items := vaultItems(t, v3List)
	if len(v3Items) != 2 {
		t.Fatalf("v3 list items = %d, want 2", len(v3Items))
	}
	for _, raw := range v3Items {
		if _, ok := raw.(map[string]any)["agents"]; ok {
			t.Errorf("v3 item carries agents, want stripped")
		}
	}
	v4List := dispatch(t, router, "POST", "/v1/admin/vault/v4/list", `{}`)
	foundScope := false
	for _, raw := range vaultItems(t, v4List) {
		if agents, ok := raw.(map[string]any)["agents"].([]any); ok && len(agents) == 1 && agents[0] == "a1" {
			foundScope = true
		}
	}
	if !foundScope {
		t.Errorf("v4 list has no item with agents [a1]: %v", v4List.Body)
	}

	// v3: twoStepKey and codes; v1 rejects the key.
	twoStepV1 := dispatch(t, router, "POST", "/v1/admin/vault/save", `{"kind":"login","id":null,"website":"https://example.com","username":"u","notes":"","password":"p","twoStepKey":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"}`)
	if twoStepV1.Status != 400 {
		t.Errorf("v1 twoStepKey status = %d, want 400", twoStepV1.Status)
	}
	twoStep := dispatch(t, router, "POST", "/v1/admin/vault/v3/save", `{"kind":"login","id":null,"website":"https://example.com","username":"u","notes":"","password":"p","twoStepKey":"GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"}`)
	if twoStep.Status != 200 {
		t.Fatalf("v3 twoStep save status = %d body %v, want 200", twoStep.Status, twoStep.Body)
	}
	v3After := dispatch(t, router, "POST", "/v1/admin/vault/v3/list", `{}`)
	hasTwoStep := false
	for _, raw := range vaultItems(t, v3After) {
		if raw.(map[string]any)["hasTwoStep"] == true {
			hasTwoStep = true
		}
	}
	if !hasTwoStep {
		t.Errorf("v3 list has no login with hasTwoStep=true: %v", v3After.Body)
	}
	codes := dispatch(t, router, "POST", "/v1/admin/vault/v3/codes", `{}`)
	if codes.Status != 200 {
		t.Fatalf("codes status = %d body %v, want 200", codes.Status, codes.Body)
	}
	codesBody := decodeBody(t, codes.Body)
	list, ok := codesBody["codes"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("codes = %v, want 1 code", codes.Body)
	}
	entry := list[0].(map[string]any)
	if code, _ := entry["code"].(string); len(code) != 8 {
		t.Errorf("code = %q, want 8 digits", entry["code"])
	}
	if entry["period"] != float64(30) {
		t.Errorf("period = %v, want 30", entry["period"])
	}

	// Validation errors: bad website, bad card number, bad month,
	// empty contact, bad apiKey name.
	badWebsite := dispatch(t, router, "POST", "/v1/admin/vault/save", `{"kind":"login","id":null,"website":"not a url","username":"u","notes":"","password":"p"}`)
	if badWebsite.Status != 400 {
		t.Errorf("bad website status = %d, want 400", badWebsite.Status)
	}
	badCard := dispatch(t, router, "POST", "/v1/admin/vault/save", `{"kind":"card","id":null,"label":"c","nameOnCard":"D","expMonth":12,"expYear":2030,"billingContactId":null,"number":"1234567890123456","securityCode":"123"}`)
	if badCard.Status != 400 {
		t.Errorf("bad card status = %d, want 400", badCard.Status)
	}
	badMonth := dispatch(t, router, "POST", "/v1/admin/vault/save", `{"kind":"card","id":null,"label":"c","nameOnCard":"D","expMonth":13,"expYear":2030,"billingContactId":null,"number":"4242424242424242","securityCode":"123"}`)
	if badMonth.Status != 400 {
		t.Errorf("bad month status = %d, want 400", badMonth.Status)
	}
	emptyContact := dispatch(t, router, "POST", "/v1/admin/vault/save", `{"kind":"contact","id":null,"label":"","fullName":"","address":"","address2":"","city":"","region":"","postalCode":"","country":"","phone":"","email":""}`)
	if emptyContact.Status != 400 {
		t.Errorf("empty contact status = %d, want 400", emptyContact.Status)
	}
	badName := dispatch(t, router, "POST", "/v1/admin/vault/v4/save", `{"kind":"apiKey","id":null,"name":"lowercase","notes":"","key":"k"}`)
	if badName.Status != 400 {
		t.Errorf("bad apiKey name status = %d, want 400", badName.Status)
	}

	// Delete: unknown 404, known 200; reset on a readable vault 409;
	// import has no producer (honest 400, not 404).
	missing := dispatch(t, router, "POST", "/v1/admin/vault/delete", `{"id":"nope"}`)
	if missing.Status != 404 {
		t.Errorf("delete unknown status = %d, want 404", missing.Status)
	}
	deleted := dispatch(t, router, "POST", "/v1/admin/vault/v4/delete", `{"id":"`+id+`"}`)
	if deleted.Status != 200 || len(vaultItems(t, deleted)) != 2 {
		t.Fatalf("delete status = %d items %v, want 200 with 2 left", deleted.Status, deleted.Body)
	}
	reset := dispatch(t, router, "POST", "/v1/admin/vault/reset", `{}`)
	if reset.Status != 409 {
		t.Errorf("reset readable status = %d, want 409", reset.Status)
	}
	imp := dispatch(t, router, "POST", "/v1/admin/vault/import", `{"csv":"x"}`)
	if imp.Status != 400 {
		t.Errorf("vault import status = %d, want 400", imp.Status)
	}
}

func TestAdminExtras(t *testing.T) {
	router, _, _ := adminFixture(t)

	dashboard := dispatch(t, router, "GET", "/v1/dashboard", ``)
	if dashboard.Status != 200 {
		t.Fatalf("dashboard status = %d body %v, want 200", dashboard.Status, dashboard.Body)
	}
	folders := dispatch(t, router, "GET", "/v1/sidebar-folders", ``)
	if folders.Status != 200 {
		t.Fatalf("sidebar-folders status = %d body %v, want 200", folders.Status, folders.Body)
	}
	library := dispatch(t, router, "GET", "/v1/library-folders", ``)
	if library.Status != 200 {
		t.Fatalf("library-folders status = %d body %v, want 200", library.Status, library.Body)
	}

	// Pins are per-member: m1 sees its pins, m2 sees none.
	ctx := context.Background()
	set := router.DispatchMember(ctx, "POST", "/v1/sidebar-pins/set", "m1", json.RawMessage(`{"items":[{"kind":"agent","id":"a1"}]}`))
	if set.Status != 200 {
		t.Fatalf("pins set status = %d body %v, want 200", set.Status, set.Body)
	}
	gotM1 := router.DispatchMember(ctx, "POST", "/v1/sidebar-pins", "m1", nil)
	if gotM1.Status != 200 || len(decodeBody(t, gotM1.Body)["items"].([]any)) != 1 {
		t.Fatalf("pins m1 = %d %v, want 1 pin", gotM1.Status, gotM1.Body)
	}
	gotM2 := router.DispatchMember(ctx, "POST", "/v1/sidebar-pins", "m2", nil)
	if gotM2.Status != 200 || len(decodeBody(t, gotM2.Body)["items"].([]any)) != 0 {
		t.Fatalf("pins m2 = %d %v, want 0 pins", gotM2.Status, gotM2.Body)
	}

	// Template preview works from the roster; unknown agent 404s.
	preview := dispatch(t, router, "POST", "/v1/admin/agents/template-preview", `{"agentId":"a1"}`)
	if preview.Status != 200 || decodeBody(t, preview.Body)["name"] != "Rodin" {
		t.Fatalf("template preview = %d %v, want 200 Rodin", preview.Status, preview.Body)
	}
	previewMissing := dispatch(t, router, "POST", "/v1/admin/agents/template-preview", `{"agentId":"nope"}`)
	if previewMissing.Status != 404 {
		t.Errorf("template preview unknown status = %d, want 404", previewMissing.Status)
	}
	// Installs are gated: honest 400, capability unannounced.
	install := dispatch(t, router, "POST", "/v1/admin/agents/install-template", `{"agentId":"a1"}`)
	if install.Status != 400 {
		t.Errorf("install-template status = %d, want 400", install.Status)
	}
}

// TestVaultValidatorUTF16Limits pins the vault wire limits to JS
// `.length` (UTF-16 units): astral runes count twice, so a string
// whose byte length exceeds the limit but whose UTF-16 length fits
// must pass (the Bun decoders in vault-inputs.ts / ipc-vault.ts
// bound `.length`), and one unit over must fail.
func TestVaultValidatorUTF16Limits(t *testing.T) {
	emoji := "\U0001F600" // 2 UTF-16 units, 4 bytes
	raw := func(key, value string) map[string]json.RawMessage {
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return map[string]json.RawMessage{key: encoded}
	}
	// id fields: 64 UTF-16 units (256 bytes) pass, 66 units fail.
	if _, err := decodeVaultID(raw("id", strings.Repeat(emoji, 32))); err != nil {
		t.Errorf("decodeVaultID at limit: %v", err)
	}
	if _, err := decodeVaultID(raw("id", strings.Repeat(emoji, 33))); err == nil {
		t.Error("decodeVaultID over limit: want error")
	}
	if _, err := decodeVaultNullableIDField(raw("billingContactId", strings.Repeat(emoji, 32)), "billingContactId"); err != nil {
		t.Errorf("decodeVaultNullableIDField at limit: %v", err)
	}
	// Nullable secret (password limit 1024): 512 emoji pass.
	if _, err := vaultNullableSecret(raw("password", strings.Repeat(emoji, 512)), "password", 1024); err != nil {
		t.Errorf("vaultNullableSecret at limit: %v", err)
	}
	if _, err := vaultNullableSecret(raw("password", strings.Repeat(emoji, 513)), "password", 1024); err == nil {
		t.Error("vaultNullableSecret over limit: want error")
	}
	// Agent scope ids: 128 UTF-16 units pass.
	agentsRaw := func(ids ...string) map[string]json.RawMessage {
		encoded, err := json.Marshal(ids)
		if err != nil {
			t.Fatalf("marshal agents: %v", err)
		}
		return map[string]json.RawMessage{"agents": encoded}
	}
	if _, err := decodeVaultAgents(agentsRaw(strings.Repeat(emoji, 64)), vaultV4); err != nil {
		t.Errorf("decodeVaultAgents at limit: %v", err)
	}
	if _, err := decodeVaultAgents(agentsRaw(strings.Repeat(emoji, 65)), vaultV4); err == nil {
		t.Error("decodeVaultAgents over limit: want error")
	}
	// fillSites entries: 512 UTF-16 units pass via the card decoder.
	cardBody := func(site string) json.RawMessage {
		body, err := json.Marshal(map[string]any{
			"kind": "card", "id": nil, "label": "c", "nameOnCard": "D",
			"expMonth": 12, "expYear": 2030, "billingContactId": nil,
			"number": nil, "securityCode": nil, "fillSites": []string{site},
		})
		if err != nil {
			t.Fatalf("marshal card: %v", err)
		}
		return body
	}
	if _, err := decodeVaultSave(cardBody(strings.Repeat(emoji, 256)), vaultV1); err != nil {
		t.Errorf("fillSites at limit: %v", err)
	}
	if _, err := decodeVaultSave(cardBody(strings.Repeat(emoji, 257)), vaultV1); err == nil {
		t.Error("fillSites over limit: want error")
	}
}
