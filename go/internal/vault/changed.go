package vault

import (
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"sync/atomic"
)

// vault-changed seam (vault-v1 VaultEvent, packages/contracts/src/
// team-protocol/vault-v1.ts: `{type: "vault-changed"}` — no payload
// beyond the type; clients refetch the state on receipt).
//
// Bun shape (src/main/vault-service.ts): VaultService owns a listener
// set (`onChanged(listener: (state: VaultState) => void)` returning an
// unsubscribe), and every mutation funnels through the private
// `#change` choke point, which emits only when the store update
// actually replaced the record (`next === before` is a silent no-op:
// an import that imported 0 rows, a typed-login save with the same
// password, removing an absent agent apiKey). `reset` emits
// unconditionally once it clears, and `reload` emits only on a status
// transition. agent-service.notifyVaultChanged turns that into the
// wire event; application-services wires `vault.onChanged(...)`.
//
// Go shape here, and why it is a registry rather than a struct field
// or a wrapper (both rejected on code evidence):
//
//   - `Vault` is defined in vault.go with no hook field, and this
//     lane adds new files only. The core mutations (Save/Delete/Reset
//     in vault.go) therefore cannot fire hooks themselves; the
//     mutation call sites in teamapi call NotifyChanged after a
//     successful core mutation (exact sites in
//     teamapi/vault_changed.go). Hooks are stored in a package-level
//     registry keyed by the *Vault instance instead of a field.
//   - Firing from `persistLocked` (the single write choke point)
//     was rejected: it runs under `v.mu` (every core mutation holds
//     the lock across it), so a hook calling State()/Reveal() would
//     deadlock, and the reset status flip lands after it. Firing
//     after the locked core methods return keeps invocation
//     lock-free.
//   - An embedding wrapper (`type NotifyingVault struct{ *Vault }`
//     with shadowing Save/Delete/Reset) was rejected: every consumer
//     takes the concrete `*vault.Vault` (teamapi.AdminDeps.Vault,
//     daemon's vault field, the import/member-save signatures), so
//     the wrapper cannot be substituted without touching each
//     signature, and the CSV import's per-row Saves would emit once
//     per row where Bun's single `#change` emits once per import.

// EventVaultChanged is the vault-changed event type (vault-v1.ts
// VaultEvent).
const EventVaultChanged = "vault-changed"

// ChangedEvent is a vault-changed event: the vault contents changed.
// It carries no payload beyond the type (the contract decoder
// `vaultEvent` accepts any record whose type is "vault-changed" and
// returns exactly `{type: "vault-changed"}`); clients refetch the
// vault state on receipt.
type ChangedEvent struct {
	Type string `json:"type"`
}

// NewChangedEvent builds a vault-changed event. It cannot fail: the
// event has no fields to validate.
func NewChangedEvent() ChangedEvent {
	return ChangedEvent{Type: EventVaultChanged}
}

// ParseChangedEvent decodes and validates a vault-changed event
// value, mirroring the contract's `vaultEvent`: the JSON must be an
// object whose type is "vault-changed".
func ParseChangedEvent(data []byte) (ChangedEvent, error) {
	var ev ChangedEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		return ChangedEvent{}, fmt.Errorf("vault: event is not valid JSON: %w", err)
	}
	if ev.Type != EventVaultChanged {
		return ChangedEvent{}, fmt.Errorf("vault: unknown event type %q", ev.Type)
	}
	return NewChangedEvent(), nil
}

// Map renders the event as a wire map for the bridge event stream.
func (e ChangedEvent) Map() map[string]any {
	return map[string]any{"type": e.Type}
}

// ChangedHook is a vault-changed listener: it receives the fresh
// wire state after a mutation committed (summaries only, never
// secrets — the same State() the list route serves). The daemon's
// bridge emitter is the production listener; it ignores the state
// beyond logging, because the wire event is a refetch signal.
type ChangedHook func(State)

type changedHookEntry struct {
	id   uint64
	hook ChangedHook
}

type changedEntry struct {
	mu    sync.Mutex
	hooks []changedHookEntry
}

// changedHookEntries holds the listeners of each Vault instance,
// keyed by pointer. An entry is created lazily by OnChanged and
// retained for the life of the process (one small entry per Vault
// instance; the host owns exactly one long-lived vault). Retaining
// avoids a deregistration race where a concurrent subscriber lands
// in an entry just evicted from the map and would never fire.
var changedHookEntries sync.Map // map[*Vault]*changedEntry

var changedHookSeq atomic.Uint64

// OnChanged registers hook to run after a vault mutation commits and
// returns an unsubscribe function (safe to call more than once). The
// Bun equivalent is VaultService.onChanged. Registration is inert
// until NotifyChanged is called by a mutation site: subscribing
// after mutations have already happened replays nothing.
//
// Safe for concurrent use, including from inside a hook (a hook
// subscribed during a notification is not called by that
// notification). A nil vault or a nil hook registers nothing and
// returns a no-op unsubscribe.
func (v *Vault) OnChanged(hook ChangedHook) func() {
	if v == nil || hook == nil {
		return func() {}
	}
	actual, _ := changedHookEntries.LoadOrStore(v, &changedEntry{})
	entry := actual.(*changedEntry)
	id := changedHookSeq.Add(1)
	entry.mu.Lock()
	entry.hooks = append(entry.hooks, changedHookEntry{id: id, hook: hook})
	entry.mu.Unlock()
	return func() {
		entry.mu.Lock()
		defer entry.mu.Unlock()
		for i, h := range entry.hooks {
			if h.id == id {
				entry.hooks = append(entry.hooks[:i], entry.hooks[i+1:]...)
				break
			}
		}
	}
}

// NotifyChanged fires every hook registered for v with the current
// wire state, in registration order. Mutation sites call it exactly
// once after the core mutation has committed (Save/Delete/Reset
// returned a nil error) and never on failure or no-op paths — that
// discipline is the Go spelling of Bun's `#change` no-op suppression
// (see teamapi/vault_changed.go for the per-site mapping). It must
// not be called while another goroutine holds v's lock by hand;
// the core methods hold the lock internally and return before
// callers reach this point.
//
// Hooks run with no vault lock held and no registry lock held, so a
// hook may call State, Reveal or OnChanged. A panicking hook is
// recovered and skipped: one bad listener must neither fail the
// already-committed mutation's caller nor starve the remaining
// listeners (the production emitter logs its own failures).
// NotifyChanged on a vault with no hooks is a no-op.
func (v *Vault) NotifyChanged() {
	if v == nil {
		return
	}
	actual, ok := changedHookEntries.Load(v)
	if !ok {
		return
	}
	entry := actual.(*changedEntry)
	entry.mu.Lock()
	hooks := append([]changedHookEntry(nil), entry.hooks...)
	entry.mu.Unlock()
	if len(hooks) == 0 {
		return
	}
	state := v.State()
	for _, h := range hooks {
		func(hook ChangedHook) {
			defer func() {
				if recovered := recover(); recovered != nil {
					log.Printf("vault: changed hook panicked (listener dropped, state kept): %v", recovered)
				}
			}()
			hook(state)
		}(h.hook)
	}
}
