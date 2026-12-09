package turns

// Live-turn lookup for StopTask (issue #35). StopTask used to read
// the active turn only from ThreadMeta (the persisted
// projection_threads.active_turn_id), which runTurn sets from its
// goroutine AFTER beginTurn has registered the turn and spawned it.
// A stop landing in that window saw no active turn, skipped the
// interrupt and answered `{}` with the turn still running. Bun reads
// the turn from the in-memory execution snapshot
// (`loadedExecutionSnapshot(threadId)?.activeTurnId`, #stopTask in
// agent-service.ts), which exists from the moment the turn starts —
// the Go equivalent is the driver's own turn registry, registered
// synchronously in beginTurn before the goroutine launches.
//
// Wiring (coordinator, turns.go StopTask): replace
//
//	if activeTurnID != nil {
//		d.Interrupt(agentID)
//	}
//	if cancelled > 0 {
//		d.emitQueueChanged(ctx, agentID)
//	}
//
// with
//
//	stopped := d.stopTaskTurn(agentID, threadID, activeTurnID)
//	if cancelled > 0 || stopped {
//		d.emitQueueChanged(ctx, agentID)
//	}
//
// so the stop interrupts the turn this thread is actually running
// (registry first, persisted id as a cross-check — never another
// thread's turn via the agent-wide Interrupt) and the app gets its
// queue-changed event whenever the stop changed anything, queue
// entries or a running turn. (Bun additionally emits
// `agent-tasks-changed` with a full task snapshot; the Go driver has
// no such event shape anywhere — see welcome_naming.go — and the
// interrupted turn's own turn-completed frame already tells the app
// the task went idle. Adding that event is daemon-level plumbing,
// out of this fix's scope.)
func (d *Driver) liveTurnForThread(agentID, threadID string, activeTurnID *string) *turnRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	if activeTurnID != nil {
		if rec := d.turns[*activeTurnID]; rec != nil && rec.agentID == agentID && rec.threadID == threadID && turnStillRunning(rec) {
			return rec
		}
	}
	if turnID, ok := d.byAgent[agentID]; ok {
		if rec := d.turns[turnID]; rec != nil && rec.threadID == threadID && turnStillRunning(rec) {
			return rec
		}
	}
	for _, rec := range d.turns {
		if rec.agentID == agentID && rec.threadID == threadID && turnStillRunning(rec) {
			return rec
		}
	}
	return nil
}

// turnStillRunning reports whether a turn record has not finished:
// its done channel closes exactly once, when the turn unwinds.
func turnStillRunning(rec *turnRecord) bool {
	select {
	case <-rec.done:
		return false
	default:
		return true
	}
}

// stopTaskTurn interrupts the live turn running on this thread, if
// any (the record ThreadMeta names, or the one the registry shows
// for the thread — the window case). It returns whether a turn was
// interrupted. It never touches another thread's turn: interrupting
// by agent alone (Interrupt) could kill a turn belonging to a
// different task than the one being stopped.
func (d *Driver) stopTaskTurn(agentID, threadID string, activeTurnID *string) bool {
	rec := d.liveTurnForThread(agentID, threadID, activeTurnID)
	if rec == nil {
		return false
	}
	return d.interruptRecord(rec)
}
