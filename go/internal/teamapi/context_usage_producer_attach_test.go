package teamapi

// Hermetic tests for the context-usage producer announce gate
// (lane context_usage_producer): the defs are ensured always;
// announcements follow the producer claims exactly.

import "testing"

func TestContextUsageProducerAttachMatrix(t *testing.T) {
	t.Parallel()
	sqlStore, _ := sqlStoreFixture(t)

	tests := []struct {
		name string
		deps ContextUsageProducerDeps
		want []string
	}{
		{name: "nothing wired", deps: ContextUsageProducerDeps{}, want: nil},
		{
			name: "context only",
			deps: ContextUsageProducerDeps{ContextReady: true},
			want: []string{ContextUsageCapability},
		},
		{
			name: "credits only",
			deps: ContextUsageProducerDeps{CreditsReady: true},
			want: []string{OpenBotCreditsEventsCapability},
		},
		{
			name: "both",
			deps: ContextUsageProducerDeps{ContextReady: true, CreditsReady: true},
			want: []string{ContextUsageCapability, OpenBotCreditsEventsCapability},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			router := NewRouter(sqlStore, "test")
			announced := router.WithContextUsageProducer(tt.deps)
			if len(announced) != len(tt.want) {
				t.Fatalf("announced = %v, want %v", announced, tt.want)
			}
			for i := range tt.want {
				if announced[i] != tt.want[i] {
					t.Fatalf("announced = %v, want %v", announced, tt.want)
				}
				if !capabilityAnnounced(router, tt.want[i]) {
					t.Fatalf("%s not announced in the manifest", tt.want[i])
				}
			}
			for _, name := range []string{ContextUsageCapability, OpenBotCreditsEventsCapability} {
				if agentEventsDefCount(router, name) != 1 {
					t.Fatalf("def %s count != 1", name)
				}
			}
			// Idempotent: a second attach re-decides the same set.
			again := router.WithContextUsageProducer(tt.deps)
			if len(again) != len(announced) {
				t.Fatalf("second attach = %v, want %v", again, announced)
			}
			for i := range announced {
				if again[i] != announced[i] {
					t.Fatalf("second attach = %v, want %v", again, announced)
				}
			}
		})
	}
}

func TestContextUsageProducerAttachKeepsUnreadyUnannounced(t *testing.T) {
	t.Parallel()
	sqlStore, _ := sqlStoreFixture(t)
	router := NewRouter(sqlStore, "test")
	announced := router.WithContextUsageProducer(ContextUsageProducerDeps{})
	if len(announced) != 0 {
		t.Fatalf("announced = %v, want none without producers", announced)
	}
	for _, name := range []string{ContextUsageCapability, OpenBotCreditsEventsCapability} {
		if capabilityAnnounced(router, name) {
			t.Fatalf("%s announced without its producer", name)
		}
	}
	// A later complete claim announces; ensures never duplicate.
	router.WithContextUsageProducer(ContextUsageProducerDeps{ContextReady: true})
	if !capabilityAnnounced(router, ContextUsageCapability) {
		t.Fatal("context-usage-v1 must announce once ready")
	}
	if agentEventsDefCount(router, ContextUsageCapability) != 1 {
		t.Fatal("context-usage-v1 def duplicated")
	}
}
