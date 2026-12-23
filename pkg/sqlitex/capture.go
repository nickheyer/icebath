package sqlitex

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	sqlite3 "modernc.org/sqlite/lib"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	// RetiredSuffix separates the database filename from the capture timestamp in CaptureRetired backup directories.
	RetiredSuffix = ".retired-wal-"
	// RetiredManifest is the manifest filename inside a capture directory.
	RetiredManifest = "manifest.json"
	// RetiredVersion is the manifest schema version.
	RetiredVersion = 1
	// RetiredImageMax is the maximum database size copied in full during a capture; larger databases save only the header.
	RetiredImageMax = 512 << 20
	// captureChunk is the buffer size per read while copying a captured file.
	captureChunk = 8 << 20
	// capturePartial and capturePart mark in-progress capture directories and files.
	capturePartial = ".partial"
	capturePart    = ".part"
)

// captureNote explains how to inspect a captured WAL generation in manifest.json.
const captureNote = "Frames in the captured write-ahead log were committed by the retired generation. Inspect a copy of the captured database " +
	"and log in a separate directory before deciding whether to apply them to the live database."

// CaptureError reports that CaptureRetired could not save the retired WAL generation. Open descriptors remain untouched so the caller can retry.
type CaptureError struct {
	// Path is the database file path.
	Path string
	// Text describes the failure.
	Text string
	// Err is the underlying system error, if any.
	Err error
}

func (e *CaptureError) Error() string { return e.Text }

// Unwrap returns the underlying system error.
func (e *CaptureError) Unwrap() error { return e.Err }

// capturedFile records metadata for a file copied from an open descriptor. Fields are ordered alphabetically by JSON key.
type capturedFile struct {
	Bytes    int64    `json:"bytes"`
	File     string   `json:"file"`
	Identity Identity `json:"identity"`
	SHA256   string   `json:"sha256"`
}

// capturedMain records the main database file at capture time (copied in full or header-only above RetiredImageMax). Identity is nil if unavailable.
type capturedMain struct {
	Bytes    int64     `json:"bytes"`
	File     string    `json:"file"`
	Header   Header    `json:"header"`
	Identity *Identity `json:"identity"`
	Mode     string    `json:"mode"`
	SHA256   string    `json:"sha256,omitempty"`
	Size     int64     `json:"size"`
}

// captureManifest describes a single WAL generation capture. AtPath records files at the database path during capture; SHM is nil if the shared memory file could not be copied.
type captureManifest struct {
	CapturedAt string              `json:"captured_at"`
	Database   string              `json:"database"`
	Go         string              `json:"go"`
	Main       capturedMain        `json:"main"`
	Note       string              `json:"note"`
	AtPath     map[string]Identity `json:"path_generation_at_capture"`
	PID        int                 `json:"pid"`
	SHM        *capturedFile       `json:"shm"`
	SQLite     string              `json:"sqlite"`
	Trigger    string              `json:"trigger"`
	Version    int                 `json:"version"`
	WAL        capturedFile        `json:"wal"`
}

// CaptureRetired saves the unlinked WAL generation still open in this process for path and returns the capture directory path.
// It locates the log by sidecar identity from OwnDescriptors rather than path, uses probe to read the main file without releasing
// locks, writes files atomically with manifest.json, and leaves all open descriptors untouched. trigger records the event (e.g. halt or close).
func CaptureRetired(probe *Prober, path string, sidecars map[string]Identity, trigger string) (string, error) {
	wal, ok := sidecars["-wal"]
	if !ok || wal == (Identity{}) {
		return "", &CaptureError{Path: path, Text: fmt.Sprintf("No recorded write-ahead log identity exists for %s; refusing to guess "+
			"by pathname, so the retired log was not captured.", path)}
	}
	walFD, ok := captureDescriptor(wal)
	if !ok {
		return "", &CaptureError{Path: path, Text: fmt.Sprintf("This process no longer has an open descriptor for the retired write-ahead "+
			"log %d:%d of %s, so it could not be captured.", wal.Dev, wal.Ino, path)}
	}
	now := time.Now().UTC()
	final := captureFolder(path, now)
	staging := final + capturePartial
	if err := os.Mkdir(staging, 0o700); err != nil {
		return "", captureFailed(path, staging, err)
	}
	err := captureInto(probe, path, staging, sidecars, wal, walFD, trigger, now)
	if err == nil {
		err = captureSync(staging)
	}
	if err == nil {
		err = fsx.Retry(func() error { return os.Rename(staging, final) })
	}
	if err != nil {
		os.RemoveAll(staging)
		return "", captureFailed(path, staging, err)
	}
	if err := captureSync(filepath.Dir(path)); err != nil {
		return "", captureFailed(path, final, err)
	}
	return final, nil
}

// captureFolder returns a unique capture directory path beside path: <name>.retired-wal-<UTC time>-<pid> with a numeric suffix if needed.
func captureFolder(path string, now time.Time) string {
	dir := filepath.Dir(path)
	stem := filepath.Base(path) + RetiredSuffix + now.UTC().Format("20060102-150405") + "-" + strconv.Itoa(os.Getpid())
	final := filepath.Join(dir, stem)
	for n := 1; fsx.Lexists(final) || fsx.Lexists(final+capturePartial); n++ {
		final = filepath.Join(dir, stem+"-"+strconv.Itoa(n))
	}
	return final
}

// captureInto populates staging with the WAL, optional SHM, main database (or header), and manifest.json.
func captureInto(probe *Prober, path, staging string, sidecars map[string]Identity, wal Identity, walFD int, trigger string,
	now time.Time) error {
	base := filepath.Base(path)
	walCopy, err := captureFrom(path, walFD, wal, filepath.Join(staging, base+"-wal"))
	if err != nil {
		return err
	}
	var shm *capturedFile
	if id, ok := sidecars["-shm"]; ok && id != (Identity{}) {
		if fd, ok := captureDescriptor(id); ok {
			if copied, err := captureFrom(path, fd, id, filepath.Join(staging, base+"-shm")); err == nil {
				shm = &copied
			}
		}
	}
	main, err := captureMain(probe, path, staging)
	if err != nil {
		return err
	}
	manifest := captureManifest{
		CapturedAt: now.Format("2006-01-02T15:04:05Z"),
		Database:   path,
		Go:         runtime.Version(),
		Main:       main,
		Note:       captureNote,
		AtPath:     SidecarIdentities(path),
		PID:        os.Getpid(),
		SHM:        shm,
		SQLite:     sqlite3.SQLITE_VERSION,
		Trigger:    trigger,
		Version:    RetiredVersion,
		WAL:        walCopy,
	}
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(manifest); err != nil {
		return err
	}
	return fsx.Write(filepath.Join(staging, RetiredManifest), out.Bytes(), 0o600)
}

// captureMain reads the main database through probe, copying it in full up to RetiredImageMax or saving only its header above that limit.
func captureMain(probe *Prober, path, staging string) (capturedMain, error) {
	header, ok := probe.Read(path, 0, HeaderSize)
	if !ok {
		return capturedMain{}, &CaptureError{Path: path, Text: fmt.Sprintf("Cannot read the header of %s, so the retired write-ahead log "+
			"was not captured.", path)}
	}
	info, err := os.Stat(path)
	if err != nil {
		return capturedMain{}, err
	}
	main := capturedMain{Header: ParseHeader(header), Size: info.Size()}
	if id, ok := IdentityAt(path); ok {
		main.Identity = &id
	}
	base := filepath.Base(path)
	if main.Size <= RetiredImageMax {
		copied, err := captureCopy(path, func(off int64, n int) ([]byte, error) {
			chunk, _ := probe.Read(path, off, n)
			return chunk, nil
		}, filepath.Join(staging, base), main.Size)
		if err != nil {
			return capturedMain{}, err
		}
		main.Mode, main.File, main.Bytes, main.SHA256 = "copied", copied.File, copied.Bytes, copied.SHA256
		return main, nil
	}
	name := base + ".header"
	f, err := os.OpenFile(filepath.Join(staging, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return capturedMain{}, err
	}
	_, err = f.Write(header)
	if err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return capturedMain{}, err
	}
	main.Mode, main.File, main.Bytes = "header_only", name, int64(len(header))
	return main, nil
}

// captureDescriptor finds this process's open file descriptor matching id without using file paths.
func captureDescriptor(id Identity) (int, bool) {
	own, ok := OwnDescriptors()
	if !ok {
		return 0, false
	}
	for _, d := range own {
		if d.Dev == id.Dev && d.Ino == id.Ino {
			return d.FD, true
		}
	}
	return 0, false
}

// captureFrom copies the file behind fd into dest using positioned reads, verifying the file identity before and after copying.
func captureFrom(path string, fd int, id Identity, dest string) (capturedFile, error) {
	held, size, err := sidecarStat(fd)
	if err != nil || held != id {
		return capturedFile{}, captureGone(path, dest, id, err)
	}
	buf := make([]byte, min(captureChunk, max(size, 1)))
	copied, err := captureCopy(path, func(off int64, n int) ([]byte, error) {
		got, err := sidecarRead(fd, buf[:n], off)
		return buf[:got], err
	}, dest, size)
	if err != nil {
		return capturedFile{}, err
	}
	if held, _, err := sidecarStat(fd); err != nil || held != id {
		os.Remove(dest)
		return capturedFile{}, captureGone(path, dest, id, err)
	}
	copied.Identity = id
	return copied, nil
}

// captureGone returns a *CaptureError indicating that fd no longer refers to the expected file.
func captureGone(path, dest string, id Identity, err error) *CaptureError {
	return &CaptureError{Path: path, Text: fmt.Sprintf("This process no longer has file %d:%d open to copy %s, so the retired "+
		"write-ahead log of %s was not captured.", id.Dev, id.Ino, filepath.Base(dest), path), Err: err}
}

// captureCopy streams size bytes from read into a temporary part file, fsyncs, verifies the byte count, and renames to dest.
func captureCopy(path string, read func(off int64, n int) ([]byte, error), dest string, size int64) (capturedFile, error) {
	part := dest + capturePart
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return capturedFile{}, err
	}
	digest := sha256.New()
	var done int64
	for done < size {
		var chunk []byte
		if chunk, err = read(done, int(min(captureChunk, size-done))); err != nil || len(chunk) == 0 {
			break
		}
		if _, err = f.Write(chunk); err != nil {
			break
		}
		digest.Write(chunk)
		done += int64(len(chunk))
	}
	if err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err == nil && done != size {
		err = &CaptureError{Path: path, Text: fmt.Sprintf("Read only %d of %d bytes from %s; the retired write-ahead log capture is "+
			"incomplete and can be retried.", done, size, filepath.Base(dest))}
	}
	if err == nil {
		err = os.Rename(part, dest)
	}
	if err != nil {
		os.Remove(part)
		return capturedFile{}, err
	}
	return capturedFile{Bytes: done, File: filepath.Base(dest), SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}

// captureSync fsyncs dir on Unix so directory entries survive a crash without opening database files.
func captureSync(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if closed := d.Close(); err == nil {
		err = closed
	}
	if errors.Is(err, syscall.EINVAL) {
		return nil
	}
	return err
}

// captureFailed returns err if it is already a *CaptureError, or wraps it in a new *CaptureError.
func captureFailed(path, folder string, err error) error {
	if failed, ok := errors.AsType[*CaptureError](err); ok {
		return failed
	}
	return &CaptureError{Path: path, Text: fmt.Sprintf("Failed to write the retired write-ahead log for %s under %s: %s.",
		path, folder, err), Err: err}
}
