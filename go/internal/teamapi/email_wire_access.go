// Access resolver + folder cache adapters for the wire
// producers (lane email_wire): the two remaining seams
// WithEmailIMAPCapabilities needs before domain-rules (and
// the overview's folder list) can go live.
//
// EmailWireAccessResolver opens a stored account's secret
// into an in-memory EmailIMAPAccess, exactly the role
// requireAccess plays in the Bun host. One honest caveat,
// inherited from the Go store (see crm_email_store.go):
// this host currently persists the account secret verbatim
// (there is no host cipher seam yet, where Bun seals with
// SecretStorageCipher), so the resolver returns the stored
// secret as the password. When a cipher seam lands, this
// resolver is the single place to swap in unsealing; no
// handler changes. The password never leaves memory: the
// EmailIMAPAccess field is json:"-" and errors carry codes
// only.
//
// EmailWireFolderCache is the sync-side folder cache the
// overview reads (Bun sync.cachedFolders): RefreshFolders
// dials once, lists, and caches; IMAPFolders never touches
// the network. It does not by itself announce anything —
// email-sync-v1 still needs a real progress producer
// (watcher/IDLE) feeding EmailIMAPSyncTracker plus the
// daemon emitter, which stay coordinator-side.
package teamapi

import (
	"context"
	"sync"
)

// EmailWireAccessResolver implements EmailIMAPAccessResolver
// over the local EmailStore.
type EmailWireAccessResolver struct {
	Store *EmailStore
}

var _ EmailIMAPAccessResolver = EmailWireAccessResolver{}

// ResolveIMAPAccess implements EmailIMAPAccessResolver.
func (r EmailWireAccessResolver) ResolveIMAPAccess(ctx context.Context, accountID string) (EmailIMAPAccess, *EmailIMAPError) {
	if r.Store == nil {
		return EmailIMAPAccess{}, emailIMAPFail(EmailIMAPErrMissing)
	}
	entry, found := r.Store.Account(accountID)
	if !found {
		return EmailIMAPAccess{}, emailIMAPFail(EmailIMAPErrMissing)
	}
	if entry.Secret == "" {
		return EmailIMAPAccess{}, emailIMAPFail(EmailIMAPErrAuth)
	}
	return EmailIMAPAccess{Account: entry.Account, Password: entry.Secret}, nil
}

// EmailWireFolderCache implements EmailIMAPFolderCache over
// the wire dialer: RefreshFolders populates, IMAPFolders
// serves the cached list for the overview.
type EmailWireFolderCache struct {
	Dial   EmailIMAPDialer
	Access EmailIMAPAccessResolver

	mu      sync.Mutex
	folders map[string][]EmailFolder
}

var _ EmailIMAPFolderCache = (*EmailWireFolderCache)(nil)

// IMAPFolders implements EmailIMAPFolderCache.
func (c *EmailWireFolderCache) IMAPFolders(accountID string) ([]EmailFolder, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	folders, ok := c.folders[accountID]
	if !ok {
		return nil, false
	}
	out := make([]EmailFolder, len(folders))
	copy(out, folders)
	return out, true
}

// RefreshFolders dials the account once, lists its folders
// over the wire, and replaces the cache entry. The watcher
// (coordinator side) calls it after (re)connects; failures
// leave the previous cache untouched.
func (c *EmailWireFolderCache) RefreshFolders(ctx context.Context, accountID string) *EmailIMAPError {
	if c == nil || c.Dial == nil || c.Access == nil {
		return emailIMAPFail(EmailIMAPErrServer)
	}
	access, fail := c.Access.ResolveIMAPAccess(ctx, accountID)
	if fail != nil {
		return fail
	}
	session, _, fail := c.Dial.DialIMAP(ctx, access)
	if fail != nil {
		return fail
	}
	if session == nil {
		return emailIMAPFail(EmailIMAPErrServer)
	}
	folders, _, fail := session.ListFolders(ctx)
	_ = session.Close()
	if fail != nil {
		return fail
	}
	c.mu.Lock()
	if c.folders == nil {
		c.folders = make(map[string][]EmailFolder)
	}
	c.folders[accountID] = folders
	c.mu.Unlock()
	return nil
}
