package models

import (
	"context"
	"errors"
)

// offlineKey is the context key for offline-only lookups.
type offlineKey struct{}

// ErrOffline is returned when an HTTP request is attempted inside an Offline context.
var ErrOffline = errors.New("Offline lookup cannot send network requests.")

// Offline returns a context that restricts model lookups to local caches without network calls, credential refreshes, or cache writes.
func Offline(ctx context.Context) context.Context {
	if IsOffline(ctx) {
		return ctx
	}
	return context.WithValue(ctx, offlineKey{}, true)
}

// IsOffline reports whether ctx is configured for offline-only lookups.
func IsOffline(ctx context.Context) bool {
	on, _ := ctx.Value(offlineKey{}).(bool)
	return on
}
