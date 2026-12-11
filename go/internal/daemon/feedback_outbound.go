package daemon

// emitFeedbackCard is the daemon end of the turns feedback card producer
// hook (turns/feedback_outbound.go AttachFeedbackCardHook): Bun's
// publishConversation after a card post/rewrite, in Go terms a hook
// sink. It deliberately emits NO bridge event: feedback.sent /
// feedback.withdrawn are conversation-store eventTypes in Bun, not wire
// frames — the phone learns a card through the conversation projection
// and refetch, and inventing a `{type:"feedback.sent"}` frame here would
// fabricate a shape no Bun client decodes. Until the coordinator lands
// the system-author projection (teamapi conversation.go drops system
// rows today), a card is stored but not yet phone-visible, so this
// emitter is honestly log-only — the same posture as the other *Changed
// emitters without a bridge (reads_events.go), except permanent by
// design rather than bridge-dependent: the log line is the whole sink.
//
// An empty thread or message id is logged and dropped, never sent,
// mirroring emitSkillsChanged's invalid-id discipline.
func (d *Daemon) emitFeedbackCard(threadID, messageID string, withdrawn bool) {
	if threadID == "" || messageID == "" {
		d.logf("daemon: feedback card: invalid thread or message id")
		return
	}
	kind := "sent"
	if withdrawn {
		kind = "withdrawn"
	}
	d.logf("daemon: feedback card %s thread=%s message=%s", kind, threadID, messageID)
	// Feedback cards project as visible chat rows: flush the agent's
	// conversation sets so sync subscribers converge without waiting
	// for the next unrelated flush (Bun persistConversationChanges
	// parity). No bridge event is invented (still log-only there).
	if d.sqlStore != nil {
		if agentID := d.sqlStore.AgentForThread(d.ctx, threadID); agentID != "" {
			d.emitSyncMessageAppended(agentID)
		}
	}
}
