package teamapi

// Attachment facts hook: the seam that runs AttachmentFacts.Enrich
// (attachment_extras.go) over Router answers, and the announcement
// flips that wait on it.
//
//   - attachment-dimensions-v1 and attachment-thumbhash-v1 are
//     side-projections with no routes of their own: they announce
//     only once WithAttachmentFacts attaches a live facts source
//     AND DispatchQuery enriches results through
//     applyAttachmentFactsEnrichment. Until then their defs do not
//     exist and nothing is announced — the same zero-route-def
//     shape skill-problems-v1 uses.
//   - attachment-preview-v1, attachment-ranges-v1 and
//     inline-file-bodies-v1 ride the remote REF handlers
//     (internal/remote bridge_binary.go), not Router routes, so
//     Router.Validate cannot see their producer. They announce
//     through WithAttachmentBinaryREF, which the coordinator calls
//     in the same batch that wires those REF handlers into
//     remote dispatch and extends webrtc.FileMeta — never before.
//
// The Router field this file reads (attachmentFacts) and the
// DispatchQuery call site are coordinator-owned one-liners in
// teamapi.go (exact anchors in the lane report); this file owns
// the setter and the enrichment helper.

// WithAttachmentFacts attaches the attachment facts source the
// dispatcher enriches successful results with, and announces
// attachment-dimensions-v1 + attachment-thumbhash-v1. Call it once
// at startup with NewAttachmentFacts(source). A nil facts (or one
// built over a nil source, whose Enrich is a no-op) attaches
// nothing and announces nothing: advertising the projection
// without a producer would be a button that never fills. It
// returns the capability names it announced, for the daemon to log.
func (r *Router) WithAttachmentFacts(facts *AttachmentFacts) []string {
	if r == nil || facts == nil || facts.source == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.attachmentFacts = facts
	r.ensureCapabilityDefLocked(AttachmentDimensionsCapability, nil)
	r.ensureCapabilityDefLocked(AttachmentThumbhashCapability, nil)
	r.setAnnouncedLocked(AttachmentDimensionsCapability)
	r.setAnnouncedLocked(AttachmentThumbhashCapability)
	return []string{AttachmentDimensionsCapability, AttachmentThumbhashCapability}
}

// WithAttachmentBinaryREF announces the three capabilities served
// by the remote binary REF handlers (attachment preview, byte
// ranges, inline file bodies). It carries no routes: the handlers
// live in internal/remote dispatch, outside the Router table, so
// the defs are the zero-route shape. The coordinator calls it only
// once those handlers are actually wired (dispatch lines + the
// FileMeta mimeType/inline fields), in the same batch; calling it
// earlier would announce a seam that answers 404. It returns the
// capability names it announced, for the daemon to log.
func (r *Router) WithAttachmentBinaryREF() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	names := []string{AttachmentPreviewCapability, AttachmentRangesCapability, InlineFileBodiesCapability}
	for _, name := range names {
		r.ensureCapabilityDefLocked(name, nil)
		r.setAnnouncedLocked(name)
	}
	return names
}

// attachmentFactsSnapshot returns the attached facts source (nil
// when none is attached), read under RLock.
func (r *Router) attachmentFactsSnapshot() *AttachmentFacts {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.attachmentFacts
}

// applyAttachmentFactsEnrichment stamps width/height/thumbhash
// onto image attachment objects in a successful result body via
// the attached facts (AttachmentFacts.Enrich). It is a no-op when
// no facts are attached, when the body is nil, or on a non-2xx
// result. The coordinator calls it from DispatchQuery on the
// handler-success path only (exact anchor in the lane report).
func (r *Router) applyAttachmentFactsEnrichment(result Result) Result {
	facts := r.attachmentFactsSnapshot()
	if facts == nil || result.Body == nil || result.Status < 200 || result.Status >= 300 {
		return result
	}
	result.Body = facts.Enrich(result.Body)
	return result
}
