package teamapi

// Team roles and the admin gate.
//
// The member role is "owner" | "admin" | "member" (TeamRole in
// packages/contracts/src/ipc-team-host.ts, fork pin e65d5921e7). The
// bridge learns it twice for the same peer: the Signal peer-ready
// announcement attests it (webrtc signal decoder admits exactly these
// three) and the verified client ticket claims it (account.VerifyClientTicket
// admits the same three). `canAdministerServer` is owner or admin.
//
// requireAdmin (src/main/team-api/request-helpers.ts) throws 403
// `error.team.adminRequired` when the member cannot administer the
// server. The Go wire uses a machine code instead of the localized
// message: 403 `admin_required`. The local control socket has no peer
// (empty PeerContext) and is the owner's socket, so admin routes stay
// open there; only authenticated remote peers are gated.
//
// Hidden agents use the same 404 as Bun (team-api-server.ts #handle):
// a hidden agent id in the path, query or body answers
// `agent_not_found`, and GET /v1/agents drops hidden agents from the
// list. The hidden set itself comes from internal/hidden through
// Router.WithHiddenAgents; without it every agent is visible.

// RoleOwner is the team owner: administers the server.
const RoleOwner = "owner"

// RoleAdmin is a team admin: administers the server.
const RoleAdmin = "admin"

// RoleMember is a plain team member: cannot administer the server.
const RoleMember = "member"

// CanAdministerServer reports whether the role may administer the
// server (Bun canAdministerServer: owner or admin). An empty or
// unknown role cannot.
func CanAdministerServer(role string) bool {
	return role == RoleOwner || role == RoleAdmin
}

// IsRemote reports whether the peer context came from an authenticated
// remote peer (over the bridge) rather than the local control socket.
func (p PeerContext) IsRemote() bool {
	return p.SessionID != "" || p.MemberID != ""
}

// IsAdmin reports whether the peer may administer the server. The
// local socket (empty peer) is not remote and never reaches this
// check; a remote peer without a known admin role is refused.
func (p PeerContext) IsAdmin() bool {
	return CanAdministerServer(p.Role)
}

// errAdminRequired is the 403 for a remote peer that may not call an
// admin route (Bun: 403 error.team.adminRequired).
func errAdminRequired() *Error {
	return &Error{Code: "admin_required", Message: "Administrator access is required.", Status: 403}
}
