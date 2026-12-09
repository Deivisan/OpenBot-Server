package extras

// notifyAgentsChanged fires the OnAgentsChanged hook after an install
// or import created an agent (issue #29). Bun emits `agents-changed`
// with the fresh full roster on every agent create; the daemon hook
// (daemon.emitAgentsChanged) rebuilds that roster from the store, so
// no agent data rides this seam. Nil-safe: with no hook wired the
// create simply broadcasts nothing, like the other changed hooks.
func (s *Service) notifyAgentsChanged() {
	if s.OnAgentsChanged != nil {
		s.OnAgentsChanged()
	}
}
