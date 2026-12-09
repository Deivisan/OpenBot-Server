package routines

import "context"

// ResolveOwner validates a webhook owner through the wrapped store
// (teamapi.WebhookRoutesStore surface; *Store.ResolveOwner in
// once.go does the work — agent existence, channel 404, kind rules).
func (w *WebhookStore) ResolveOwner(ctx context.Context, kind, id string) (Owner, error) {
	return w.store.ResolveOwner(ctx, kind, id)
}
