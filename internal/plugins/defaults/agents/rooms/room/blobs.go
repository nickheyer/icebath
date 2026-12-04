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
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the id of the bytes of a file is: blob_ and thirty-two lower case hex digits, which is also the name of their file
var blobShape = regexp.MustCompile(`^blob_[0-9a-f]{32}$`)

// What the names of files of the folder of bytes begin with: bytes on their way in, and files a sweep set aside to remove
const (
	stagedPrefix = ".part-"
	asidePrefix  = ".gone-"
)

// Id of new bytes
func newBlob() string {
	return "blob_" + strs.Random(16)
}

// Folder of the bytes of the files of rooms, beside the file of the rooms: one file a blob, named by its id
func (s *Store) blobFolder() string {
	return filepath.Join(s.Folder(), "files")
}

// File of the bytes of the blob
func (s *Store) blobPath(blob string) string {
	return filepath.Join(s.blobFolder(), blob)
}

// Failure of the file system as the bytes of the files of rooms were written, said so a user can act on it
func (s *Store) unwritten(err error) error {
	return fmt.Errorf("Room files can't be written in %s: %s Check that the disk has space and that your user can write there.",
		s.blobFolder(), strs.Sentence(err.Error()))
}

// Refusal of a file whose kept bytes are not the ones it was kept with, logged with what is wrong with them
func (s *Store) damaged(blob string, err error) error {
	log.Warn().Str("blob", blob).Str("folder", s.blobFolder()).Err(err).
		Msg("A room file's stored bytes do not match its digest, so the file was not read")
	return refuse(causeDamaged, "The file kept in the room is damaged or gone, so it was not read. Upload it again to share it.")
}

// Writes the bytes whole into a file of their own in the folder of bytes, owner only and flushed to the disk, which place then moves to
// the file of their blob. The path of that file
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

// Moves the staged copy of the bytes to the file of the blob, over what is there. Where the staged copy was moved before, as a write
// that ran again finds it, the bytes are staged again first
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

// Makes the file of the blob hold the bytes of the digest: it is left as it is when it does, otherwise the bytes are placed there; whether
// they had to be
func (s *Store) lay(blob string, size int64, digest, staged string, data []byte) (bool, error) {
	if _, err := s.scan(blob, size, digest, 0, 0); err == nil {
		return false, nil
	}
	return true, s.place(staged, blob, data)
}

// Reads the bytes of the blob through to their end, checked against the size and the digest they were kept with, and gives the part of
// length bytes from offset. None when length is 0. The file is opened without following a link put in its place, and must be a regular
// file. An error that says what is wrong with them when they are not as they were kept
func (s *Store) scan(blob string, size int64, digest string, offset, length int64) ([]byte, error) {
	if !blobShape.MatchString(blob) {
		return nil, fmt.Errorf("%q is not a blob id", blob)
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
		return nil, fmt.Errorf("the blob file is not a regular file with %d bytes", size)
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
				return nil, fmt.Errorf("the blob file is larger than its recorded %d bytes", size)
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
		return nil, errors.New("the bytes do not match their digest")
	}
	return part, nil
}

// Removes the files of the blobs, once the write that let go of them is in
func (s *Store) unlink(blobs []string) {
	for _, blob := range blobs {
		if !blobShape.MatchString(blob) {
			continue
		}
		path := s.blobPath(blob)
		if err := fsx.Retry(func() error { return os.Remove(path) }); err != nil && !errors.Is(err, fs.ErrNotExist) {
			log.Warn().Str("path", path).Err(err).Msg("An unreferenced room file's bytes could not be removed")
		}
	}
}

// Removes the files of the folder of bytes no blob of the file of the rooms knows, and what a write of bytes or a sweep that stopped half
// way left behind. How many files of bytes went. Files of bytes are set aside while the file of the rooms is held for a write, so bytes a
// write is placing are never taken for strays, and every icebath may do this at once. Bytes on their way in are left an hour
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
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case blobShape.MatchString(name):
			named = append(named, name)
		case strings.HasPrefix(name, asidePrefix):
			left = append(left, name)
		case strings.HasPrefix(name, stagedPrefix):
			if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
				left = append(left, name)
			}
		}
	}
	// Set aside under the lock of the file, kept across the runs of the write, since a move made is made whatever becomes of the write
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
			log.Warn().Str("path", path).Err(gone).Msg("Unreferenced room blobs could not be removed")
		}
	}
	for _, name := range left {
		path := filepath.Join(dir, name)
		if gone := fsx.Retry(func() error { return os.Remove(path) }); gone != nil && !errors.Is(gone, fs.ErrNotExist) {
			log.Debug().Str("path", path).Err(gone).Msg("A leftover temporary room blob file could not be removed")
		}
	}
	return removed, err
}
