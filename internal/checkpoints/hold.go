package checkpoints

import (
	"context"
	"os"
	"path/filepath"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Hold takes the store lock of cfg's profile, waiting for it as long as a checkpoint operation waits for another (LockWait), and returns
// what lets it go. The profile backup holds it while it lists and copies the files of the checkpoint folder and while a restore puts them
// back, so no snapshot, mark or garbage collection of this or another process runs between two of those files: a garbage collection
// that read the references before a restore put them back would delete the objects the restore had just put in place. The profile
// folder is made, private, when a restore is about to make it, so the lock file beside the checkpoint folder has a place.
func Hold(ctx context.Context, cfg *config.Config) (func(), error) {
	base := Base(cfg)
	if err := os.MkdirAll(filepath.Dir(base), 0o700); err != nil {
		return nil, err
	}
	return lock(ctx, base)
}
