package models

import (
	"context"
	"errors"
)

// offlineKey is the context key of the offline scope
type offlineKey struct{}

// ErrOffline is what a request made inside the offline scope returns in place of an answer, since it is never sent
var ErrOffline = errors.New("This read uses only what icebath already knows on this computer, so no request was sent.")

// Offline returns a context inside which every step that finds a model's facts answers from what this computer keeps: no server is asked,
// no credential is read or refreshed, and no cache, failure, cooldown or warning is written. A reader with no turn to pay for a probe,
// such as the status of an idle session, resolves under it
func Offline(ctx context.Context) context.Context {
	if IsOffline(ctx) {
		return ctx
	}
	return context.WithValue(ctx, offlineKey{}, true)
}

// IsOffline reports whether the context is inside the offline scope
func IsOffline(ctx context.Context) bool {
	on, _ := ctx.Value(offlineKey{}).(bool)
	return on
}
