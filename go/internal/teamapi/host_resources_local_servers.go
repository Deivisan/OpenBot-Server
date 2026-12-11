// Local servers, read-only slice (local-servers-v1, inventory §6
// admin/host lane L3): the listing of this computer's published
// local servers.
//
// Wire contract (team-protocol/local-servers-v1.ts):
//   - POST /v1/admin/host/local-servers {} ->
//     {servers: [{serverId, name, published}] capped at 64,
//     limit} — limit is LOCAL_SERVER_LIMIT (5, ipc-team-host.ts).
//   - POST .../create {name} and POST .../delete {serverId} are
//     NOT served in this lane (see below).
//
// Bun producer (local-servers/local-servers.ts list() +
// local-server-registry.ts): one listing per registry entry that
// has a serverId (registered/published), name from the live
// ready-name when present else the stored name, published = the
// in-memory published set. This host supervises no local servers
// (no spawn, no publish loop), so its honest read producer is
// the shared registry file itself: openbot-local-servers-v1.json
// in userData (the Bun LocalServerRegistry file), read on demand.
// Entries with a serverId list with published=false — truthful
// here, since this process published nothing — and a missing or
// unreadable registry reads as the honest empty list. The stored
// entry's encryptedSecret/fingerprint/publicKey are deliberately
// never decoded, let alone served. LocalServersDeps.List, when
// wired, replaces the file reader (the coordinator seam for a
// future in-process registry).
//
// Announce policy: local-servers-v1 is NOT announced. The Bun
// announcement gate is the full localServers supervision surface
// (create spawns a child server, delete forgets and stops it);
// with no supervision producer, create/delete stay unregistered
// (404) and announcing would advertise them. The list route
// serves honestly for when supervision lands.
//
// Gating mirrors Bun requireOwner (route-local-servers.ts): the
// Admin flag stops remote non-admins at the dispatcher, and the
// handler additionally refuses remote non-owner peers with 403
// `owner_required`; the local socket is never gated.
package teamapi

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/Deivisan/OpenBot-Server/go/internal/store"
)

// Capability name, route and limit (local-servers-v1.ts,
// ipc-team-host.ts LOCAL_SERVER_LIMIT).
const (
	LocalServersCapability = "local-servers-v1"

	LocalServersListRoute = "/v1/admin/host/local-servers"

	LocalServerLimit    = 5
	localServersListCap = 64  // codec list(server, 64)
	localServerNameMax  = 120 // codec string(120)
)

// localServersRegistryFileName is the Bun registry file
// (local-servers/local-server-registry.ts LOCAL_SERVERS_FILE).
const localServersRegistryFileName = "openbot-local-servers-v1.json"

// LocalServerListing is one listed server (wire shape).
type LocalServerListing struct {
	ServerID  string
	Name      string
	Published bool
}

// LocalServersDeps is the attach surface for WithLocalServers.
// Dir is userData (the registry file lives there); List, when
// set, replaces the registry-file reader.
type LocalServersDeps struct {
	Dir  string
	List func(ctx context.Context) ([]LocalServerListing, error)
}

// WithLocalServers appends the read-only local-servers list
// route. It never announces local-servers-v1 (see the file
// header) and returns nil. Call it once at startup.
func (r *Router) WithLocalServers(deps LocalServersDeps) []string {
	route := Route{
		Method:     "POST",
		Pattern:    LocalServersListRoute,
		Capability: LocalServersCapability,
		Handler:    localServersListHandler(deps),
		Admin:      true,
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, route)
	r.ensureCapabilityDefLocked(LocalServersCapability, routeRefsOf([]Route{route}))
	return nil
}

// errOwnerRequired is the 403 for a remote non-owner peer on an
// owner-gated route (Bun requireOwner: error.team.ownerRequired).
func errOwnerRequired() *Error {
	return &Error{Code: "owner_required", Message: "Only the owner of this server can do this.", Status: 403}
}

func localServersListHandler(deps LocalServersDeps) Handler {
	return func(ctx context.Context, req Request) (Result, error) {
		if req.Peer.IsRemote() && req.Peer.Role != RoleOwner {
			return Result{}, errOwnerRequired()
		}
		if err := decodeEmptyBody(req.Body); err != nil {
			return Result{}, err
		}
		listed, err := localServersListings(ctx, deps)
		if err != nil {
			return Result{}, err
		}
		return Result{Status: http.StatusOK, Body: map[string]any{
			"servers": sanitizeLocalServers(listed),
			"limit":   LocalServerLimit,
		}}, nil
	}
}

func localServersListings(ctx context.Context, deps LocalServersDeps) ([]LocalServerListing, error) {
	if deps.List != nil {
		return deps.List(ctx)
	}
	if deps.Dir == "" {
		return nil, nil
	}
	return readLocalServersRegistry(filepath.Join(deps.Dir, localServersRegistryFileName)), nil
}

// localServersRegistryFile is the on-disk registry shape the
// reader decodes. The secret-bearing fields are deliberately
// absent: an undecoded field can never reach the wire.
type localServersRegistryFile struct {
	Version int                          `json:"version"`
	Servers []localServerStoredEntryWire `json:"servers"`
}

type localServerStoredEntryWire struct {
	Name     string  `json:"name"`
	ServerID *string `json:"serverId"`
}

// readLocalServersRegistry reads the Bun registry file read-only.
// A missing, corrupt or wrong-version file reads as empty: this
// host supervises nothing, so an empty listing is the honest
// answer, never a guessed one.
func readLocalServersRegistry(path string) []LocalServerListing {
	var file localServersRegistryFile
	if err := store.ReadJSON(path, &file); err != nil || file.Version != 1 {
		return nil
	}
	listings := []LocalServerListing{}
	for _, entry := range file.Servers {
		if entry.ServerID == nil {
			continue
		}
		listings = append(listings, LocalServerListing{
			ServerID:  *entry.ServerID,
			Name:      entry.Name,
			Published: false,
		})
	}
	return listings
}

// sanitizeLocalServers renders listings in wire shape: entries
// with an unusable serverId (blank or past 128 UTF-16 units) or
// a blank name drop out, names truncate to the codec's 120
// UTF-16 units, serverIds dedupe first-wins, and the list caps
// at the codec's 64. The result is non-nil so the wire renders
// [] for the honest empty list.
func sanitizeLocalServers(listings []LocalServerListing) []map[string]any {
	servers := []map[string]any{}
	seen := map[string]bool{}
	for _, listing := range listings {
		serverID := strings.TrimSpace(listing.ServerID)
		name := strings.TrimSpace(listing.Name)
		if serverID == "" || utf16Len(serverID) > 128 || name == "" || seen[serverID] {
			continue
		}
		seen[serverID] = true
		servers = append(servers, map[string]any{
			"serverId":  serverID,
			"name":      truncateUTF16(name, localServerNameMax),
			"published": listing.Published,
		})
		if len(servers) >= localServersListCap {
			break
		}
	}
	return servers
}
