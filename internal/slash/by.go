package slash

import "context"

type byKey struct{}

// WithBy attaches a display label for the command caller (for example, "Alice on Telegram") to ctx.
func WithBy(ctx context.Context, by string) context.Context {
	return context.WithValue(ctx, byKey{}, by)
}

// By returns the caller label from ctx, or empty when unknown (such as from a local app window).
func By(ctx context.Context) string {
	by, _ := ctx.Value(byKey{}).(string)
	return by
}
