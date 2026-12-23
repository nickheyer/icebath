package room

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// blobShape matches valid blob IDs (`blob_` plus 32 lowercase hex digits), also used as the blob filename.
var blobShape = lazyRegexp(`^blob_[0-9a-f]{32}$`)

// Temporary filename prefixes inside the blob directory for uploads in flight and blobs pending deletion.
const (
	stagedPrefix = ".part-"
	asidePrefix  = ".gone-"
)

// newBlob generates a random blob ID.
func newBlob() string {
	return "blob_" + strs.Random(16)
}

// blobFolder returns the directory storing room attachment blobs beside the database file.
func (s *Store) blobFolder() string {
	return filepath.Join(s.Folder(), "files")
}

// blobPath returns the filesystem path for blob.
func (s *Store) blobPath(blob string) string {
	return filepath.Join(s.blobFolder(), blob)
}

// unwritten formats a filesystem write error with actionable recovery guidance.
func (s *Store) unwritten(err error) error {
	return fmt.Errorf("Cannot write room files in %s: %s Verify free disk space and write permissions.",
		s.blobFolder(), strs.Sentence(err.Error()))
}

// damaged logs a blob integrity failure and returns a user-facing refusal.
func (s *Store) damaged(blob string, err error) error {
	log.Warn().Str("blob", blob).Str("folder", s.blobFolder()).Err(err).
		Msg("Stored room blob failed integrity verification; refusing read")
	return refuse(causeDamaged, "The stored room file is missing or corrupted. Upload it again to share it.")
}

// stage writes data to a temporary file inside the blob directory and fsyncs it before rename.
func (s *Store) stage(data []byte) (string, error) {
	dir := s.blobFolder()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", s.unwritten(err)
	}
	part, err := os.CreateTemp(dir, stagedPrefix+"*")
	if err != nil {
		return "", s.unwritten(err)
	}
	_, err = part.Write(data)
	if err == nil {
		err = part.Sync()
	}
	if closed := part.Close(); err == nil {
		err = closed
	}
	if err != nil {
		os.Remove(part.Name())
		return "", s.unwritten(err)
	}
	return part.Name(), nil
}

// place moves staged into the target blob path, re-staging from data if a prior retry already moved it.
func (s *Store) place(staged, blob string, data []byte) error {
	path := s.blobPath(blob)
	err := fsx.Retry(func() error { return os.Rename(staged, path) })
	if errors.Is(err, fs.ErrNotExist) {
		again, err := s.stage(data)
		if err != nil {
			return err
		}
		defer os.Remove(again)
		if err := fsx.Retry(func() error { return os.Rename(again, path) }); err != nil {
			return s.unwritten(err)
		}
		syncFolder(s.blobFolder())
		return nil
	}
	if err != nil {
		return s.unwritten(err)
	}
	syncFolder(s.blobFolder())
	return nil
}

// lay ensures blob exists with the expected size and digest, placing data if needed, and reports whether a write occurred.
func (s *Store) lay(blob string, size int64, digest, staged string, data []byte) (bool, error) {
	if _, err := s.scan(blob, size, digest, 0, 0); err == nil {
		return false, nil
	}
	return true, s.place(staged, blob, data)
}

// scan verifies blob size and SHA-256 digest without following symlinks and returns length bytes from offset.
func (s *Store) scan(blob string, size int64, digest string, offset, length int64) ([]byte, error) {
	if !blobShape().MatchString(blob) {
		return nil, fmt.Errorf("%q is not a valid blob ID", blob)
	}
	file, err := openBlob(s.blobPath(blob))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return nil, fmt.Errorf("blob file is not a regular file of %d bytes", size)
	}
	end := offset
	var part []byte
	if length > 0 {
		end = min(size, offset+length)
		part = make([]byte, 0, max(end-offset, 0))
	}
	sum := sha256.New()
	buffer := make([]byte, 1<<20)
	var at int64
	for {
		n, err := file.Read(buffer)
		if n > 0 {
			chunk := buffer[:n]
			sum.Write(chunk)
			if from, to := max(offset, at), min(end, at+int64(n)); from < to {
				part = append(part, chunk[from-at:to-at]...)
			}
			if at += int64(n); at > size {
				return nil, fmt.Errorf("blob file exceeds recorded %d bytes", size)
			}
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if at != size || hex.EncodeToString(sum.Sum(nil)) != digest {
		return nil, errors.New("blob bytes do not match recorded digest")
	}
	return part, nil
}

// unlink deletes unreferenced blob files after their database deletion commits.
func (s *Store) unlink(blobs []string) {
	blobID := blobShape()
	for _, blob := range blobs {
		if !blobID.MatchString(blob) {
			continue
		}
		path := s.blobPath(blob)
		if err := fsx.Retry(func() error { return os.Remove(path) }); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Str("path", path).Err(err).Msg("Failed to remove unreferenced room blob")
		}
	}
}

// strays quarantines and removes orphaned blob files and expired staging files, returning the removed blob count.
// Renaming unreferenced blobs under the database write lock prevents racing with concurrent uploads.
func (s *Store) strays(ctx context.Context) (int, error) {
	dir := s.blobFolder()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, s.unwritten(err)
	}
	cutoff := time.Now().Add(-UploadTTL)
	var named, left []string
	blobID := blobShape()
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case blobID.MatchString(name):
			named = append(named, name)
		case strings.HasPrefix(name, asidePrefix):
			left = append(left, name)
		case strings.HasPrefix(name, stagedPrefix):
			if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
				left = append(left, name)
			}
		}
	}
	// Quarantine unknown blobs inside the write lock so later retries recognize them as quarantined.
	var aside []string
	if len(named) > 0 {
		err = s.write(ctx, func(t *tx) error {
			known, err := texts(ctx, t, `SELECT id FROM blobs`)
			if err != nil {
				return err
			}
			kept := map[string]bool{}
			for _, id := range known {
				kept[id] = true
			}
			for _, name := range named {
				if kept[name] {
					continue
				}
				moved := asidePrefix + strs.Random(16)
				if os.Rename(filepath.Join(dir, name), filepath.Join(dir, moved)) == nil {
					aside = append(aside, moved)
				}
			}
			return nil
		})
	}
	removed := 0
	for _, name := range aside {
		path := filepath.Join(dir, name)
		if gone := fsx.Retry(func() error { return os.Remove(path) }); gone == nil || errors.Is(gone, fs.ErrNotExist) {
			removed++
		} else {
			log.Warn().Str("path", path).Err(gone).Msg("Failed to remove unreferenced room blob")
		}
	}
	for _, name := range left {
		path := filepath.Join(dir, name)
		if gone := fsx.Retry(func() error { return os.Remove(path) }); gone != nil && !errors.Is(gone, fs.ErrNotExist) {
			log.Debug().Str("path", path).Err(gone).Msg("Failed to remove leftover temporary room blob file")
		}
	}
	return removed, err
}
