package authority

import "context"

// Epochs begins and reads the epoch of the calling process on the store file it has open. An epoch is one run of one icebath process on
// one open store file. The store numbers epochs from 1, never hands a number out twice, also not after it deletes a retired epoch, and
// keeps one live epoch for each process. Every fenced write carries the epoch its process began, and the store refuses it as stale_epoch
// once that epoch is retired: when the same process begins another one, and when a process that is still running takes over the work
// of a process that stopped. Another running process never retires the epoch of this one, so every process that writes the same store
// keeps its own epoch while it runs.
type Epochs interface {
	// BeginEpoch retires the epoch this process holds, takes over the work of every process with a live epoch that is no longer
	// running, and begins a new epoch for this process, all in one write. It returns the new epoch. instance names this run of the
	// process to a reader of the epochs, such as the doctor report. It is an identity text, checked with Identity for the field
	// instance_id before the store is read, so an invalid one is an invalid_params refusal. A store that has no process key for the
	// caller refuses with the host's no-process error. A process begins an epoch at its first fenced write after the store opens for
	// writing, and again after the store lets its files go.
	BeginEpoch(ctx context.Context, instance string) (Epoch, error)
	// CurrentEpoch returns the live epoch of this process and true. It returns false when this process has begun no epoch on the store
	// file open now, or when its epoch was retired since, and the caller then begins a new epoch before its next fenced write.
	CurrentEpoch(ctx context.Context) (Epoch, bool, error)
}
