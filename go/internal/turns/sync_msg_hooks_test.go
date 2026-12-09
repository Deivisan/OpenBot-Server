package turns

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// syncMsgHooksRecorder records hook calls (concurrent-safe).
type syncMsgHooksRecorder struct {
	mu  sync.Mutex
	got []string
}

func (r *syncMsgHooksRecorder) hook(agentID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, agentID)
}

func (r *syncMsgHooksRecorder) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.got...)
}

// TestSyncMessageAppendedHookAttachNotifyDetach pins the seam: an
// attached hook sees every notify with the agent id verbatim, an
// empty agent id never reaches it, a nil attach detaches, and a
// re-attach replaces (does not chain) the previous hook. The zero
// Driver is enough — the seam touches no store.
func TestSyncMessageAppendedHookAttachNotifyDetach(t *testing.T) {
	d := &Driver{}
	rec := &syncMsgHooksRecorder{}

	// Unattached: observe-and-drop, no panic.
	d.notifySyncMessageAppended("a1")
	if got := rec.calls(); len(got) != 0 {
		t.Fatalf("unattached notify fired: %v, want nothing", got)
	}

	d.AttachSyncMessageAppendedHook(rec.hook)
	d.notifySyncMessageAppended("a1")
	d.notifySyncMessageAppended("a1")
	d.notifySyncMessageAppended("") // dropped: scoped name would be invalid
	d.notifySyncMessageAppended("b2")
	if got := rec.calls(); len(got) != 3 || got[0] != "a1" || got[1] != "a1" || got[2] != "b2" {
		t.Fatalf("hook calls = %v, want [a1 a1 b2]", got)
	}

	// Nil detach.
	d.AttachSyncMessageAppendedHook(nil)
	d.notifySyncMessageAppended("a1")
	if got := rec.calls(); len(got) != 3 {
		t.Fatalf("hook fired after nil detach: %v, want still 3 calls", got)
	}

	// Re-attach replaces.
	rec2 := &syncMsgHooksRecorder{}
	d.AttachSyncMessageAppendedHook(rec2.hook)
	d.notifySyncMessageAppended("a9")
	if got := rec.calls(); len(got) != 3 {
		t.Fatalf("replaced hook fired: %v, want still 3 calls", got)
	}
	if got := rec2.calls(); len(got) != 1 || got[0] != "a9" {
		t.Fatalf("replacement hook calls = %v, want [a9]", got)
	}
}

// TestSyncMessageAppendedHookNilDriver pins the defensive edges: a
// nil *Driver attaches and notifies as no-ops instead of panicking.
func TestSyncMessageAppendedHookNilDriver(t *testing.T) {
	var d *Driver
	d.AttachSyncMessageAppendedHook(func(string) {})
	d.notifySyncMessageAppended("a1") // must not panic
}

// TestSyncMessageAppendedHookConcurrent hammers notify from many
// goroutines while another goroutine churns attach/detach: the hook
// must observe exactly the notifies issued while it was the fixed
// attachment in phase one, and phase two must stay race-free (the
// -race detector is the assertion; the count is only required to be
// within bounds because detach windows drop notifies by design).
func TestSyncMessageAppendedHookConcurrent(t *testing.T) {
	d := &Driver{}
	rec := &syncMsgHooksRecorder{}
	d.AttachSyncMessageAppendedHook(rec.hook)

	const workers = 8
	const perWorker = 50
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				d.notifySyncMessageAppended("a1")
			}
		}()
	}
	wg.Wait()
	if got := rec.calls(); len(got) != workers*perWorker {
		t.Fatalf("hook calls = %d, want %d (one per notify)", len(got), workers*perWorker)
	}

	// Churn phase: attach/detach racing notifies must not race or
	// deadlock (the hook runs with no registry lock held).
	var churn sync.WaitGroup
	churn.Add(1)
	go func() {
		defer churn.Done()
		for j := 0; j < 200; j++ {
			d.AttachSyncMessageAppendedHook(rec.hook)
			d.AttachSyncMessageAppendedHook(nil)
		}
	}()
	for j := 0; j < 200; j++ {
		d.notifySyncMessageAppended("a1")
	}
	churn.Wait()
}

// syncMsgHooksErrStore fails every message insert, so the
// persistThreadReplyCoreUserMessage failure path can be exercised
// against the real helper.
type syncMsgHooksErrStore struct {
	*teamapi.SQLStore
}

func (syncMsgHooksErrStore) InsertMessage(_ context.Context, _, _, _, _, _, _, _ string) error {
	return errors.New("sync_msg_hooks test store failure")
}

func (syncMsgHooksErrStore) InsertMessageWithAttachments(_ context.Context, _, _, _, _, _, _, _ string, _ []map[string]any) error {
	return errors.New("sync_msg_hooks test store failure")
}

func (syncMsgHooksErrStore) InsertMessageWithAttachmentsAndReplyTo(_ context.Context, _, _, _, _, _, _, _ string, _ []map[string]any, _ string) error {
	return errors.New("sync_msg_hooks test store failure")
}

// TestSyncMessageAppendedOnReplyCorePersist is the integration pin
// for the coordinator anchor in persistThreadReplyCoreUserMessage
// (thread_reply_core.go): a successful reply persist notifies
// exactly once with the agent id; a failed insert (seam error)
// notifies nothing. It fails until that anchor lands — by design,
// so a missed anchor cannot ship silently.
func TestSyncMessageAppendedOnReplyCorePersist(t *testing.T) {
	ctx := context.Background()

	s := testStore(t)
	d, _ := newTestDriver(t, s, "reply")
	rec := &syncMsgHooksRecorder{}
	d.AttachSyncMessageAppendedHook(rec.hook)

	d.persistThreadReplyCoreUserMessage(ctx, "a1", "th1", "turn-sync-1", "queued reply", nil, "m1")
	if got := rec.calls(); len(got) != 1 || got[0] != "a1" {
		t.Fatalf("hook calls after successful persist = %v, want exactly [a1]", got)
	}
	msg := persistedUserMessage(t, s, "turn-sync-1")
	if msg["replyToMessageId"] != "m1" {
		t.Fatalf("persisted message = %v, want replyToMessageId m1 (anchor must not disturb the insert)", msg)
	}

	// Failure path: the seam insert errors, the helper logs and
	// must not notify.
	dFail := &Driver{store: &syncMsgHooksErrStore{SQLStore: s}, logf: t.Logf}
	recFail := &syncMsgHooksRecorder{}
	dFail.AttachSyncMessageAppendedHook(recFail.hook)
	dFail.persistThreadReplyCoreUserMessage(ctx, "a1", "th1", "turn-sync-2", "queued reply", nil, "m1")
	if got := recFail.calls(); len(got) != 0 {
		t.Fatalf("hook fired on failed persist: %v, want nothing", got)
	}
}
