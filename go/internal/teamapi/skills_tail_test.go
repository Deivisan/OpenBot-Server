package teamapi

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
)

// --- fakes -------------------------------------------------------------------

type skillsTailFakeLister struct {
	list  []skills.InstalledSkill
	err   error
	calls []skillsTailListCall
}

type skillsTailListCall struct {
	agentID  string
	problems bool
}

func (f *skillsTailFakeLister) ListInstalledForChatTags(agentID string, includeProblems bool) ([]skills.InstalledSkill, error) {
	f.calls = append(f.calls, skillsTailListCall{agentID: agentID, problems: includeProblems})
	return f.list, f.err
}

func skillsTailFactory(lister *skillsTailFakeLister) func(ctx context.Context) (FeedbackMemoriesSkillsLister, error) {
	return func(context.Context) (FeedbackMemoriesSkillsLister, error) {
		return lister, nil
	}
}

func skillsTailRouteCount(router *Router, method, pattern string) int {
	n := 0
	for _, route := range router.routes {
		if route.Method == method && route.Pattern == pattern {
			n++
		}
	}
	return n
}

// --- installed-skills: announced only with route + producer -------------------

// TestSkillsTailInstalledSkillsWithFactory: a wired marketplace
// factory registers GET /v1/agents/{id}/skills and announces
// installed-skills; skill-problems-v1 rides the peer claim into
// the lister (Bun route-agents.ts:290); problems/events stay
// owned by AddAdminRoutes (off on a bare router); custom-agents
// stays gated and unannounced.
func TestSkillsTailInstalledSkillsWithFactory(t *testing.T) {
	lister := &skillsTailFakeLister{list: []skills.InstalledSkill{
		{SkillID: "s1", Slug: "demo", Name: "Demo", State: skills.StateInstalled},
	}}
	router := NewRouter(newFakeStore(), "test")
	got := router.WithSkillsTailCapabilities(SkillsTailDeps{
		SkillsMarketplace: skillsTailFactory(lister),
	})
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(got) != 1 || got[0] != InstalledSkillsCapability {
		t.Fatalf("announced = %v, want [installed-skills]", got)
	}
	if !capabilityAnnounced(router, InstalledSkillsCapability) {
		t.Fatalf("capabilities %v: installed-skills not announced", router.Capabilities())
	}
	for _, name := range []string{skills.CapabilityProblems, skills.CapabilityEvents, CustomAgentsCapability} {
		if capabilityAnnounced(router, name) {
			t.Errorf("%s announced by the skills-tail attach, want owned elsewhere / never", name)
		}
	}
	if n := skillsTailRouteCount(router, "GET", SkillsTailInstalledSkillsRoute); n != 1 {
		t.Fatalf("installed-skills routes = %d, want 1", n)
	}

	ctx := context.Background()
	peer := feedbackPeer(RoleOwner, skills.CapabilityProblems)
	res := router.DispatchPeer(ctx, "GET", "/v1/agents/a1/skills", peer, nil)
	if res.Status != 200 {
		t.Fatalf("skills status = %d, want 200 (%v)", res.Status, res.Body)
	}
	if len(lister.calls) != 1 || lister.calls[0].agentID != "a1" || !lister.calls[0].problems {
		t.Fatalf("lister calls = %+v, want one a1 with problems=true", lister.calls)
	}
	raw, err := json.Marshal(res.Body)
	if err != nil {
		t.Fatalf("marshal body: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil || len(decoded) != 1 || decoded[0]["skillId"] != "s1" {
		t.Fatalf("decoded body = %s (err %v), want one row skillId=s1", raw, err)
	}

	// Without the skill-problems-v1 claim the producer is asked
	// without problems, exactly like Bun.
	res = router.DispatchPeer(ctx, "GET", "/v1/agents/a1/skills", feedbackPeer(RoleOwner), nil)
	if res.Status != 200 {
		t.Fatalf("skills (no problems claim) status = %d, want 200", res.Status)
	}
	if last := lister.calls[len(lister.calls)-1]; last.problems {
		t.Fatalf("last lister call = %+v, want problems=false", last)
	}

	// Idempotent: a second attach neither duplicates the route
	// nor un-announces.
	router.WithSkillsTailCapabilities(SkillsTailDeps{SkillsMarketplace: skillsTailFactory(lister)})
	if n := skillsTailRouteCount(router, "GET", SkillsTailInstalledSkillsRoute); n != 1 {
		t.Fatalf("after second attach routes = %d, want 1", n)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after second attach: %v", err)
	}
}

// TestSkillsTailInstalledSkillsWithoutFactory: no factory, no
// route (404), no announcement -- installed-skills is never
// announced without its producer. The manifest entry is still
// ensured so the guard keeps checking it, and the custom-agents
// refusals are registered gated (400, never announced).
func TestSkillsTailInstalledSkillsWithoutFactory(t *testing.T) {
	router := NewRouter(newFakeStore(), "test")
	got := router.WithSkillsTailCapabilities(SkillsTailDeps{})
	if len(got) != 0 {
		t.Fatalf("announced = %v, want none", got)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if capabilityAnnounced(router, InstalledSkillsCapability) {
		t.Fatal("installed-skills announced without a marketplace factory")
	}
	res := router.DispatchPeer(context.Background(), "GET", "/v1/agents/a1/skills", feedbackPeer(RoleOwner), nil)
	if res.Status != 404 {
		t.Fatalf("unwired skills status = %d, want 404 (%v)", res.Status, res.Body)
	}
	for _, path := range SkillsTailCustomAgentsRoutes {
		res := miscAdminDispatch(t, router, path, `{}`)
		if res.Status != 400 {
			t.Errorf("%s status = %d, want gated 400 (%v)", path, res.Status, res.Body)
		} else if msg := miscAdminErrMsg(t, res); msg != customAgentsUnavailableMessage {
			t.Errorf("%s message = %q, want customAgentsUnavailable text", path, msg)
		}
	}
}

// TestSkillsTailPreExistingRouteAnnounces: when the
// feedback_memories attach already registered the route with a
// factory, the skills-tail attach (even factory-less) only
// confirms the announcement -- route presence certifies the
// producer because that attach registers the route exclusively
// with one. No duplicate route appears.
func TestSkillsTailPreExistingRouteAnnounces(t *testing.T) {
	lister := &skillsTailFakeLister{}
	router := NewRouter(newFakeStore(), "test")
	router.WithFeedbackMemoriesCapabilities(FeedbackMemoriesDeps{
		SkillsMarketplace: skillsTailFactory(lister),
	})
	got := router.WithSkillsTailCapabilities(SkillsTailDeps{})
	if len(got) != 1 || got[0] != InstalledSkillsCapability {
		t.Fatalf("announced = %v, want [installed-skills]", got)
	}
	if n := skillsTailRouteCount(router, "GET", SkillsTailInstalledSkillsRoute); n != 1 {
		t.Fatalf("installed-skills routes = %d, want 1", n)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// --- composition with the neighbouring attaches ------------------------------

// TestSkillsTailAfterMiscAdmin: in daemon order (misc_admin
// first), the skills tail adds no duplicate custom-agents route,
// announces installed-skills with a factory, and custom-agents
// stays gated-400 and unannounced.
func TestSkillsTailAfterMiscAdmin(t *testing.T) {
	router, _ := miscAdminFixture(t)
	lister := &skillsTailFakeLister{}
	got := router.WithSkillsTailCapabilities(SkillsTailDeps{
		SkillsMarketplace: skillsTailFactory(lister),
	})
	if len(got) != 1 || got[0] != InstalledSkillsCapability {
		t.Fatalf("announced = %v, want [installed-skills]", got)
	}
	for _, path := range SkillsTailCustomAgentsRoutes {
		if n := skillsTailRouteCount(router, "POST", path); n != 1 {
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

// TestSkillsTailPreservesAdminAnnouncements: after AddAdminRoutes
// announced skill-problems-v1/skills-events-v1 with the full
// skills deps, the skills tail leaves those announcements intact
// (problems producer = admin list field; events producer =
// OnSkillsChanged wiring), announces installed-skills with a
// factory, and keeps custom-agents gated and unannounced.
func TestSkillsTailPreservesAdminAnnouncements(t *testing.T) {
	router, _, _ := adminFixture(t)
	for _, name := range []string{skills.CapabilityProblems, skills.CapabilityEvents} {
		if !capabilityAnnounced(router, name) {
			t.Fatalf("%s not announced by AddAdminRoutes (precondition)", name)
		}
	}
	lister := &skillsTailFakeLister{}
	router.WithSkillsTailCapabilities(SkillsTailDeps{
		SkillsMarketplace: skillsTailFactory(lister),
	})
	for _, name := range []string{InstalledSkillsCapability, skills.CapabilityProblems, skills.CapabilityEvents} {
		if !capabilityAnnounced(router, name) {
			t.Errorf("%s not announced after skills tail: %v", name, router.Capabilities())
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
