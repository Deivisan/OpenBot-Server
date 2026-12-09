package push

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// liveWorkflowAndroidStored builds an Android registration stored
// entry with a distinct token (the service dedupes by token).
func liveWorkflowAndroidStored(sessionID, token string, level Level, preview bool) StoredRegistration {
	raw, _ := json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: token, Secret: testSecret(),
		Locale: "en", Away: false, Level: level, Preview: preview, Sound: SoundDefault,
	})
	return StoredRegistration{
		SessionID: sessionID, MemberID: "member-1", Protocol: 10,
		Platform: "android", Value: raw,
	}
}

func registerWorkflowPhone(t *testing.T, svc *Service, stored StoredRegistration, capabilities map[string]bool) {
	t.Helper()
	viewer := Viewer{MemberID: "member-1", Protocol: 10, Capabilities: capabilities}
	if err := svc.Register(stored.SessionID, viewer, stored); err != nil {
		t.Fatalf("Register %s: %v", stored.SessionID, err)
	}
}

func workflowSenderCalls(t *testing.T, sender *mockSender) []RelayRequest {
	t.Helper()
	sender.mu.Lock()
	defer sender.mu.Unlock()
	return append([]RelayRequest(nil), sender.calls...)
}

func workflowProducer(allows func(need WorkflowPushNeed) bool) *WorkflowPushProducer {
	return &WorkflowPushProducer{
		Detail: func(workflowID string) (string, bool) {
			if workflowID == "wf-1" {
				return "Detail Title", true
			}
			return "", false
		},
		Allows: func(memberID string, protocol int, capabilities map[string]bool, need WorkflowPushNeed) bool {
			return allows(need)
		},
	}
}

func TestNotifyWorkflowFinishedDeliversSealedWorkflow(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	stored := liveWorkflowAndroidStored("sess-wf", strings.Repeat("w", 40), LevelAll, true)
	// Away=false + connected: a normal notice would be held, a
	// workflow notice must still be delivered (send-while-open).
	registerWorkflowPhone(t, svc, stored, map[string]bool{WorkflowPushCapability: true})

	svc.NotifyWorkflowFinished(context.Background(), workflowProducer(func(need WorkflowPushNeed) bool {
		if need != WorkflowPushNeedView {
			t.Errorf("Allows need = %q, want view for output", need)
		}
		return true
	}), WorkflowFinishedNotice{
		Kind: "output", WorkflowID: "wf-1", WorkflowTitle: "My Workflow",
		Text: "All done", FallbackBody: "Workflow finished",
	})
	svc.Wait()

	calls := workflowSenderCalls(t, sender)
	if len(calls) != 1 {
		t.Fatalf("sends = %d, want 1", len(calls))
	}
	pushReq, ok := calls[0].Push.(AndroidRelayPush)
	if !ok {
		t.Fatalf("relay push type = %T, want AndroidRelayPush", calls[0].Push)
	}
	keys, err := DeriveKeysFromSecret(testSecret())
	if err != nil {
		t.Fatalf("DeriveKeysFromSecret: %v", err)
	}
	content, err := OpenSealed(pushReq.Sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed: %v", err)
	}
	if content.Kind != KindWorkflow || content.AgentID != "wf-1" {
		t.Fatalf("content kind/agent = %q/%q, want workflow/wf-1", content.Kind, content.AgentID)
	}
	if content.Title != "My Workflow" || content.Body != "All done" {
		t.Fatalf("content title/body = %q/%q, want preview text", content.Title, content.Body)
	}
}

func TestNotifyWorkflowFinishedGates(t *testing.T) {
	notice := WorkflowFinishedNotice{
		Kind: "output", WorkflowID: "wf-1", WorkflowTitle: "My Workflow",
		Text: "All done", FallbackBody: "Workflow finished",
	}
	allowAll := workflowProducer(func(WorkflowPushNeed) bool { return true })

	tests := []struct {
		name         string
		capabilities map[string]bool
		level        Level
		producer     *WorkflowPushProducer
		notice       WorkflowFinishedNotice
		wantSends    int
	}{
		{
			name:         "missing workflow capability",
			capabilities: map[string]bool{"push-notifications-android-v1": true},
			level:        LevelAll, producer: allowAll, notice: notice, wantSends: 0,
		},
		{
			name:         "nil producer",
			capabilities: map[string]bool{WorkflowPushCapability: true},
			level:        LevelAll, producer: nil, notice: notice, wantSends: 0,
		},
		{
			name:         "allows refuses",
			capabilities: map[string]bool{WorkflowPushCapability: true},
			level:        LevelAll,
			producer:     workflowProducer(func(WorkflowPushNeed) bool { return false }),
			notice:       notice, wantSends: 0,
		},
		{
			name:         "detail missing",
			capabilities: map[string]bool{WorkflowPushCapability: true},
			level:        LevelAll, producer: allowAll,
			notice: WorkflowFinishedNotice{
				Kind: "output", WorkflowID: "wf-unknown", WorkflowTitle: "X",
				Text: "All done", FallbackBody: "Workflow finished",
			},
			wantSends: 0,
		},
		{
			name:         "unknown kind",
			capabilities: map[string]bool{WorkflowPushCapability: true},
			level:        LevelAll, producer: allowAll,
			notice: WorkflowFinishedNotice{
				Kind: "mystery", WorkflowID: "wf-1", WorkflowTitle: "My Workflow",
				Text: "All done", FallbackBody: "Workflow finished",
			},
			wantSends: 0,
		},
		{
			name:         "output at needs-me level",
			capabilities: map[string]bool{WorkflowPushCapability: true},
			level:        LevelNeedsMe, producer: allowAll, notice: notice, wantSends: 0,
		},
		{
			name:         "approval at needs-me level",
			capabilities: map[string]bool{WorkflowPushCapability: true},
			level:        LevelNeedsMe, producer: allowAll,
			notice: WorkflowFinishedNotice{
				Kind: "approval", WorkflowID: "wf-1", WorkflowTitle: "My Workflow",
				Text: "Approve?", FallbackBody: "Approval needed",
			},
			wantSends: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := &mockSender{}
			svc, _, _ := newTestService(t, sender)
			stored := liveWorkflowAndroidStored("sess-wf", strings.Repeat("w", 40), tt.level, true)
			registerWorkflowPhone(t, svc, stored, tt.capabilities)

			svc.NotifyWorkflowFinished(context.Background(), tt.producer, tt.notice)
			svc.Wait()
			if got := len(workflowSenderCalls(t, sender)); got != tt.wantSends {
				t.Fatalf("sends = %d, want %d", got, tt.wantSends)
			}
		})
	}
}

func TestNotifyWorkflowFinishedPreviewOffUsesFallback(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	stored := liveWorkflowAndroidStored("sess-wf", strings.Repeat("w", 40), LevelAll, false)
	registerWorkflowPhone(t, svc, stored, map[string]bool{WorkflowPushCapability: true})

	svc.NotifyWorkflowFinished(context.Background(), workflowProducer(func(need WorkflowPushNeed) bool {
		if need != WorkflowPushNeedChat {
			t.Errorf("Allows need = %q, want chat for approval", need)
		}
		return true
	}), WorkflowFinishedNotice{
		Kind: "approval", WorkflowID: "wf-1", WorkflowTitle: "My Workflow",
		Text: "Approve?", FallbackBody: "Approval needed",
	})
	svc.Wait()

	calls := workflowSenderCalls(t, sender)
	if len(calls) != 1 {
		t.Fatalf("sends = %d, want 1", len(calls))
	}
	pushReq := calls[0].Push.(AndroidRelayPush)
	keys, err := DeriveKeysFromSecret(testSecret())
	if err != nil {
		t.Fatalf("DeriveKeysFromSecret: %v", err)
	}
	content, err := OpenSealed(pushReq.Sealed, keys, "host-1")
	if err != nil {
		t.Fatalf("OpenSealed: %v", err)
	}
	if content.Title != "Detail Title" || content.Body != "Approval needed" {
		t.Fatalf("content title/body = %q/%q, want detail title + fallback", content.Title, content.Body)
	}
	if content.Kind != KindWorkflow {
		t.Fatalf("approval content kind = %q, want workflow (Bun parity)", content.Kind)
	}
}

func TestNotifyWorkflowFinishedSkipsTokenlessIOS(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	raw, _ := json.Marshal(Registration{
		ServerID: "host-1", Token: nil, Environment: "production", Secret: testSecret(),
		Locale: "en", Away: false, Level: LevelAll, Preview: true, Sound: SoundDefault,
	})
	stored := StoredRegistration{
		SessionID: "sess-ios", MemberID: "member-1", Protocol: 10, Value: raw,
	}
	registerWorkflowPhone(t, svc, stored, map[string]bool{WorkflowPushCapability: true})

	svc.NotifyWorkflowFinished(context.Background(), workflowProducer(func(WorkflowPushNeed) bool { return true }), WorkflowFinishedNotice{
		Kind: "output", WorkflowID: "wf-1", WorkflowTitle: "My Workflow",
		Text: "All done", FallbackBody: "Workflow finished",
	})
	svc.Wait()
	if got := len(workflowSenderCalls(t, sender)); got != 0 {
		t.Fatalf("sends = %d, want 0 (iOS registration without token)", got)
	}
}
