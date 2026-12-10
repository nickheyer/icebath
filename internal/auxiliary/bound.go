package auxiliary

import "context"

// clientKey stores the session's auxiliary Client in a context.
type clientKey struct{}

// WithClient attaches a session's auxiliary Client to ctx so hooks and turn helpers share its routing and usage accounting.
func WithClient(ctx context.Context, client *Client) context.Context {
	if client == nil {
		return ctx
	}
	return context.WithValue(ctx, clientKey{}, client)
}

// ClientOf returns the auxiliary Client attached to ctx, or nil if none.
func ClientOf(ctx context.Context) *Client {
	client, _ := ctx.Value(clientKey{}).(*Client)
	return client
}
