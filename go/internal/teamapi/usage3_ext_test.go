package teamapi

import (
	"context"
	"testing"
)

// Hermetic tests for the model-scoped-usage announcement helper
// (lane usage3): in-memory fake store, fake snapshot seams, no
// disk, no network.

func usage3Snapshot() UsageExtSnapshotFunc {
	return func(ctx context.Context) (AccountUsage, error) {
		return AccountUsage{Limits: []AccountUsageLimit{
			{ID: "opencode", Primary: &AccountUsageWindow{UsedPercent: 12}},
		}}, nil
	}
}

func TestWithModelScopedUsageAnnouncesWithSeamAndRoutes(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	router := NewRouter(store, "test")
	snapshot := usage3Snapshot()
	router.WithUsageExt(store, UsageExtDeps{Snapshot: snapshot})

	announced := router.WithModelScopedUsage(snapshot, nil)
	if len(announced) != 1 || announced[0] != ModelScopedUsageCapability {
		t.Fatalf("announced = %v, want [%s]", announced, ModelScopedUsageCapability)
	}
	if !usageCreditsAnnounced(router, ModelScopedUsageCapability) {
		t.Fatalf("%s not announced with seam + routes", ModelScopedUsageCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}

	// Idempotent: a second attach keeps a single announcement.
	if again := router.WithModelScopedUsage(snapshot, nil); len(again) != 1 {
		t.Fatalf("second attach announced = %v, want [%s]", again, ModelScopedUsageCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate after second attach: %v", err)
	}
}

func TestWithModelScopedUsageScopedSeamOnly(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	router := NewRouter(store, "test")
	scoped := func(ctx context.Context, agentID string) (AccountUsage, error) {
		return AccountUsage{Limits: []AccountUsageLimit{}}, nil
	}
	router.WithUsageExt(store, UsageExtDeps{SnapshotForAgent: scoped})

	announced := router.WithModelScopedUsage(nil, scoped)
	if len(announced) != 1 || announced[0] != ModelScopedUsageCapability {
		t.Fatalf("announced = %v, want [%s] with scoped seam only", announced, ModelScopedUsageCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestWithModelScopedUsageNotAnnouncedWithoutSeam(t *testing.T) {
	store := newFakeStore()
	store.addAgent("a1", `{"id":"a1"}`)
	router := NewRouter(store, "test")
	router.WithUsageExt(store, UsageExtDeps{})

	if announced := router.WithModelScopedUsage(nil, nil); len(announced) != 0 {
		t.Fatalf("announced = %v, want none without a snapshot seam", announced)
	}
	if usageCreditsAnnounced(router, ModelScopedUsageCapability) {
		t.Fatalf("%s announced without a producer", ModelScopedUsageCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestWithModelScopedUsageNotAnnouncedWithoutRoutes(t *testing.T) {
	store := newFakeStore()
	router := NewRouter(store, "test")

	// Seam present but the usage routes are not attached yet:
	// announcing would break the announced ⇒ served invariant,
	// so the helper stays silent (call it after WithUsageExt).
	if announced := router.WithModelScopedUsage(usage3Snapshot(), nil); len(announced) != 0 {
		t.Fatalf("announced = %v, want none before routes exist", announced)
	}
	if usageCreditsAnnounced(router, ModelScopedUsageCapability) {
		t.Fatalf("%s announced without served routes", ModelScopedUsageCapability)
	}
	if err := router.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}
