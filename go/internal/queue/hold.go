package queue

// Queue-hold state (provider restart), mirroring the Rust
// `crates/openbot-queue/src/hold.rs`. The hold is lifecycle state for
// the queue snapshot: the app announces a provider CLI restart and the
// snapshot carries the hold until the app cancels it. This host has no
// provider-swap lifecycle of its own, so there is no automatic expiry.
//
// The hold state lives on the Runtime (not in package state) so tests
// stay independent. The pure projection helpers below are shared by the
// runtime and the tests.

// IsProviderID reports whether s is a provider id or ref: a known id
// matches `^[a-z][a-z0-9-]{0,63}$` (AgentProviderRef in
// `agent-providers.ts`).
func IsProviderID(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 0 {
			if c < 'a' || c > 'z' {
				return false
			}
		} else if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// projectHold projects a stored hold value for the snapshot. Only known
// reasons survive (`provider-restart`, or `sign-in` when the caller says
// the agent is signing in), and only with a valid provider ref — a host
// must never fail a read over a stale field, so an invalid provider is
// dropped rather than invented. The sending flag is accepted for parity
// with the Rust `project` signature; it currently changes nothing.
func projectHold(source map[string]any, sending, signIn bool) (map[string]any, bool) {
	reason, _ := source["reason"].(string)
	known := reason == "provider-restart" || (reason == "sign-in" && signIn)
	if !known {
		return nil, false
	}
	provider, _ := source["provider"].(string)
	if !IsProviderID(provider) {
		return nil, false
	}
	return map[string]any{"reason": reason, "provider": provider}, true
}
