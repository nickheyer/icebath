package fsx

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// flushers bounds how many flushes run at once when a batch is flushed path by path, enough for the device to merge them into few
// cache flushes without flooding it.
const flushers = 16

// Batch writes files the way Write does, each through a temporary file beside it that is renamed into place, but waits for the disk
// once for the whole batch instead of twice for every file. Write and Copy stage a file, and Commit makes every staged file durable,
// renames each into place and then makes the renames durable. Every file ends with its old content or its whole new content, never an
// empty or cut one, exactly as with Write, and a crash before Commit leaves the old content in place. A caller writes a record that
// vouches for the files, such as a manifest or a completion stamp, only after Commit returns without error, so the record never reaches
// the disk ahead of the files it vouches for.
type Batch struct {
	// Folder the batch writes under, up to which Commit makes the folders of written files durable
	root string
	mu   sync.Mutex
	// Files staged and not yet renamed into place, in staging order
	staged []stagedFile
	// Folders and links made by other means, made durable with the batch
	added []string
}

// stagedFile is a file written to a temporary name beside its path, with the mode it takes once it is durable.
type stagedFile struct {
	temp, path string
	perm       os.FileMode
}

// NewBatch returns an empty batch writing under root. Commit makes every folder from a written path up to root durable, and only the
// parent folder of a path outside root.
func NewBatch(root string) *Batch {
	return &Batch{root: root}
}

// Write stages data for path in a temporary file beside it with perm, creating missing parent folders with traverse bits derived from
// perm. Until Commit, path keeps its old content or stays missing.
func (b *Batch) Write(path string, data []byte, perm os.FileMode) error {
	return b.stage(path, perm, time.Time{}, func(f *os.File) error {
		_, err := f.Write(data)
		return err
	})
}

// Copy stages a copy of src for dst with the content, permission bits and modification time of src, as Copy does.
func (b *Batch) Copy(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	return b.stage(dst, info.Mode().Perm(), info.ModTime(), func(f *os.File) error {
		_, err := io.Copy(f, in)
		return err
	})
}

// Add records folders and links made by other means, so Commit makes their entries durable with the batch.
func (b *Batch) Add(paths ...string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.added = append(b.added, paths...)
}

// stage writes a temporary file beside path through fill and records it for Commit. The temporary file is closed to other accounts before
// any byte is written, takes the modification time at when it is set, and takes perm before Commit flushes it, except on Windows, where
// a file without write permission cannot be opened again to flush it and takes perm once it is flushed. No temporary file is left on
// error.
func (b *Batch) stage(path string, perm os.FileMode, at time.Time, fill func(f *os.File) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, perm.Perm()|perm.Perm()&0o444>>2); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	err = Restrict(f, perm)
	if err == nil {
		err = fill(f)
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil && !at.IsZero() {
		err = os.Chtimes(f.Name(), time.Now(), at)
	}
	if err == nil && runtime.GOOS != "windows" {
		err = chmod(f.Name(), perm)
	}
	if err != nil {
		os.Remove(f.Name())
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.staged = append(b.staged, stagedFile{temp: f.Name(), path: path, perm: perm})
	return nil
}

// Commit makes every staged file durable, renames each into place, and makes the renames, the added paths and every folder from them up
// to the batch root durable. It returns nil only once all of that is on the disk. When flushing the staged files fails, nothing is put
// in place. When a rename fails, the files before it are in place and the staged files from it on are removed. Either way the error is
// returned and no record vouching for the batch may be written.
func (b *Batch) Commit(ctx context.Context) error {
	b.mu.Lock()
	staged, added := b.staged, b.added
	b.staged, b.added = nil, nil
	b.mu.Unlock()
	temps := make([]string, len(staged))
	for i, s := range staged {
		temps[i] = s.temp
	}
	if err := flush(ctx, temps, nil); err != nil {
		removeAll(temps)
		return err
	}
	placed := make([]string, 0, len(staged))
	for i, s := range staged {
		var err error
		if runtime.GOOS == "windows" {
			err = chmod(s.temp, s.perm)
		}
		if err == nil {
			err = Retry(func() error { return os.Rename(s.temp, s.path) })
		}
		if err != nil {
			removeAll(temps[i:])
			return errors.Join(err, flush(ctx, nil, trail(b.root, placed)))
		}
		placed = append(placed, s.path)
	}
	return flush(ctx, added, trail(b.root, append(placed, added...)))
}

// Drop takes the files staged and the paths added under folder out of the batch and removes the staged temporary files, so a caller
// that gives up on a copy commits the rest. An empty folder drops everything.
func (b *Batch) Drop(folder string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	under := func(path string) bool { return folder == "" || Within(path, folder) }
	kept := b.staged[:0]
	for _, s := range b.staged {
		if under(s.path) {
			os.Remove(s.temp)
			continue
		}
		kept = append(kept, s)
	}
	b.staged = kept
	added := b.added[:0]
	for _, p := range b.added {
		if !under(p) {
			added = append(added, p)
		}
	}
	b.added = added
}

// removeAll removes each of paths, ignoring errors.
func removeAll(paths []string) {
	for _, p := range paths {
		os.Remove(p)
	}
}

// Durable makes every named path durable, and every folder from each path's parent up to root, so the entries of folders made on the
// way reach the disk too. A path outside root brings only its own parent folder. It returns nil only once all of it is on the disk, and
// otherwise the first error met. Where the system offers one flush for a whole filesystem it is used, and otherwise every path is
// flushed through a bounded pool, files before folders and each folder once.
func Durable(ctx context.Context, root string, paths []string) error {
	return flush(ctx, paths, trail(root, paths))
}

// trail returns the distinct folders from each path's parent up to root, or only the parent of a path outside root.
func trail(root string, paths []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range paths {
		for dir := filepath.Dir(p); !seen[dir]; dir = filepath.Dir(dir) {
			seen[dir] = true
			out = append(out, dir)
			if root == "" || dir == root || !Within(dir, root) || filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return out
}

// each runs flush on every path through a bounded pool of goroutines, all of which have returned when each returns. It starts no more
// flushes once ctx ends, and returns the first error met, or the error ctx ended with.
func each(ctx context.Context, paths []string, flush func(path string) error) error {
	if len(paths) == 0 {
		return nil
	}
	var (
		mu    sync.Mutex
		first error
		group sync.WaitGroup
	)
	work := make(chan string)
	for range min(flushers, len(paths)) {
		group.Go(func() {
			for p := range work {
				if err := flush(p); err != nil {
					mu.Lock()
					if first == nil {
						first = err
					}
					mu.Unlock()
				}
			}
		})
	}
feed:
	for _, p := range paths {
		select {
		case work <- p:
		case <-ctx.Done():
			break feed
		}
	}
	close(work)
	group.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

// flushEach flushes files and then folders path by path through the pool.
func flushEach(ctx context.Context, files, folders []string) error {
	if err := each(ctx, files, flushFile); err != nil {
		return err
	}
	return each(ctx, folders, flushFolder)
}
