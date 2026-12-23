package api

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// storeWait bounds how long the profile backup waits for the lock of the API state: a writer keeps it only while it writes.
const storeWait = 30 * time.Second

// HoldState takes the lock of cfg's profile's API state index, under which every write of the index and of the response and replay
// bodies it names happens and bodies it no longer names are swept (keep), and returns what lets it go. The profile backup holds it while
// it copies the api folder and while a restore puts it back, so a copy never holds an index entry without its body, and no keep between
// two of the restored files sweeps the bodies the restore has just put back or writes the index it read before over the restored one.
func HoldState(ctx context.Context, cfg *config.Config) (func(), error) {
	path := statePath(cfg)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return fsx.Lock(ctx, fsx.LockPath(path), storeWait)
}
