package authority

import "context"

// Epochs manages the calling process epoch on an open store file. Store epochs start at 1, are never reused, and remain unique per
// running process; writes with a retired epoch fail with stale_epoch.
type Epochs interface {
	// BeginEpoch retires this process's current epoch, marks stale epochs from stopped processes for recovery, and allocates a new epoch.
	// instance identifies this process run for diagnostics and is validated via Identity("instance_id", instance) before reading the store.
	BeginEpoch(ctx context.Context, instance string) (Epoch, error)
	// CurrentEpoch returns this process's active epoch on the open store file, or false if none is active or it has been retired.
	CurrentEpoch(ctx context.Context) (Epoch, bool, error)
}
