// Attach helpers that link email-files-v1 (lane
// email_files): they certify the bridge binary REF and
// force the Files opt-ins, so the coordinator's wiring
// is one call per side and neither side can announce
// without the other.
//
// The contract they encode (the one the email_imap lane
// left as FilesBridgeWired, and email_attach left as
// the Files/FilesBridgeWired wiring flags):
//
//   - email-files-v1 announces only when Dial+Access
//     are linked AND the raw-body REF is registered in
//     the remote dispatch ahead of the Router
//     (internal/remote refEmailAttachment, served as a
//     bridge file result). The JSON dispatcher handler
//     over base64 stays as the local fallback only.
//   - So the certification flips in the SAME batch as
//     the REF dispatch: flipping FilesBridgeWired
//     without the dispatch would announce a capability
//     whose peer transport answers a shape the app's
//     fileOnly codec rejects.
//
// Two call sites, both thin wrappers over the existing
// gated attaches (nothing here re-implements the
// per-capability conditions WithEmailIMAPCapabilities
// and NewEmailIMAPWiring already enforce — a nil store,
// missing Dial/Access or typed-nil seams still link
// nothing and announce nothing):
//
//   - Router.WithEmailFilesCapabilities(deps): forces
//     deps.FilesBridgeWired = true and delegates. Call
//     it only from the batch that registers the REF.
//   - NewEmailFilesWiring(store, opts): forces
//     opts.Files = true and opts.FilesBridgeWired =
//     true before NewEmailIMAPWiring, for daemon code
//     that builds the wiring instead of a raw deps
//     literal. The returned wiring's Attach announces
//     through the same inner attach.
//
// The service side mirror is EmailFilesServiceForDeps:
// the daemon hands its result to the glue
// (remote.SetEmailFilesService) in the same batch; nil
// (no store/Dial/Access) unwires the REF, which then
// answers the honest "server" refusal instead of
// fabricating bytes.
package teamapi

// WithEmailFilesCapabilities is WithEmailIMAPCapabilities
// with the bridge certification flipped: it delegates
// with FilesBridgeWired forced true, so email-files-v1
// announces when its other conditions (Dial+Access
// linked, attachment handler installed) hold. The
// caller must have registered the bridge binary REF
// (internal/remote refEmailAttachment) in the same
// batch — this method is the attestation, and naming
// the call site is what keeps it honest. Returns the
// announced names for the daemon log, like the other
// With* attaches. Call once at startup.
func (r *Router) WithEmailFilesCapabilities(deps EmailIMAPDeps) []string {
	if r == nil {
		return nil
	}
	deps.FilesBridgeWired = true
	return r.WithEmailIMAPCapabilities(deps)
}

// NewEmailFilesWiring is NewEmailIMAPWiring with the
// Files opt-ins forced: opts.Files and
// opts.FilesBridgeWired are set before delegation, so
// Deps links Dial+Access for the attachment producer
// exactly when the wiring's own gates pass (real or
// overridden seams present, store non-nil). Every
// other flag keeps its meaning from EmailIMAPWiring —
// in particular MultiAccount/DomainRules/Suggest/Sync
// stay off unless requested, and linking Files still
// links domain-rules downstream when DomainRules is on
// (shared Dial+Access producer, documented in
// email_attach_wiring.go).
func NewEmailFilesWiring(store *EmailStore, opts EmailIMAPWiringOptions) EmailIMAPWiring {
	opts.Files = true
	opts.FilesBridgeWired = true
	return NewEmailIMAPWiring(store, opts)
}

// EmailFilesServiceForDeps builds the bridge REF's
// producer from attach deps: an EmailFilesResolver when
// the store, Dial and Access are all present (typed
// nils count as absent), else nil. It is the value the
// daemon passes to remote.SetEmailFilesService alongside
// the router attach that announced email-files-v1, so
// the REF and the announcement always describe the same
// producer.
func EmailFilesServiceForDeps(deps EmailIMAPDeps) EmailFilesService {
	if deps.Email == nil || !emailAttachNonNil(deps.Dial) || !emailAttachNonNil(deps.Access) {
		return nil
	}
	return NewEmailFilesResolver(deps)
}

// EmailFilesService returns the REF producer for this
// wiring's gated deps, or nil when the Files link did
// not land (flag off is impossible here —
// NewEmailFilesWiring forces it — so nil means a seam
// is missing: no store, or Dial/Access absent). Safe on
// the zero wiring.
func (w EmailIMAPWiring) EmailFilesService() EmailFilesService {
	return EmailFilesServiceForDeps(w.Deps)
}
