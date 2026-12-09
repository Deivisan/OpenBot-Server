package teamapi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

// skillsWireFullAdmin builds a complete AdminDeps over a fake
// store and temp dirs — no network, no real userData.
func skillsWireFullAdmin(t *testing.T) (AdminDeps, *fakeStore) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	admin := AdminDeps{
		Store:   store,
		WorkDir: t.TempDir(),
		Skills: SkillsDeps{
			LibraryRoot: t.TempDir(),
			HomeDir:     t.TempDir(),
			GitHub:      &skills.GitHubSource{},
			Learning:    &skills.LearningStore{},
			Suggestions: &skills.SuggestionStore{},
		},
	}
	return admin, store
}

func skillsWireRouteCount(router *Router, method, pattern string) int {
	n := 0
	for _, route := range router.routes {
		if route.Method == method && route.Pattern == pattern {
			n++
		}
	}
	return n
}

// TestSkillsWireDerivation: NewSkillsTailWiring carries the hoisted
// AdminDeps verbatim and derives the marketplace factory ONLY
// under the AddAdminRoutes completeness gate — an incomplete
// admin value never announces installed-skills, and this wiring
// never announces skill-problems-v1 / skills-events-v1 (owned by
// AddAdminRoutes) or custom-agents-v1 (no spawner).
func TestSkillsWireDerivation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		mutate      func(admin *AdminDeps)
		wantFactory bool
	}{
		{name: "empty admin derives empty deps", mutate: func(admin *AdminDeps) { *admin = AdminDeps{} }},
		{name: "full admin wires the factory", mutate: func(*AdminDeps) {}, wantFactory: true},
		{name: "missing store keeps the factory off", mutate: func(a *AdminDeps) { a.Store = nil }},
		{name: "missing library root keeps the factory off", mutate: func(a *AdminDeps) { a.Skills.LibraryRoot = "" }},
		{name: "missing github keeps the factory off", mutate: func(a *AdminDeps) { a.Skills.GitHub = nil }},
		{name: "missing learning keeps the factory off", mutate: func(a *AdminDeps) { a.Skills.Learning = nil }},
		{name: "missing suggestions keeps the factory off", mutate: func(a *AdminDeps) { a.Skills.Suggestions = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			admin, _ := skillsWireFullAdmin(t)
			tt.mutate(&admin)

			wiring := NewSkillsTailWiring(admin)

			if wiring.Admin.Store != admin.Store {
				t.Fatalf("hoisted Admin not carried verbatim: %+v", wiring.Admin)
			}
			if (wiring.Deps.SkillsMarketplace != nil) != tt.wantFactory {
				t.Fatalf("SkillsMarketplace set = %v, want %v",
					wiring.Deps.SkillsMarketplace != nil, tt.wantFactory)
			}

			routerStore := admin.Store
			if routerStore == nil {
				routerStore = newFakeStore()
			}
			router := NewRouter(routerStore, "test")
			got := wiring.Attach(router)
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate after Attach: %v", err)
			}
			if capabilityAnnounced(router, InstalledSkillsCapability) != tt.wantFactory {
				t.Fatalf("installed-skills announced = %v, want %v (attached %v)",
					capabilityAnnounced(router, InstalledSkillsCapability), tt.wantFactory, got)
			}
			for _, name := range []string{skills.CapabilityProblems, skills.CapabilityEvents, CustomAgentsCapability} {
				if capabilityAnnounced(router, name) {
					t.Errorf("%s announced by the skills wiring on a bare router (attached %v)", name, got)
				}
			}
		})
	}
}

// TestSkillsWireFactoryNilContext: the derived factory tolerates
// a nil context (replaced with Background) instead of panicking
// inside the marketplace build, and a real context builds the
// lister over the hoisted deps.
func TestSkillsWireFactoryNilContext(t *testing.T) {
	t.Parallel()
	admin, _ := skillsWireFullAdmin(t)
	wiring := NewSkillsTailWiring(admin)
	if wiring.Deps.SkillsMarketplace == nil {
		t.Fatal("full admin must wire the skills marketplace factory")
	}
	lister, err := wiring.Deps.SkillsMarketplace(nil)
	if err != nil {
		t.Fatalf("factory(nil ctx) err = %v, want nil", err)
	}
	if lister == nil {
		t.Fatal("factory(nil ctx) returned nil lister")
	}
	lister, err = wiring.Deps.SkillsMarketplace(context.Background())
	if err != nil || lister == nil {
		t.Fatalf("factory(bg ctx) = (%v, %v), want a lister", lister, err)
	}
}

// TestSkillsWireAttachIdempotent: Attach registers the
// installed-skills route once and announces it; a second Attach
// on the same router duplicates nothing, and the same wiring
// still attaches cleanly to a fresh router. The dispatch runs
// the real derived producer (marketplace over the hoisted
// AdminDeps) against a temp workspace skill.
func TestSkillsWireAttachIdempotent(t *testing.T) {
	t.Parallel()
	admin, store := skillsWireFullAdmin(t)

	skillDir := filepath.Join(admin.WorkDir, "Agents", "a1", ".opencode", "skills", "my-skill")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"),
		[]byte("---\nname: my-skill\ndescription: My skill.\n---\n\nDo it.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	wiring := NewSkillsTailWiring(admin)
	router := NewRouter(store, "test")

	got := wiring.Attach(router)
	if len(got) != 1 || got[0] != InstalledSkillsCapability {
		t.Fatalf("first Attach announced = %v, want [installed-skills]", got)
	}
	wiring.Attach(router)
	if n := skillsWireRouteCount(router, "GET", SkillsTailInstalledSkillsRoute); n != 1 {
		t.Fatalf("installed-skills routes after two Attaches = %d, want 1", n)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after Attach: %v", err)
	}
	if !capabilityAnnounced(router, InstalledSkillsCapability) {
		t.Fatalf("capabilities %v: installed-skills not announced", router.Capabilities())
	}

	peer := feedbackPeer(RoleOwner, skills.CapabilityProblems)
	res := router.DispatchPeer(context.Background(), "GET", "/v1/agents/a1/skills", peer, nil)
	if res.Status != 200 {
		t.Fatalf("skills status = %d, want 200 (%v)", res.Status, res.Body)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded) != 1 {
		t.Fatalf("decoded body = %s (err %v), want one workspace skill row", raw, err)
	}

	// The same wiring attaches cleanly to a second router (no
	// once-only state lost on the value copy).
	router2 := NewRouter(store, "test")
	if got := wiring.Attach(router2); len(got) != 1 || got[0] != InstalledSkillsCapability {
		t.Fatalf("second router announced = %v, want [installed-skills]", got)
	}
	if n := skillsWireRouteCount(router2, "GET", SkillsTailInstalledSkillsRoute); n != 1 {
		t.Fatalf("second router installed-skills routes = %d, want 1", n)
	}
	if err := router2.Validate(); err != nil {
		t.Fatalf("Validate second router: %v", err)
	}
}

// TestSkillsWireCoexistsWithFeedbackAttach: the daemon also
// attaches feedback_memories over the same AdminDeps, which
// serves the same installed-skills route. In either order the
// route exists exactly once and installed-skills stays announced.
func TestSkillsWireCoexistsWithFeedbackAttach(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		skillsFirst bool
	}{
		{name: "skills wiring first", skillsFirst: true},
		{name: "feedback attach first", skillsFirst: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			admin, store := skillsWireFullAdmin(t)
			wiring := NewSkillsTailWiring(admin)
			router := NewRouter(store, "test")
			lister := &skillsTailFakeLister{}

			attachSkills := func() { wiring.Attach(router) }
			attachFeedback := func() {
				router.WithFeedbackMemoriesCapabilities(FeedbackMemoriesDeps{
					SkillsMarketplace: skillsTailFactory(lister),
				})
			}
			if tt.skillsFirst {
				attachSkills()
				attachFeedback()
			} else {
				attachFeedback()
				attachSkills()
			}

			if n := skillsWireRouteCount(router, "GET", SkillsTailInstalledSkillsRoute); n != 1 {
				t.Fatalf("installed-skills routes = %d, want 1", n)
			}
			if !capabilityAnnounced(router, InstalledSkillsCapability) {
				t.Fatalf("capabilities %v: installed-skills not announced", router.Capabilities())
			}
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
		})
	}
}

// TestSkillsWirePreservesAdminAnnouncements: after AddAdminRoutes
// announced skill-problems-v1/skills-events-v1 under the full
// skills gate, the skills wiring leaves those announcements
// intact, adds installed-skills, and keeps custom-agents gated.
func TestSkillsWirePreservesAdminAnnouncements(t *testing.T) {
	t.Parallel()
	admin, store := skillsWireFullAdmin(t)
	router := NewRouter(store, "test")
	router.AddAdminRoutes(admin)
	for _, name := range []string{skills.CapabilityProblems, skills.CapabilityEvents} {
		if !capabilityAnnounced(router, name) {
			t.Fatalf("%s not announced by AddAdminRoutes (precondition)", name)
		}
	}
	if capabilityAnnounced(router, InstalledSkillsCapability) {
		t.Fatal("installed-skills announced by AddAdminRoutes (precondition)")
	}

	got := NewSkillsTailWiring(admin).Attach(router)
	if len(got) != 1 || got[0] != InstalledSkillsCapability {
		t.Fatalf("Attach announced = %v, want [installed-skills]", got)
	}
	for _, name := range []string{InstalledSkillsCapability, skills.CapabilityProblems, skills.CapabilityEvents} {
		if !capabilityAnnounced(router, name) {
			t.Errorf("%s not announced after skills wiring: %v", name, router.Capabilities())
		}
	}
	if capabilityAnnounced(router, CustomAgentsCapability) {
		t.Fatal("custom-agents-v1 announced without a spawner")
	}
	res := miscAdminDispatch(t, router, "/v1/admin/custom-agents/list", `{}`)
	if res.Status != 400 {
		t.Fatalf("custom-agents status = %d, want gated 400 (%v)", res.Status, res.Body)
	} else if msg := miscAdminErrMsg(t, res); msg != customAgentsUnavailableMessage {
		t.Fatalf("custom-agents message = %q, want customAgentsUnavailable text", msg)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// TestSkillsWireAfterMiscAdmin: in daemon order (misc_admin
// first), the skills wiring adds no duplicate custom-agents
// route, announces installed-skills, and custom-agents stays
// gated-400 and unannounced.
func TestSkillsWireAfterMiscAdmin(t *testing.T) {
	t.Parallel()
	router, _ := miscAdminFixture(t)
	admin, _ := skillsWireFullAdmin(t)

	got := NewSkillsTailWiring(admin).Attach(router)
	if len(got) != 1 || got[0] != InstalledSkillsCapability {
		t.Fatalf("Attach announced = %v, want [installed-skills]", got)
	}
	for _, path := range SkillsTailCustomAgentsRoutes {
		if n := skillsWireRouteCount(router, "POST", path); n != 1 {
			t.Errorf("%s routes = %d, want 1 (no duplicate of misc_admin)", path, n)
		}
		res := miscAdminDispatch(t, router, path, `{}`)
		if res.Status != 400 {
			t.Errorf("%s status = %d, want gated 400 (%v)", path, res.Status, res.Body)
		}
	}
	if capabilityAnnounced(router, CustomAgentsCapability) {
		t.Fatal("custom-agents-v1 announced without a spawner")
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// TestSkillsWireZeroValue: the zero wiring announces nothing by
// itself (installed-skills off, route 404) and registers only
// the gated custom-agents refusals; a nil router is a no-op.
func TestSkillsWireZeroValue(t *testing.T) {
	t.Parallel()
	var wiring SkillsTailWiring
	if wiring.Deps.SkillsMarketplace != nil {
		t.Fatal("zero wiring must not carry a marketplace factory")
	}
	router := NewRouter(newFakeStore(), "test")
	if got := wiring.Attach(router); len(got) != 0 {
		t.Fatalf("zero wiring announced %v, want nothing", got)
	}
	if capabilityAnnounced(router, InstalledSkillsCapability) {
		t.Fatal("zero wiring announced installed-skills without a producer")
	}
	res := router.DispatchPeer(context.Background(), "GET", "/v1/agents/a1/skills", feedbackPeer(RoleOwner), nil)
	if res.Status != 404 {
		t.Fatalf("unwired skills status = %d, want 404 (%v)", res.Status, res.Body)
	}
	res = miscAdminDispatch(t, router, "/v1/admin/custom-agents/list", `{}`)
	if res.Status != 400 {
		t.Fatalf("custom-agents status = %d, want gated 400 (%v)", res.Status, res.Body)
	} else if msg := miscAdminErrMsg(t, res); msg != customAgentsUnavailableMessage {
		t.Fatalf("custom-agents message = %q, want customAgentsUnavailable text", msg)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if got := wiring.Attach(nil); got != nil {
		t.Fatalf("Attach(nil) = %v, want nil", got)
	}
}
