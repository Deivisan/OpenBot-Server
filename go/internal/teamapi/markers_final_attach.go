package teamapi

import (
	"github.com/Deivisan/OpenBot-Server/go/internal/routines"
)

// Capability attach for the closing markers (lane markers_final;
// Bun pin 5221b9a222). Decides the five marker surfaces:
// routine-event-markers, routine-run-event-markers,
// setting-link-markers-v1, hosted-site-event-markers and
// near-payment-v1.
//
// Announcement rule (repo invariant: route + real producer +
// hermetic test): this attach announces EXACTLY the two routine
// marker capabilities, and only when Deps.Sink is non-nil — the
// sink must be the same routines.MarkerSink the coordinator
// wired into the routines Store and the Scheduler
// (MarkerEmitter fields, markers_final_emitter.go in the routines
// package) AND the conversation projection branch must be landed
// (markersFinalProjectRow in projectMessageRow's system branch,
// markers_final_sink.go). With a nil sink it announces nothing
// and only ensures the manifest defs, exactly like
// WithRoutineMarkerCapabilities (which stays call-compatible: the
// defs merge idempotently either way round).
//
// The other three stay declared and unannounced, with evidence:
//
//   - setting-link-markers-v1: Bun producer is the Electron tool
//     router intercepting the agent's show_setting tool call and
//     posting a `setting-link:<id>` system card (openbot-tool-
//     router.ts:2918-2970; text from the i18n table with the
//     setting's title). This host's agent is the external ACP
//     opencode process: tool calls run inside it, no Go code
//     intercepts show_setting, and there is no setting-title
//     table to build the card text from (rout_ext.go keeps only
//     the id/scope facts). No producer, no announcement.
//   - hosted-site-event-markers: Bun producer is the desktop
//     HostedSiteCoordinator appending
//     `hosted-site-event:<publish|replace|delete>:<status>:<opId>`
//     markers (hosted-site-coordinator.ts:379,459). This host
//     has no publish flow at all — the daemon does not even call
//     WithHostedSitesCapabilities (hosted_sites_caps.go: the
//     central-auth producer seam is unwired). No producer.
//   - near-payment-v1: pure projection over payment values a
//     wallet stamps into conversation messages (routines_markers.go
//     already mirrors withNearPayments). No wallet exists here,
//     nothing stamps nearPayment, so there is no source to
//     project. Declared, never announced.
//
// Capability constants are reused, not redeclared:
// RoutineEventMarkersCapability / RoutineRunEventMarkersCapability
// / HostedSiteEventMarkersCapability (baseline_caps_ext.go),
// RoutExtSettingLinkMarkersCapability (rout_ext.go) and
// RoutinesMarkersNearPaymentCapability (routines_markers.go).

// MarkersFinalDeps carries the producer wiring for the routine
// markers. Sink must be the live routines.MarkerSink also given
// to the routines Store/Scheduler emitters; nil means no producer
// is wired and nothing is announced.
type MarkersFinalDeps struct {
	Sink routines.MarkerSink
}

// WithMarkersFinalCapabilities ensures the manifest entries of
// the five closing markers and announces the two routine markers
// when deps.Sink is non-nil (see the file header). It returns the
// announced names, for the daemon to log. Idempotent for the defs;
// call it once at startup.
func (r *Router) WithMarkersFinalCapabilities(deps MarkersFinalDeps) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, name := range []string{
		RoutineEventMarkersCapability,
		RoutineRunEventMarkersCapability,
		RoutExtSettingLinkMarkersCapability,
		HostedSiteEventMarkersCapability,
		RoutinesMarkersNearPaymentCapability,
	} {
		r.ensureCapabilityDefLocked(name, nil)
	}
	sink := deps.Sink
	if s, ok := sink.(*MarkersFinalSink); ok && s == nil {
		// Typed nil from NewMarkersFinalSink(nil-store): not a
		// producer, whatever the interface value says.
		sink = nil
	}
	if sink == nil {
		return []string{}
	}
	r.setAnnouncedLocked(RoutineEventMarkersCapability)
	r.setAnnouncedLocked(RoutineRunEventMarkersCapability)
	return []string{RoutineEventMarkersCapability, RoutineRunEventMarkersCapability}
}
