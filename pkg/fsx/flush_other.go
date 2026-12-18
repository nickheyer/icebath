//go:build !linux && !windows

package fsx

import "context"

// flush makes files and then folders durable path by path through a bounded pool. These systems have no whole-filesystem flush that
// reports write errors, and on macOS every flush also asks the drive to empty its cache, as Write's does.
func flush(ctx context.Context, files, folders []string) error {
	if len(files)+len(folders) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return flushEach(ctx, files, folders)
}
