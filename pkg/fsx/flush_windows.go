package fsx

import (
	"context"
	"os"
)

// flush makes files durable the way Write does on Windows, flushing each file's buffers, here in parallel through a bounded pool.
// Folders need no flush there, since a rename is kept with the file, as Write relies on.
func flush(ctx context.Context, files, _ []string) error {
	if len(files) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return each(ctx, files, flushFile)
}

// flushFile flushes the buffers of the file at path through a handle that may write, which flushing requires. A folder or a link
// needs nothing.
func flushFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.IsDir() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if closed := f.Close(); err == nil {
		err = closed
	}
	return err
}

// flushFolder needs nothing on Windows, where a rename is kept with the file.
func flushFolder(string) error {
	return nil
}
