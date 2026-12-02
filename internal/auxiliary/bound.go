package auxiliary

import "context"

// Key the helper models of a session are kept under on a context
type clientKey struct{}

// Context carrying the helper models of a session, so what runs inside its turn, such as a hook of the turn's start, calls them as the
// session does: on its main model's routes, its usage counted to the session and to the task
func WithClient(ctx context.Context, client *Client) context.Context {
	if client == nil {
		return ctx
	}
	return context.WithValue(ctx, clientKey{}, client)
}

// Helper models of the session the context carries, nil outside one
func ClientOf(ctx context.Context) *Client {
	client, _ := ctx.Value(clientKey{}).(*Client)
	return client
}
