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

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const (
	// RetiredSuffix comes between the database file name and the capture time in the name of the folder that CaptureRetired makes beside
	// the database, so a backup or a sweep can tell such a folder by its name
	RetiredSuffix = ".retired-wal-"
	// RetiredManifest is the name of the manifest in a capture folder
	RetiredManifest = "manifest.json"
	// RetiredVersion is the layout version that a manifest records
	RetiredVersion = 1
	// RetiredImageMax is the largest database file a capture copies whole, so the folder holds a database and its log that open together.
	// A larger file keeps only its header in the capture: unlike the removed log, the database file outlives the process at its path, and
	// a copy of several gigabytes on the way out of a process is a worse failure than a capture with the header alone
	RetiredImageMax = 512 << 20
	// captureChunk is the most bytes one read moves while a capture copies a file
	captureChunk = 8 << 20
	// capturePartial ends the name of a capture folder while CaptureRetired still fills it, and capturePart ends the name of a file while
	// it is copied
	capturePartial = ".partial"
	capturePart    = ".part"
)

// captureNote is the note a manifest carries for whoever finds the capture
const captureNote = "Frames in the captured write-ahead log were committed by the retired generation. Whether they belong on top of the " +
	"database file now at the path is a decision for the person who runs this computer. Copy the captured database and log into a " +
	"folder of their own and inspect that copy before anything else."

// CaptureError is the error CaptureRetired returns when the retired generation could not be kept. Nothing was closed, moved or
// truncated, and the descriptors that keep the generation stay open, so the caller can run the capture again
type CaptureError struct {
	// Path is the database
	Path string
	// Text says what failed, as a sentence
	Text string
	// Err is the system error behind the failure, nil when there was none
	Err error
}

func (e *CaptureError) Error() string { return e.Text }

// Unwrap returns the system error behind the failure
func (e *CaptureError) Unwrap() error { return e.Err }

// capturedFile records one file a capture copied from a descriptor of this process. The fields follow the order of their JSON keys, so
// the manifest lists its keys sorted
type capturedFile struct {
	Bytes    int64    `json:"bytes"`
	File     string   `json:"file"`
	Identity Identity `json:"identity"`
	SHA256   string   `json:"sha256"`
}

// capturedMain records the database file at the path at the moment of the capture: copied whole, or its header alone above
// RetiredImageMax. Identity is null when the system gives the file no usable identity
type capturedMain struct {
	Bytes    int64     `json:"bytes"`
	File     string    `json:"file"`
	Header   Header    `json:"header"`
	Identity *Identity `json:"identity"`
	Mode     string    `json:"mode"`
	SHA256   string    `json:"sha256,omitempty"`
	Size     int64     `json:"size"`
}

// captureManifest is the manifest of one capture. AtPath records the log files at the path when the capture ran, which belong to a newer
// writer when one started since. SHM is null when the shared memory could not be copied: SQLite builds it again from the log, which is
// what matters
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

// CaptureRetired keeps, on disk and for good, the generation of the write-ahead log of the database at path that this process still holds
// open after the path stopped naming it, and returns the folder it made. The frames committed only in that log live in an open file
// that the system drops with the last descriptor on it, so stopping the writers would lose them. sidecars is what SidecarIdentities
// recorded for the handle: the log is found by that identity among this process's own descriptors and never by its path, so a removed
// log of another owner, or a newer log made at the same path, is never taken for it. probe is the prober that reads the live database
// for the handle, so the copy of the main file never closes a descriptor on it.
//
// The folder sits beside the database as <name>.retired-wal-<UTC time>-<pid>, numbered when that name is taken. It holds the log, the
// shared memory when it is still open here, the database file as it is at the path now, or its header alone above RetiredImageMax, and
// manifest.json with every identity, size and SHA-256 digest. Every file is written in full and flushed before its final name is given,
// and the folder gets its name last, so a folder with its final name is complete. Nothing is merged, and nothing is closed, moved or
// truncated. trigger names the moment of the capture for the manifest, such as halt or close. The error is a *CaptureError
func CaptureRetired(probe *Prober, path string, sidecars map[string]Identity, trigger string) (string, error) {
	wal, ok := sidecars["-wal"]
	if !ok || wal == (Identity{}) {
		return "", &CaptureError{Path: path, Text: fmt.Sprintf("There is no record of which write-ahead log the database %s used, and "+
			"icebath won't guess the log by its pathname, so the retired log was not captured.", path)}
	}
	walFD, ok := captureDescriptor(wal)
	if !ok {
		return "", &CaptureError{Path: path, Text: fmt.Sprintf("This process no longer holds the retired write-ahead log %d:%d of the "+
			"database %s, so it could not be captured.", wal.Dev, wal.Ino, path)}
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

// captureFolder returns the path of a new capture folder beside the database: <name>.retired-wal-<UTC time>-<pid>, with -1, -2 and on
// added while that folder, or its staging folder, is already there
func captureFolder(path string, now time.Time) string {
	dir := filepath.Dir(path)
	stem := filepath.Base(path) + RetiredSuffix + now.UTC().Format("20060102-150405") + "-" + strconv.Itoa(os.Getpid())
	final := filepath.Join(dir, stem)
	for n := 1; fsx.Lexists(final) || fsx.Lexists(final+capturePartial); n++ {
		final = filepath.Join(dir, stem+"-"+strconv.Itoa(n))
	}
	return final
}

// captureInto fills the staging folder: the log, the shared memory when it is still open here, the main file or its header, then the
// manifest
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

// captureMain records the database file at the path through the prober: copied whole up to RetiredImageMax, its header alone above it
func captureMain(probe *Prober, path, staging string) (capturedMain, error) {
	header, ok := probe.Read(path, 0, HeaderSize)
	if !ok {
		return capturedMain{}, &CaptureError{Path: path, Text: fmt.Sprintf("The header of the database file %s can't be read, so the "+
			"retired write-ahead log was not captured.", path)}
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

// captureDescriptor returns this process's descriptor on the file with the identity. It looks at identities only, never at paths, and the
// descriptor stays owned by the connection that opened it: the capture only reads from it. False when this process has none, or when the
// system gives no way to list a process's descriptors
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

// captureFrom copies the file behind a descriptor of this process into dest with positioned reads, after checking that the descriptor
// still refers to the file with the identity, and checks that again after the copy, so a descriptor number closed and given to another
// file meanwhile is never copied as a file of the database at path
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

// captureGone is the error for a descriptor that no longer refers to the file a capture of the database at path copies into dest
func captureGone(path, dest string, id Identity, err error) *CaptureError {
	return &CaptureError{Path: path, Text: fmt.Sprintf("This process no longer holds the file %d:%d that %s was to be copied from, so the "+
		"retired write-ahead log of the database %s was not captured.", id.Dev, id.Ino, filepath.Base(dest), path), Err: err}
}

// captureCopy writes size bytes, read through read in chunks of at most captureChunk bytes, into dest, for a capture of the database at
// path. The bytes go to a file named dest with capturePart added, which is flushed and then renamed to dest. A read that ends early
// removes the part file and returns a *CaptureError, because a short copy under a manifest that looks whole would let the caller give up
// the open log while the system still drops it at exit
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
		err = &CaptureError{Path: path, Text: fmt.Sprintf("Only %d of the %d bytes of %s could be read, so the retired write-ahead log "+
			"is not fully captured. The open log stays as it is, so the capture can run again.", done, size, filepath.Base(dest))}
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

// captureSync flushes the entries of a folder the capture made or renamed in, so the names outlive a crash. The live database is never
// opened here: a descriptor on the folder carries none of the locks SQLite keeps on the database file. Windows flushes a rename with the
// files and opens no folder for writing, so it has nothing to flush, and a file system that can't flush a folder answers EINVAL, which
// counts as flushed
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

// captureFailed returns err when it is a *CaptureError already, and otherwise a *CaptureError that says the capture could not be written
// under the folder
func captureFailed(path, folder string, err error) error {
	if failed, ok := errors.AsType[*CaptureError](err); ok {
		return failed
	}
	return &CaptureError{Path: path, Text: fmt.Sprintf("The retired write-ahead log of the database %s could not be written under %s: %s.",
		path, folder, err), Err: err}
}
