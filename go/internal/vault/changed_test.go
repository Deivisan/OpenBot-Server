package vault

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
)

// changedRecorder is a fake ChangedHook that records every state it
// receives. It is safe for concurrent NotifyChanged calls.
type changedRecorder struct {
	mu     sync.Mutex
	states []State
}

func (r *changedRecorder) hook() ChangedHook {
	return func(s State) {
		r.mu.Lock()
		r.states = append(r.states, s)
		r.mu.Unlock()
	}
}

func (r *changedRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.states)
}

func (r *changedRecorder) last() State {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.states[len(r.states)-1]
}

func newChangedTestVault(t *testing.T) *Vault {
	t.Helper()
	v, err := New(t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return v
}

func TestChangedEventMapAndParse(t *testing.T) {
	ev := NewChangedEvent()
	if ev.Type != EventVaultChanged {
		t.Fatalf("Type = %q, want %q", ev.Type, EventVaultChanged)
	}
	m := ev.Map()
	if len(m) != 1 || m["type"] != "vault-changed" {
		t.Fatalf("Map() = %v, want exactly {type: vault-changed}", m)
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if got := string(raw); got != `{"type":"vault-changed"}` {
		t.Fatalf("json = %s, want {\"type\":\"vault-changed\"}", got)
	}
	parsed, err := ParseChangedEvent([]byte(`{"type":"vault-changed"}`))
	if err != nil {
		t.Fatalf("ParseChangedEvent(valid): %v", err)
	}
	if parsed != ev {
		t.Fatalf("parsed = %+v, want %+v", parsed, ev)
	}
	for _, bad := range []string{
		`{"type":"skills-changed"}`,
		`{}`,
		`not json`,
		`[]`,
	} {
		if _, err := ParseChangedEvent([]byte(bad)); err == nil {
			t.Fatalf("ParseChangedEvent(%s) succeeded, want error", bad)
		}
	}
}

// TestOnChangedNotifyFiresWithState pins the seam the teamapi
// mutation sites use: the core mutations do not fire on their own
// (they live in vault.go, which this lane does not edit); a site
// calls NotifyChanged after the mutation commits, and the hook
// receives the fresh wire state — summaries only, never a secret.
func TestOnChangedNotifyFiresWithState(t *testing.T) {
	v := newChangedTestVault(t)
	if _, err := v.Save(SaveInput{
		Kind:     KindLogin,
		Website:  "https://example.com",
		Username: "deivi",
		Password: ptr("s3cr3t-pw"),
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	rec := &changedRecorder{}
	unsub := v.OnChanged(rec.hook())
	defer unsub()
	if got := rec.count(); got != 0 {
		t.Fatalf("hook fired %d times before NotifyChanged, want 0 (no retroactive replay)", got)
	}
	v.NotifyChanged()
	if got := rec.count(); got != 1 {
		t.Fatalf("hook fired %d times after NotifyChanged, want 1", got)
	}
	st := rec.last()
	if st.Status != StatusReady || len(st.Items) != 1 {
		t.Fatalf("hook state = %+v, want ready with 1 item", st)
	}
	if st.Items[0].Kind != KindLogin || !st.Items[0].HasPassword {
		t.Fatalf("hook item = %+v, want login with hasPassword", st.Items[0])
	}
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("Marshal hook state: %v", err)
	}
	if strings.Contains(string(raw), "s3cr3t-pw") {
		t.Fatalf("hook state leaks the plaintext secret: %s", raw)
	}
	// A second notify after another committed mutation reflects the
	// new contents, still exactly one call per NotifyChanged.
	if _, err := v.Save(SaveInput{Kind: KindContact, ContactFields: ContactFields{Label: "c"}}); err != nil {
		t.Fatalf("Save contact: %v", err)
	}
	v.NotifyChanged()
	if got := rec.count(); got != 2 {
		t.Fatalf("hook fired %d times, want 2", got)
	}
	if got := len(rec.last().Items); got != 2 {
		t.Fatalf("second hook state items = %d, want 2", got)
	}
}

// TestNotifyChangedSitePattern pins the coordinator-site discipline
// executably: notify only on committed success. Failed validations,
// missing-id deletes and unreadable stores must not fire — the Bun
// `#change` suppression (refusals and same-record no-ops never emit).
func TestNotifyChangedSitePattern(t *testing.T) {
	v := newChangedTestVault(t)
	rec := &changedRecorder{}
	defer v.OnChanged(rec.hook())()

	notifyOnSuccess := func(err error) {
		if err == nil {
			v.NotifyChanged()
		}
	}

	// Successful save fires once.
	st, err := v.Save(SaveInput{Kind: KindLogin, Website: "https://a.example", Username: "u", Password: ptr("pw")})
	notifyOnSuccess(err)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if got := rec.count(); got != 1 {
		t.Fatalf("after successful save: %d calls, want 1", got)
	}
	id := st.Items[0].ID

	// A save the core refuses (validation) does not fire.
	_, err = v.Save(SaveInput{Kind: KindAPIKey, Name: "bad-name"})
	notifyOnSuccess(err)
	if err == nil {
		t.Fatal("Save with invalid apiKey name succeeded, want validation error")
	}
	if got := rec.count(); got != 1 {
		t.Fatalf("after refused save: %d calls, want 1", got)
	}

	// Deleting a missing id does not fire.
	_, err = v.Delete("no-such-id")
	notifyOnSuccess(err)
	if err == nil {
		t.Fatal("Delete of missing id succeeded, want not-found error")
	}
	if got := rec.count(); got != 1 {
		t.Fatalf("after refused delete: %d calls, want 1", got)
	}

	// A successful delete fires.
	_, err = v.Delete(id)
	notifyOnSuccess(err)
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := rec.count(); got != 2 {
		t.Fatalf("after successful delete: %d calls, want 2", got)
	}
	if got := len(rec.last().Items); got != 0 {
		t.Fatalf("hook state after delete has %d items, want 0", got)
	}

	// Reset fires on success (Bun reset always emits once it clears,
	// even when the vault was already empty).
	_, err = v.Reset()
	notifyOnSuccess(err)
	if err != nil {
		t.Fatalf("Reset: %v", err)
	}
	if got := rec.count(); got != 3 {
		t.Fatalf("after successful reset: %d calls, want 3", got)
	}
}

func TestOnChangedUnsubscribeAndNilSafety(t *testing.T) {
	v := newChangedTestVault(t)
	rec := &changedRecorder{}
	unsub := v.OnChanged(rec.hook())
	unsub()
	unsub() // second call is a safe no-op
	v.NotifyChanged()
	if got := rec.count(); got != 0 {
		t.Fatalf("unsubscribed hook fired %d times, want 0", got)
	}

	// A nil hook registers nothing; its unsubscribe is callable.
	noopUnsub := v.OnChanged(nil)
	noopUnsub()
	v.NotifyChanged()
	if got := rec.count(); got != 0 {
		t.Fatalf("recorder fired %d times, want 0", got)
	}

	// NotifyChanged with no hooks at all is a no-op.
	newChangedTestVault(t).NotifyChanged()

	// A nil *Vault tolerates both calls (methods check the receiver
	// before touching the registry).
	var nilVault *Vault
	nilVault.NotifyChanged()
	fired := false
	nilUnsub := nilVault.OnChanged(func(State) { fired = true })
	nilUnsub()
	if fired {
		t.Fatal("hook on a nil vault fired")
	}
}

func TestOnChangedPanicIsolationAndSnapshot(t *testing.T) {
	v := newChangedTestVault(t)
	rec := &changedRecorder{}

	// A panicking hook is recovered: the remaining hooks in the same
	// notification still run, and NotifyChanged does not panic.
	v.OnChanged(func(State) { panic("boom") })
	defer v.OnChanged(rec.hook())()
	v.NotifyChanged()
	if got := rec.count(); got != 1 {
		t.Fatalf("recorder behind a panicking hook fired %d times, want 1", got)
	}

	// Snapshot semantics: a hook subscribed from inside a hook is
	// not called by the in-flight notification, only by the next.
	late := &changedRecorder{}
	v.OnChanged(func(State) {
		v.OnChanged(late.hook())
	})
	v.NotifyChanged()
	if got := late.count(); got != 0 {
		t.Fatalf("late hook fired %d times in its subscribing notification, want 0", got)
	}
	v.NotifyChanged()
	if got := late.count(); got != 1 {
		t.Fatalf("late hook fired %d times after next notify, want 1", got)
	}
}

// TestOnChangedHookMayReadState pins that hooks run with no vault
// lock held: a hook calling State() (which locks v.mu) completes and
// observes the mutated contents instead of deadlocking.
func TestOnChangedHookMayReadState(t *testing.T) {
	v := newChangedTestVault(t)
	if _, err := v.Save(SaveInput{Kind: KindContact, ContactFields: ContactFields{Label: "c"}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	seen := -1
	defer v.OnChanged(func(State) {
		seen = len(v.State().Items)
	})()
	v.NotifyChanged()
	if seen != 1 {
		t.Fatalf("hook calling State() saw %d items, want 1", seen)
	}
}

// TestOnChangedConcurrentNotify hammers NotifyChanged from several
// goroutines while another goroutine churns subscriptions. The
// recorder (subscribed for the whole run) must observe exactly one
// call per NotifyChanged. Run under -race by the coordinator's
// batch gate.
func TestOnChangedConcurrentNotify(t *testing.T) {
	v := newChangedTestVault(t)
	rec := &changedRecorder{}
	defer v.OnChanged(rec.hook())()

	const workers, perWorker = 8, 20
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				v.NotifyChanged()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			unsub := v.OnChanged(func(State) {})
			unsub()
		}
	}()
	wg.Wait()
	if got, want := rec.count(), workers*perWorker; got != want {
		t.Fatalf("recorder fired %d times, want %d (one per NotifyChanged)", got, want)
	}
}
