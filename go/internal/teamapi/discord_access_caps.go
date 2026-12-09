// Capability def for discord-access-v1 (lane discord_access_finish).
// The routes/service/gate live in internal/connectors
// (discord_access.go + discord_access_finish.go); this file owns the
// manifest entry and the announcement gate.
//
// Contract (fork pin, packages/contracts/src/team-protocol/
// discord-access-v1.ts): three admin POSTs under
// /v1/admin/connectors/discord/ (access, roles, access/update).
//
// Announcement is only truthful when the daemon wired the access gate
// into the Discord ingress in the same batch: an announced capability
// with no enforcement would advertise a restriction that does not
// drop anything. The daemon passes present=true only after both the
// service and the gate are attached.
package teamapi

const DiscordAccessCapability = "discord-access-v1"

var discordAccessRouteRefs = []RouteRef{
	{Method: "POST", Path: "/v1/admin/connectors/discord/access"},
	{Method: "POST", Path: "/v1/admin/connectors/discord/roles"},
	{Method: "POST", Path: "/v1/admin/connectors/discord/access/update"},
}

// WithDiscordAccessCapability declares discord-access-v1 and announces
// it when present. Idempotent; returns the announced name.
func (r *Router) WithDiscordAccessCapability(present bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ensureCapabilityDefLocked(DiscordAccessCapability, discordAccessRouteRefs)
	if !present {
		return nil
	}
	r.setAnnouncedLocked(DiscordAccessCapability)
	return []string{DiscordAccessCapability}
}
