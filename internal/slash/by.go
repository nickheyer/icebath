package slash

import "context"

type byKey struct{}

// The context of a command typed by the person named, as a person reads who: "Alice on Telegram"
func WithBy(ctx context.Context, by string) context.Context {
	return context.WithValue(ctx, byKey{}, by)
}

// Who typed the command run on the context, as a person reads it; empty where it is not known, as in a window of the app
func By(ctx context.Context) string {
	by, _ := ctx.Value(byKey{}).(string)
	return by
}
