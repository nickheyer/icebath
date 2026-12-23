package server

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	batchv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1/batchv1connect"
)

// watchPoll is how often Watch reads the batches again while file notifications cannot be trusted to report another process's changes.
const watchPoll = 2 * time.Second

// moves broadcasts that a batch of this process changed: it started, saved its record, began or ended a row, ended, or was removed.
// The zero value is ready to use.
type moves struct {
	mu sync.Mutex
	// ch closes at the next change, and stays nil until someone waits for one
	ch chan struct{}
}

// next returns the channel that closes at the next change.
func (m *moves) next() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ch == nil {
		m.ch = make(chan struct{})
	}
	return m.ch
}

// tell closes the channel next returned, waking every Watch stream, without blocking.
func (m *moves) tell() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ch != nil {
		close(m.ch)
		m.ch = nil
	}
}

// watched lists the files whose changes can change what List answers for cfg: the batch folder, for batches added and removed, and the
// record and row files of each batch, written by whichever icebath process runs it.
func watched(cfg *config.Config) []string {
	root := Folder(cfg)
	paths := []string{root}
	for _, record := range records(cfg) {
		paths = append(paths, filepath.Join(record.Folder, stateFile), filepath.Join(record.Folder, rowsFile))
	}
	return paths
}

// Watch sends the profile's batches at once and again each time the List answer differs from the last one sent, until the client goes
// away: a batch of this process starting, saving its progress, beginning or ending a row, ending or being removed wakes it at once, as do
// a settings change and another icebath process starting or exiting. Another process's batches reach it through file notifications on
// their record and row files, which are read again every two seconds while those notifications cannot be trusted.
func (s service) Watch(ctx context.Context, request *batchv1.ListRequest, stream batchv1connect.BatchServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	watch := fsx.NewWatch()
	defer watch.Close()
	settings := make(chan struct{}, 1)
	stop := s.config.Follow(func() {
		select {
		case settings <- struct{}{}:
		default:
		}
	})
	defer stop()
	var last *batchv1.ListResponse
	for {
		moved, shifted := s.batches.moves.next(), s.batches.host.Shifted()
		watch.Set(watched(cfg)...)
		response := s.list(cfg)
		if last == nil || !proto.Equal(response, last) {
			if err := stream.Send(response); err != nil {
				return err
			}
			last = response
		}
		var timer *time.Timer
		var poll <-chan time.Time
		if !watch.Trusted() {
			timer = time.NewTimer(watchPoll)
			poll = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
		case <-settings:
		case <-moved:
		case <-shifted:
		case <-poll:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}
