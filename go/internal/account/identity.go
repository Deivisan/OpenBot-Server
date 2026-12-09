package account

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// loadIdentity reads openbot-team-server-v2.json (plain JSON):
// {activeAccountId, hosts: [{serverId, serverName, publicKey,
// privateKey, members: [{id, accountId, role, ...}]}]}.
//
// Host selection (Rust load_identity parity): the first host whose
// members include the active account id, else the first host. Owner:
// the member with role "owner", else the first member; the owner id is
// the member's `id` (team-store.ts getOwnerMemberId). A missing file
// means no identity (signed out); a present-but-invalid file is an
// error.
func (c *Client) loadIdentity() error {
	path := filepath.Join(c.userData, TeamFileName)
	text, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("account: read team store: %w", err)
	}
	var file struct {
		ActiveAccountID string `json:"activeAccountId"`
		Hosts           []struct {
			ServerID   string `json:"serverId"`
			ServerName string `json:"serverName"`
			PublicKey  string `json:"publicKey"`
			PrivateKey string `json:"privateKey"`
			Members    []struct {
				ID        string `json:"id"`
				AccountID string `json:"accountId"`
				Role      string `json:"role"`
			} `json:"members"`
		} `json:"hosts"`
	}
	if err := json.Unmarshal(text, &file); err != nil {
		return fmt.Errorf("account: team store is not JSON: %w", err)
	}
	if len(file.Hosts) == 0 {
		return fmt.Errorf("%w: team store has no hosts", ErrNoIdentity)
	}
	hostIdx := -1
	if file.ActiveAccountID != "" {
		for i := range file.Hosts {
			for _, m := range file.Hosts[i].Members {
				if m.AccountID == file.ActiveAccountID {
					hostIdx = i
					break
				}
			}
			if hostIdx >= 0 {
				break
			}
		}
	}
	if hostIdx < 0 {
		hostIdx = 0
	}
	host := file.Hosts[hostIdx]
	if strings.TrimSpace(host.ServerID) == "" {
		return fmt.Errorf("%w: team store has no serverId", ErrNoIdentity)
	}
	ownerID := ""
	for _, m := range host.Members {
		if m.Role == "owner" {
			ownerID = m.ID
			break
		}
	}
	if ownerID == "" && len(host.Members) > 0 {
		ownerID = host.Members[0].ID
	}
	if strings.TrimSpace(ownerID) == "" {
		return fmt.Errorf("%w: team store has no owner membership", ErrNoIdentity)
	}
	if strings.TrimSpace(host.PrivateKey) == "" {
		return fmt.Errorf("%w: team store has no host secret key", ErrNoIdentity)
	}
	name := host.ServerName
	if name == "" {
		name = "OpenBot"
	}
	c.identity = &identity{
		hostID:    host.ServerID,
		name:      name,
		ownerID:   ownerID,
		publicKey: host.PublicKey,
		secretPEM: host.PrivateKey,
	}
	return nil
}
