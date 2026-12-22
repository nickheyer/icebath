package bridge

import "context"

// RouteOf returns the route that calls in session reach in profile, so a test outside this package can send its asks.
func (b *Bridge) RouteOf(profile, session string) *Route {
	return b.route(profile, session, "")
}

// Authorize asks the user's computer for the grant one call needs, the same ask a device="user" call sends.
func (r *Route) Authorize(ctx context.Context, tool, summary, detail, callID string) (grant string, once bool, refusal string) {
	return r.authorize(ctx, tool, summary, detail, callID)
}

// Release drops a once grant on the user's computer, the same ask a device="user" call sends when it ends.
func (r *Route) Release(grant string) {
	r.release(grant)
}

// Serves reports whether a Serve stream of window carries the requests for its device now.
func (b *Bridge) Serves(window string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	c := b.clients[window]
	return c != nil && c.serving != nil && !c.serving.closing()
}
