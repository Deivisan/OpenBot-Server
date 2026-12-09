package push

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// testAwayThreadStored is an Android registration for an away phone
// (Away: true, so a reaching notice sends immediately instead of being
// held for the live Signal channel), optionally announcing the threads
// capability.
func testAwayThreadStored(sessionID string, withThreadsCap bool) StoredRegistration {
	raw, _ := json.Marshal(AndroidRegistration{
		ServerID: "host-1", Token: androidToken(), Secret: testSecret(),
		Locale: "en", Away: true, Level: LevelAll, Preview: true, Sound: SoundDefault,
	})
	caps := []string{"push-notifications-v1"}
	if withThreadsCap {
		caps = append(caps, ThreadsCapability)
	}
	return StoredRegistration{
		SessionID: sessionID, MemberID: "member-1", Protocol: 10,
		Capabilities: caps, Platform: "android", Value: raw,
	}
}

func testThreadViewer(withThreadsCap bool) Viewer {
	caps := map[string]bool{"push-notifications-v1": true}
	if withThreadsCap {
		caps[ThreadsCapability] = true
	}
	return Viewer{MemberID: "member-1", Protocol: 10, Capabilities: caps}
}

func TestThreadGateMissingCapability(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	ctx := context.Background()

	// No threads capability: a thread notice is dropped, a notice
	// without a thread still reaches the phone.
	stored := testAwayThreadStored("s1", false)
	if err := svc.Register("s1", testThreadViewer(false), stored); err != nil {
		t.Fatalf("Register: %v", err)
	}
	svc.Notify(ctx, Notice{AgentID: "agent-1", ThreadID: "thread-1", Thread: true, Kind: KindReply, Title: "Agent", Body: "Hello"})
	svc.Wait()
	if sender.callCount() != 0 {
		t.Fatalf("thread notice without threads capability sent %d times, want 0", sender.callCount())
	}
	svc.Notify(ctx, Notice{AgentID: "agent-1", Kind: KindReply, Title: "Agent", Body: "Hello"})
	svc.Wait()
	if sender.callCount() != 1 {
		t.Fatalf("non-thread notice sent %d times, want 1", sender.callCount())
	}
}

func TestThreadGateThreadRepliesFalse(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	ctx := context.Background()

	stored := testAwayThreadStored("s1", true)
	if err := svc.Register("s1", testThreadViewer(true), stored); err != nil {
		t.Fatalf("Register: %v", err)
	}
	svc.SetThreadReplies("s1", false)

	// Non-routine thread notice: suppressed.
	svc.Notify(ctx, Notice{AgentID: "agent-1", ThreadID: "thread-1", Thread: true, Kind: KindReply, Title: "Agent", Body: "Hello"})
	svc.Wait()
	if sender.callCount() != 0 {
		t.Fatalf("thread notice with threadReplies=false sent %d times, want 0", sender.callCount())
	}
	// Routine thread notice: bypasses the gate.
	svc.Notify(ctx, Notice{AgentID: "agent-1", ThreadID: "thread-1", Thread: true, Routine: true, Kind: KindReply, Title: "Agent", Body: "Done"})
	svc.Wait()
	if sender.callCount() != 1 {
		t.Fatalf("routine thread notice sent %d times, want 1", sender.callCount())
	}
	// Notice without a thread: never gated.
	svc.Notify(ctx, Notice{AgentID: "agent-1", Kind: KindReply, Title: "Agent", Body: "Hello"})
	svc.Wait()
	if sender.callCount() != 2 {
		t.Fatalf("non-thread notice sent %d times, want 2 total", sender.callCount())
	}
}

func TestThreadGateThreadRepliesTrueAndUnset(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	ctx := context.Background()

	stored := testAwayThreadStored("s1", true)
	if err := svc.Register("s1", testThreadViewer(true), stored); err != nil {
		t.Fatalf("Register: %v", err)
	}
	// Unset (nil) threadReplies means the app default: replies on.
	svc.Notify(ctx, Notice{AgentID: "agent-1", ThreadID: "thread-1", Thread: true, Kind: KindReply, Title: "Agent", Body: "Hello"})
	svc.Wait()
	if sender.callCount() != 1 {
		t.Fatalf("thread notice with unset threadReplies sent %d times, want 1", sender.callCount())
	}
	svc.SetThreadReplies("s1", true)
	svc.Notify(ctx, Notice{AgentID: "agent-1", ThreadID: "thread-1", Thread: true, Kind: KindReply, Title: "Agent", Body: "Hello"})
	svc.Wait()
	if sender.callCount() != 2 {
		t.Fatalf("thread notice with threadReplies=true sent %d times, want 2 total", sender.callCount())
	}
}

func TestThreadGateSuppressedIsNotHeld(t *testing.T) {
	sender := &mockSender{}
	svc, _, _ := newTestService(t, sender)
	ctx := context.Background()

	// Connected, not away: a reaching notice would be held for the
	// live channel and flushed on disconnect. A gated-out notice must
	// be dropped instead — it must never flush later.
	stored := testAndroidStored("s1")
	if err := svc.Register("s1", testThreadViewer(true), stored); err != nil {
		t.Fatalf("Register: %v", err)
	}
	svc.SetThreadReplies("s1", false)
	svc.Notify(ctx, Notice{AgentID: "agent-1", ThreadID: "thread-1", Thread: true, Kind: KindReply, Title: "Agent", Body: "Hello"})
	svc.Wait()
	if sender.callCount() != 0 {
		t.Fatalf("suppressed thread notice sent %d times, want 0", sender.callCount())
	}
	svc.Disconnected("s1")
	time.Sleep(50 * time.Millisecond)
	svc.Wait()
	if sender.callCount() != 0 {
		t.Fatalf("suppressed thread notice flushed on disconnect %d times, want 0", sender.callCount())
	}
}
