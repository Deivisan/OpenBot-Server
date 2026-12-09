package teamapi

import (
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/queue"
)

// Hermetic tests for the split hold announcer: fake sources only, no
// turns driver, no network, no store I/O beyond the fake.

type queueHoldProviderFakeSource struct {
	wired  bool
	signIn bool
}

func (f *queueHoldProviderFakeSource) QueueHoldProviderWired() bool { return f.wired }

func (f *queueHoldProviderFakeSource) QueueHoldProviderSignInWired() bool { return f.signIn }

func queueHoldProviderAnnounced(t *testing.T, router *Router, name string) bool {
	t.Helper()
	for _, def := range router.defs {
		if def.Name == name {
			return def.Announced
		}
	}
	t.Fatalf("capability %q not ensured in defs %v", name, router.defs)
	return false
}

func TestQueueHoldProviderCapabilityConstantsMatchQueue(t *testing.T) {
	if queue.LifecycleQueueHoldCapability != QueueHoldCapability {
		t.Fatalf("hold cap drift: queue %q != teamapi %q", queue.LifecycleQueueHoldCapability, QueueHoldCapability)
	}
	if queue.LifecycleQueueHoldSignInCapability != QueueHoldSignInCapability {
		t.Fatalf("sign-in cap drift: queue %q != teamapi %q", queue.LifecycleQueueHoldSignInCapability, QueueHoldSignInCapability)
	}
}

func TestWithQueueHoldProviderGatedMatrix(t *testing.T) {
	tests := []struct {
		name       string
		source     QueueHoldProviderSource
		want       []string
		wantHold   bool
		wantSignIn bool
	}{
		{"nil source", nil, []string{}, false, false},
		{"unwired source", &queueHoldProviderFakeSource{}, []string{}, false, false},
		{"sign-in claim without wired feed", &queueHoldProviderFakeSource{signIn: true}, []string{}, false, false},
		{"wired restart only", &queueHoldProviderFakeSource{wired: true}, []string{QueueHoldCapability}, true, false},
		{"wired both arms", &queueHoldProviderFakeSource{wired: true, signIn: true}, []string{QueueHoldCapability, QueueHoldSignInCapability}, true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := NewRouter(newFakeStore(), "test")
			got := router.WithQueueHoldProvider(tt.source)
			if len(got) != len(tt.want) {
				t.Fatalf("flipped = %v, want %v", got, tt.want)
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Fatalf("flipped = %v, want %v", got, tt.want)
				}
			}
			if announced := queueHoldProviderAnnounced(t, router, QueueHoldCapability); announced != tt.wantHold {
				t.Fatalf("queue-hold-v1 announced = %v, want %v", announced, tt.wantHold)
			}
			if announced := queueHoldProviderAnnounced(t, router, QueueHoldSignInCapability); announced != tt.wantSignIn {
				t.Fatalf("queue-hold-sign-in-v1 announced = %v, want %v", announced, tt.wantSignIn)
			}
		})
	}
}

func TestWithQueueHoldProviderNilRouter(t *testing.T) {
	var router *Router
	if got := router.WithQueueHoldProvider(&queueHoldProviderFakeSource{wired: true, signIn: true}); got != nil {
		t.Fatalf("nil router flipped = %v, want nil", got)
	}
}
