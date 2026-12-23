package backup

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// UploadsFolder is the folder of the settings folder root that holds the archives clients upload for a Verify or a Restore, one file
// per upload, until a restore takes it or it expires. No backup holds it.
const UploadsFolder = "backup-uploads"

// UploadLife is how long an upload that no restore took is kept, counted from the last bytes it received.
const UploadLife = time.Hour

// UploadMost is the largest archive a client may upload, in bytes.
const UploadMost = 8 << 30

// uploadSweep is how often Tend removes the uploads that outlived UploadLife.
const uploadSweep = 10 * time.Minute

// uploadName matches the name an upload is given: 32 lowercase hexadecimal digits.
var uploadName = lazyRegexp(`^[0-9a-f]{32}$`)

// partSuffix ends the name of an upload whose bytes are still arriving through UploadPart or Upload.
const partSuffix = ".part"

// UploadError refuses an upload a client sent wrongly (empty, too large, at the wrong offset, not a backup archive) or one a request
// names that is gone, with a sentence that says what to do.
type UploadError struct {
	Text string
	// Gone is set when the upload is gone: a restore used it, it expired, or it was never made.
	Gone bool
}

func (e *UploadError) Error() string {
	return e.Text
}

// Uploaded describes an archive a client sent.
type Uploaded struct {
	// ID names the upload in a later Verify or Restore, and in the next UploadPart.
	ID string
	// Size is the number of bytes stored.
	Size int64
	// SHA256 is the lowercase hexadecimal SHA-256 of the archive, set once the upload ended.
	SHA256 string
	// Expires is when the upload is removed if no restore took it.
	Expires time.Time
	// Archive describes the archive, set once the upload ended.
	Archive *Archive
}

// uploads returns the uploads folder of the settings folder.
func (b *Backup) uploads() string {
	return filepath.Join(b.root(), UploadsFolder)
}

// madeUploads makes the uploads folder, removes the uploads that outlived UploadLife, and returns the folder.
func (b *Backup) madeUploads() (string, error) {
	dir := b.uploads()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("Could not make the uploads folder %s: %s", dir, strs.Sentence(err.Error()))
	}
	b.sweepUploads()
	return dir, nil
}

// newUpload returns a fresh upload ID.
func newUpload() string {
	var raw [16]byte
	rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// Upload stores an archive a client sends from its own computer in parts, each one next returns until it returns io.EOF, and returns
// the upload a later Verify or Restore names. An archive larger than UploadMost, or than the free space of the disk that holds the
// uploads folder, is refused, as is one that is not an icebath backup archive, and nothing of it is kept.
func (b *Backup) Upload(next func() ([]byte, error)) (Uploaded, error) {
	dir, err := b.madeUploads()
	if err != nil {
		return Uploaded{}, err
	}
	id := newUpload()
	part := filepath.Join(dir, id+partSuffix)
	file, err := os.OpenFile(part, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return Uploaded{}, fmt.Errorf("Could not store the upload in %s: %s", dir, strs.Sentence(err.Error()))
	}
	stored := false
	defer func() {
		if !stored {
			// A file already closed answers a second Close with an error and nothing else.
			file.Close()
			os.Remove(part)
		}
	}()
	hash := sha256.New()
	var size int64
	for {
		chunk, err := next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return Uploaded{}, err
		}
		if err := roomFor(dir, size, int64(len(chunk))); err != nil {
			return Uploaded{}, err
		}
		if _, err := file.Write(chunk); err != nil {
			return Uploaded{}, fmt.Errorf("Could not store the upload in %s: %s", dir, strs.Sentence(err.Error()))
		}
		hash.Write(chunk)
		size += int64(len(chunk))
	}
	err = file.Sync()
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return Uploaded{}, fmt.Errorf("Could not store the upload in %s: %s", dir, strs.Sentence(err.Error()))
	}
	done, err := b.ended(id, part, size, hex.EncodeToString(hash.Sum(nil)))
	stored = err == nil
	return done, err
}

// UploadPart stores the part chunk of an archive a client sends in unary calls, at offset, the number of bytes it sent before it. An
// empty id starts an upload, and last ends it: the stored bytes are checked to be an icebath backup archive and described. A part sent
// again after its answer was lost (one that ends where the stored bytes end) is answered without being stored twice. The limits of
// Upload apply, and an upload that refused a part keeps nothing.
func (b *Backup) UploadPart(id string, offset int64, chunk []byte, last bool) (Uploaded, error) {
	b.uploading.Lock()
	defer b.uploading.Unlock()
	dir, err := b.madeUploads()
	if err != nil {
		return Uploaded{}, err
	}
	fresh := id == ""
	if fresh {
		if offset != 0 {
			return Uploaded{}, &UploadError{Text: "The first part of an upload starts at offset 0, and this one starts at " +
				strconv.FormatInt(offset, 10) + ". Send the archive from its first byte."}
		}
		id = newUpload()
	} else if !uploadName().MatchString(id) {
		return Uploaded{}, unknownUpload(id)
	}
	part := filepath.Join(dir, id+partSuffix)
	if final := filepath.Join(dir, id); last && !fsx.Exists(part) && fsx.IsFile(final) {
		// The last part was stored and its answer lost: the upload is answered as it ended, when the part is the same.
		info, err := os.Stat(final)
		if err != nil || offset+int64(len(chunk)) != info.Size() {
			return Uploaded{}, &UploadError{Text: "The upload " + id + " already ended. Name it in Verify or Restore.", Gone: err != nil}
		}
		return b.described(id, final, info)
	}
	info, err := os.Stat(part)
	switch {
	case fresh:
		info = nil
	case err != nil || time.Since(info.ModTime()) > UploadLife:
		os.Remove(part)
		return Uploaded{}, goneUpload(id)
	}
	var size int64
	if info != nil {
		size = info.Size()
	}
	switch {
	case offset == size:
		if err := extend(dir, part, size, chunk); err != nil {
			os.Remove(part)
			return Uploaded{}, err
		}
		size += int64(len(chunk))
	case offset+int64(len(chunk)) != size:
		return Uploaded{}, &UploadError{Text: fmt.Sprintf("The upload %s holds %d bytes, so its next part starts at offset %d, not %d.",
			id, size, size, offset)}
	}
	if !last {
		return Uploaded{ID: id, Size: size, Expires: time.Now().Add(UploadLife)}, nil
	}
	sum, _, err := digestOf(part)
	if err != nil {
		os.Remove(part)
		return Uploaded{}, fmt.Errorf("Could not read the upload back from %s: %s", dir, strs.Sentence(err.Error()))
	}
	return b.ended(id, part, size, sum)
}

// extend writes chunk at the end of the part file at path in dir, which holds size bytes, within the limits of an upload.
func extend(dir, path string, size int64, chunk []byte) error {
	if err := roomFor(dir, size, int64(len(chunk))); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("Could not store the upload in %s: %s", dir, strs.Sentence(err.Error()))
	}
	_, err = file.Write(chunk)
	if synced := file.Sync(); err == nil {
		err = synced
	}
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return fmt.Errorf("Could not store the upload in %s: %s", dir, strs.Sentence(err.Error()))
	}
	return nil
}

// roomFor refuses more bytes for an upload that holds size bytes when they would take it past UploadMost or past the free space of
// the disk that holds dir.
func roomFor(dir string, size, more int64) error {
	if size+more > UploadMost {
		return &UploadError{Text: "The upload is larger than " + strs.Size(float64(UploadMost)) + ", the most icebath takes, so nothing " +
			"of it was kept."}
	}
	if free, _, ok := fsx.Disk(dir); ok && more > free {
		return &UploadError{Text: "The upload is larger than the free space of the disk that holds " + dir + ", so nothing of it was kept."}
	}
	return nil
}

// ended turns the part file of the upload id, which holds size bytes with the SHA-256 sum, into the upload: an empty one, or one that
// is not an icebath backup archive, is refused and removed.
func (b *Backup) ended(id, part string, size int64, sum string) (Uploaded, error) {
	if size == 0 {
		os.Remove(part)
		return Uploaded{}, &UploadError{Text: "The upload is empty. Send the archive's bytes in the chunk field of one or more messages."}
	}
	final := strings.TrimSuffix(part, partSuffix)
	if err := fsx.Retry(func() error { return os.Rename(part, final) }); err != nil {
		os.Remove(part)
		return Uploaded{}, fmt.Errorf("Could not store the upload in %s: %s", filepath.Dir(part), strs.Sentence(err.Error()))
	}
	a := b.Look(final)
	if a.Manifest == nil {
		os.Remove(final)
		return Uploaded{}, &UploadError{Text: "The upload is not an icebath backup archive, so nothing of it was kept: " +
			Shown(strs.Sentence(a.Problem))}
	}
	expires := time.Now().Add(UploadLife)
	if info, err := os.Stat(final); err == nil {
		expires = info.ModTime().Add(UploadLife)
	}
	return Uploaded{ID: id, Size: size, SHA256: sum, Expires: expires, Archive: &a}, nil
}

// described returns the ended upload id stored at path, as ended answered it.
func (b *Backup) described(id, path string, info os.FileInfo) (Uploaded, error) {
	sum, _, err := digestOf(path)
	if err != nil {
		return Uploaded{}, fmt.Errorf("Could not read the upload back from %s: %s", filepath.Dir(path), strs.Sentence(err.Error()))
	}
	a := b.Look(path)
	return Uploaded{ID: id, Size: info.Size(), SHA256: sum, Expires: info.ModTime().Add(UploadLife), Archive: &a}, nil
}

// Uploaded returns the path on this computer of the ended upload id, refusing a name an upload is never given and an upload that is
// gone.
func (b *Backup) Uploaded(id string) (string, error) {
	if !uploadName().MatchString(id) {
		return "", unknownUpload(id)
	}
	path := filepath.Join(b.uploads(), id)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) > UploadLife {
		return "", goneUpload(id)
	}
	return path, nil
}

// Discard removes the upload id. A name an upload is never given names nothing.
func (b *Backup) Discard(id string) {
	if uploadName().MatchString(id) {
		os.Remove(filepath.Join(b.uploads(), id))
		os.Remove(filepath.Join(b.uploads(), id+partSuffix))
	}
}

// unknownUpload refuses id, which no upload is ever named.
func unknownUpload(id string) error {
	return &UploadError{Text: "There is no upload " + strconv.Quote(id) + ". Send the archive with BackupService.Upload or UploadPart " +
		"and name the upload it answers."}
}

// goneUpload refuses the upload id, which a restore used, which expired, or which was never made.
func goneUpload(id string) error {
	return &UploadError{Text: "The upload " + id + " is gone: a restore used it, or nothing used it within " + strs.Span(UploadLife) +
		". Send the archive with BackupService.Upload again.", Gone: true}
}

// sweepUploads removes uploads, and parts of uploads that never ended, that received nothing for longer than UploadLife.
func (b *Backup) sweepUploads() {
	dir := b.uploads()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) <= UploadLife {
			continue
		}
		os.Remove(filepath.Join(dir, entry.Name()))
	}
}
