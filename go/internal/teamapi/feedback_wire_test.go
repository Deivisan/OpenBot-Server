package teamapi

import (
	"context"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/skills"
	"github.com/Deivisan/OpenBot-Server/go/internal/vault"
)

// feedbackWireFullAdmin builds a complete AdminDeps over a fake
// store and a temp library root — no network, no real userData.
func feedbackWireFullAdmin(t *testing.T) (AdminDeps, *fakeStore) {
	t.Helper()
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1","name":"One"}`)
	admin := AdminDeps{
		Store:   store,
		WorkDir: t.TempDir(),
		Skills: SkillsDeps{
			LibraryRoot: t.TempDir(),
			GitHub:      &skills.GitHubSource{},
			Learning:    &skills.LearningStore{},
			Suggestions: &skills.SuggestionStore{},
		},
	}
	return admin, store
}

// TestFeedbackWireDerivation: NewFeedbackWiring derives Store/Vault
// from the hoisted AdminDeps, wires the skills factory only under
// the AddAdminRoutes completeness gate, and forwards the
// quiet-turn certification verbatim (never inferred).
func TestFeedbackWireDerivation(t *testing.T) {
	t.Parallel()
	vaultSvc := &vault.Vault{}

	tests := []struct {
		name         string
		mutate       func(admin *AdminDeps)
		quietWired   bool
		wantFactory  bool
		wantAnnounce []string
		wantAbsent   []string
	}{
		{
			name:         "empty admin derives empty deps",
			mutate:       func(*AdminDeps) {},
			wantFactory:  false,
			wantAnnounce: nil,
			wantAbsent: []string{
				FeedbackWithdrawCapability, VaultMemberSaveCapability,
				InstalledSkillsCapability, QuietTurnCapability,
			},
		},
		{
			name: "full admin without quiet certification keeps quiet off",
			mutate: func(admin *AdminDeps) {
				admin.Vault = vaultSvc
			},
			quietWired:  false,
			wantFactory: true,
			wantAnnounce: []string{
				FeedbackWithdrawCapability, VaultMemberSaveCapability, InstalledSkillsCapability,
			},
			wantAbsent: []string{
				PhoneFeedbackCapability, MemoryChangesCapability, QuietTurnCapability,
			},
		},
		{
			name: "full admin with quiet certification announces quiet-turn",
			mutate: func(admin *AdminDeps) {
				admin.Vault = vaultSvc
			},
			quietWired:  true,
			wantFactory: true,
			wantAnnounce: []string{
				FeedbackWithdrawCapability, VaultMemberSaveCapability,
				InstalledSkillsCapability, QuietTurnCapability,
			},
			wantAbsent: []string{PhoneFeedbackCapability, MemoryChangesCapability},
		},
		{
			name: "incomplete skills gate keeps the factory (and installed-skills) off",
			mutate: func(admin *AdminDeps) {
				admin.Vault = vaultSvc
				admin.Skills.GitHub = nil
			},
			quietWired:  true,
			wantFactory: false,
			wantAnnounce: []string{
				FeedbackWithdrawCapability, VaultMemberSaveCapability, QuietTurnCapability,
			},
			wantAbsent: []string{InstalledSkillsCapability},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			admin, _ := feedbackWireFullAdmin(t)
			if tt.name == "empty admin derives empty deps" {
				admin = AdminDeps{}
			}
			tt.mutate(&admin)

			wiring := NewFeedbackWiring(admin, tt.quietWired)

			// Hoisted admin carried verbatim.
			if wiring.Admin.Store != admin.Store || wiring.Admin.Vault != admin.Vault {
				t.Fatalf("hoisted Admin not carried verbatim: %+v", wiring.Admin)
			}
			if wiring.Deps.Store != admin.Store {
				t.Fatalf("Deps.Store = %v, want the AdminDeps store", wiring.Deps.Store)
			}
			if wiring.Deps.Vault != admin.Vault {
				t.Fatalf("Deps.Vault = %v, want the AdminDeps vault", wiring.Deps.Vault)
			}
			if wiring.Deps.QuietTurnEmitted != tt.quietWired {
				t.Fatalf("Deps.QuietTurnEmitted = %v, want the certification %v forwarded verbatim",
					wiring.Deps.QuietTurnEmitted, tt.quietWired)
			}
			if (wiring.Deps.SkillsMarketplace != nil) != tt.wantFactory {
				t.Fatalf("SkillsMarketplace set = %v, want %v", wiring.Deps.SkillsMarketplace != nil, tt.wantFactory)
			}
			// Attach through the wiring announces exactly the
			// certified set; phone/memory-changes never announce.
			routerStore := admin.Store
			if routerStore == nil {
				routerStore = newFakeStore()
			}
			router := NewRouter(routerStore, "test")
			got := wiring.Attach(router)
			if err := router.Validate(); err != nil {
				t.Fatalf("Validate after Attach: %v", err)
			}
			for _, name := range tt.wantAnnounce {
				if !feedbackAnnounced(router, name) {
					t.Errorf("%s not announced (attached %v)", name, got)
				}
			}
			for _, name := range tt.wantAbsent {
				if feedbackAnnounced(router, name) {
					t.Errorf("%s announced without its producer/certification (attached %v)", name, got)
				}
			}
		})
	}
}

// TestFeedbackWireFactoryNilContext: the derived marketplace
// factory tolerates a nil context (replaced with Background)
// instead of panicking inside the skills producers, and a real
// context builds the lister over the hoisted deps.
func TestFeedbackWireFactoryNilContext(t *testing.T) {
	t.Parallel()
	admin, _ := feedbackWireFullAdmin(t)
	wiring := NewFeedbackWiring(admin, false)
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

// TestFeedbackWireZeroValue: the zero wiring and a nil router are
// safe no-ops — nothing announced, nothing panics.
func TestFeedbackWireZeroValue(t *testing.T) {
	t.Parallel()
	var wiring FeedbackWiring
	router := NewRouter(newFakeStore(), "test")
	if got := wiring.Attach(router); len(got) != 0 {
		t.Fatalf("zero wiring announced %v, want nothing", got)
	}
	if feedbackAnnounced(router, QuietTurnCapability) || feedbackAnnounced(router, FeedbackWithdrawCapability) {
		t.Fatal("zero wiring announced a capability")
	}
	if got := wiring.Attach(nil); got != nil {
		t.Fatalf("Attach(nil) = %v, want nil", got)
	}
}
