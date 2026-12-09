// Context-session port (lane context_session): the concrete
// PromptsExtSessionPort behind PromptsExtContextOps, backed by the
// live ACP session registry (acp.ContextSessionRegistry).
//
// Evidence (fork pin 5221b9a222; see prompts_ext.go header for the
// full contract audit):
//
//   - The port contract is prompts_ext.go's PromptsExtSessionPort:
//     CompactSession rotates/compacts the LIVE provider session of
//     (agent, thread) — ErrPromptsExtSessionUnavailable when there is
//     none — and ResetSession drops it (absent = nil). The adapter
//     above this port (PromptsExtContextOps) owns the Bun reserve
//     hold and maps refusals to the 409s; this file owns only the
//     session mechanics, delegated to the registry.
//   - Registry rotation is the Bun handoff available to this host:
//     ResetSession + EnsureSession on the long-lived client
//     (session/new again), no ACP compact method, no summary
//     carry-over (compaction-engine bookkeeping has no producer
//     here). See acp/context_session_registry.go for the honest
//     scope of Rotate/Compact.
//
// Activation (the part this file must not fake): passing the ops
// built here into WithConvExt ANNOUNCES context-compact-v1 and
// context-reset-v1 (conv_ext.go gate: non-nil ContextOps) and, with
// channels, chat-history-v1. That announcement is only true once the
// turns driver actually runs its turns on registry sessions — today
// turns.go builds one ephemeral client per turn and shuts it down, so
// no (agent, thread) session lives between turns and Compact answers
// unavailable while Reset is a no-op. The coordinator wires
// registry + factory + turns adoption + these ops in ONE change
// (exact lines in docs/lanes/context_session.md); until then this
// port stays unwired and nothing is announced.
package teamapi

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/Deivisan/OpenBot-Server/go/internal/acp"
)

// ContextSessionRegistry is the narrow registry surface this port
// needs, defined by the consumer (teamapi) the way the repo defines
// its other seams. *acp.ContextSessionRegistry satisfies it.
type ContextSessionRegistry interface {
	Compact(ctx context.Context, agentID, threadID string) error
	Reset(ctx context.Context, agentID, threadID string) error
}

var _ ContextSessionRegistry = (*acp.ContextSessionRegistry)(nil)

// Compile-time check: the port adapter satisfies the prompts2 seam.
var _ PromptsExtSessionPort = (*ContextSessionPort)(nil)

// ContextSessionPort adapts a ContextSessionRegistry to
// PromptsExtSessionPort. Its one real job beyond delegation is the
// sentinel translation: the registry's
// acp.ErrContextSessionUnavailable (no live session) becomes
// ErrPromptsExtSessionUnavailable so PromptsExtContextOps answers
// the Bun 409 compactContextUnavailable instead of a wrapped 500.
// Reset's absent-session case never reaches the translation — the
// registry answers nil there (already clear), matching the port
// contract — but the mapping is kept symmetric for safety.
type ContextSessionPort struct {
	reg ContextSessionRegistry
}

// NewContextSessionPort wraps a registry, or returns nil when reg
// is nil (including a typed-nil registry pointer): no registry, no
// port, no producer — the typed-nil trap prompts2 documents starts
// here, so Ready and the constructors below are the only safe gates.
func NewContextSessionPort(reg ContextSessionRegistry) *ContextSessionPort {
	if contextSessionRegistryIsNil(reg) {
		return nil
	}
	return &ContextSessionPort{reg: reg}
}

// contextSessionRegistryIsNil reports whether reg is nil or carries
// a typed nil (e.g. a (*acp.ContextSessionRegistry)(nil) stored in
// the interface, which != nil).
func contextSessionRegistryIsNil(reg ContextSessionRegistry) bool {
	if reg == nil {
		return true
	}
	rv := reflect.ValueOf(reg)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Chan, reflect.Func, reflect.Interface:
		return rv.IsNil()
	default:
		return false
	}
}

// Ready reports whether the port carries a real registry.
func (p *ContextSessionPort) Ready() bool {
	return p != nil && !contextSessionRegistryIsNil(p.reg)
}

// CompactSession implements PromptsExtSessionPort: handoff-rotate the
// live session of (agentID, threadID) through the registry.
func (p *ContextSessionPort) CompactSession(ctx context.Context, agentID, threadID string) error {
	if !p.Ready() {
		return ErrPromptsExtSessionUnavailable
	}
	if ctx == nil {
		ctx = context.TODO()
	}
	return contextSessionPortErr(p.reg.Compact(ctx, agentID, threadID))
}

// ResetSession implements PromptsExtSessionPort: drop the live
// session's context through the registry (absent session = nil).
func (p *ContextSessionPort) ResetSession(ctx context.Context, agentID, threadID string) error {
	if !p.Ready() {
		return ErrPromptsExtSessionUnavailable
	}
	if ctx == nil {
		ctx = context.TODO()
	}
	return contextSessionPortErr(p.reg.Reset(ctx, agentID, threadID))
}

// contextSessionPortErr translates the registry's unavailable
// sentinel to this seam's; every other error passes through wrapped
// by the PromptsExtContextOps adapter above us (errors.Is still
// finds a cancelled context, *Error refusals pass through there).
func contextSessionPortErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, acp.ErrContextSessionUnavailable) {
		return ErrPromptsExtSessionUnavailable
	}
	if errors.Is(err, ErrPromptsExtSessionUnavailable) {
		return err
	}
	return fmt.Errorf("context_session: registry session operation: %w", err)
}

// NewContextSessionOps is the one-liner the coordinator wires into
// WithConvExt/WithChatHistoryCapabilities:
//
//	teamapi.NewContextSessionOps(registry)
//
// It returns a nil *PromptsExtContextOps when reg is nil — assign it
// through a nil-checked local (typed-nil trap: never stuff the
// result into a ConvExtContextOps interface unconditionally... the
// *PromptsExtContextOps nil must be converted with the `if` pattern
// in docs/lanes/prompts2.md). It exists so the registry->port->ops
// chain has exactly one construction site.
func NewContextSessionOps(reg ContextSessionRegistry) *PromptsExtContextOps {
	port := NewContextSessionPort(reg)
	if port == nil {
		return nil
	}
	return NewPromptsExtContextOps(port)
}
