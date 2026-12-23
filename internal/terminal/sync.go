package terminal

import (
	"archive/tar"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	syncInterval = 5 * time.Second
	// Bypass sync rate limiting when set.
	forceSyncEnv = "ICEBATH_FORCE_FILE_SYNC"
	// Sentinel version key for files modified too recently to trust their metadata.
	racyKey = "-1:-1:-1:-1"
	// Sync-back retry parameters and temporary artifact cleanup threshold.
	syncBackAttempts = 3
	syncBackPrefix   = "icebath-sync-back-"
	syncBackStale    = 30 * time.Minute
)

var syncBackBackoff = []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second}

// SyncFile maps a host file path to its remote sandbox path.
type SyncFile struct {
	Host   string
	Remote string
	// Credential files are uploaded only and never synced back.
	UploadOnly bool
	// Permits new files created under RemoteDir (or path.Dir(Remote)) to sync back under HostDir (or filepath.Dir(Host)).
	AllowNewInDir bool
	HostDir       string
	RemoteDir     string
	// Directory-root rule used only for sync-back path inference when a writable synced folder starts with no files.
	DirOnly bool
	// With DirOnly, a host file or folder sync-back never creates, replaces or writes inside: a locked skill folder, every skill folder
	// while the lock record cannot be read, or a skills record such as the lock record itself.
	Locked bool
	// Marks a profile cache folder, which upload copies whole. Elsewhere sync-back never infers a new file inside a folder upload skips.
	Cache bool
}

// Transport defines file transfer callbacks for a remote backend.
type Transport struct {
	Upload func(host, remote string) error
	Delete func(remotes []string) error
	// Optional batch upload; falls back to single-file Upload when nil.
	BulkUpload func(files []SyncFile) error
	// Writes a tar archive at path for existing remote folders using ArchiveCommand path conventions (no leading /).
	// Nil disables sync-back. Only sync-back source folders are requested so unrelated remote paths are never read.
	BulkDownload func(tar string, folders []string) error
}

// ArchiveCommand builds a POSIX sh command that writes a tar archive of existing remote folders to out (or "-" for stdout),
// using relative paths without a leading / and excluding sockets. Missing folders are omitted, producing an empty archive if none exist.
func ArchiveCommand(out string, folders []string) string {
	names := make([]string, 0, len(folders))
	for _, folder := range folders {
		names = append(names, strings.TrimLeft(path.Clean(folder), "/"))
	}
	empty := "dd if=/dev/zero bs=10240 count=1 2>/dev/null"
	if out != "-" {
		empty = "dd if=/dev/zero of=" + strs.Quote(out) + " bs=10240 count=1 2>/dev/null"
	}
	script := "cd / && set -- && for d in " + strs.Quote(names...) + `; do if [ -e "$d" ]; then set -- "$@" "$d"; fi; done; ` +
		`if [ $# -gt 0 ]; then tar cf ` + strs.Quote(out) + ` --exclude='*.sock' "$@"; else ` + empty + `; fi`
	return "sh -c " + strs.Quote(script)
}

// FileSync synchronizes host files to a remote sandbox and pulls changes back on teardown.
type FileSync struct {
	config     *config.Config
	files      func() []SyncFile
	transport  Transport
	mu         sync.Mutex
	synced     map[string]string
	pushed     map[string]string
	uploadOnly map[string]bool
	last       time.Time
	// Each file the remote held before the first push, by remote path, and whether that measurement ran
	before   map[string]heldFile
	measured bool
}

// heldFile stores archive metadata for a remote file: its tar modification time and (for pre-session measurements) its SHA-256 digest.
type heldFile struct {
	digest   string
	modified time.Time
}

// NewFileSync creates a FileSync using files and transport.
func NewFileSync(cfg *config.Config, files func() []SyncFile, transport Transport) *FileSync {
	return &FileSync{config: cfg, files: files, transport: transport, synced: map[string]string{}, pushed: map[string]string{}, uploadOnly: map[string]bool{}}
}

// fileKey returns a version key for path, or racyKey if modified too recently to ensure a re-check on the next sync.
func fileKey(path string) (string, bool) {
	version, settled := fsx.Settled(path)
	switch {
	case version == "":
		return "", false
	case !settled:
		return racyKey, true
	}
	return version, true
}

// Sync uploads changed files and deletes removed files unless rate-limited, rolling back state on failure.
func (s *FileSync) Sync(force bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !force && s.config.Getenv(forceSyncEnv) == "" && !s.last.IsZero() && time.Since(s.last) < syncInterval {
		return
	}
	current := s.files()
	for _, mount := range CredentialFiles(s.config) {
		s.uploadOnly[onlyKey(mount.Host)] = true
	}
	for _, f := range current {
		if f.UploadOnly {
			s.uploadOnly[onlyKey(f.Host)] = true
		}
	}
	if !s.measured && s.transport.BulkDownload != nil {
		s.measure(current)
	}
	previousSynced, previousPushed := maps.Clone(s.synced), maps.Clone(s.pushed)
	if err := s.sync(current); err != nil {
		s.synced, s.pushed = previousSynced, previousPushed
		log.Warn().Err(err).Msg("file_sync: sync failed, rolled back state")
	}
}

// Logged when the files a remote held before the first push could not be measured.
const unmeasured = "file_sync: could not list existing remote files, so files left by earlier sessions may sync back at teardown"

// measure records the SHA-256 and archive timestamp for every existing file in sync-back folders before the first push.
// On persistent remotes (such as SSH hosts or reused sandboxes), this distinguishes pre-existing leftovers from changes written during
// this session. Runs at most once even if download fails so newly created files are never misclassified as leftovers.
func (s *FileSync) measure(current []SyncFile) {
	s.measured = true
	removeStaleSyncTemp()
	archive, err := os.CreateTemp("", fmt.Sprintf("%s%d-*.tar", syncBackPrefix, os.Getpid()))
	if err != nil {
		log.Warn().Err(err).Msg(unmeasured)
		return
	}
	archive.Close()
	defer os.Remove(archive.Name())
	if err := s.transport.BulkDownload(archive.Name(), remoteFolders(current)); err != nil {
		log.Warn().Err(err).Msg(unmeasured)
		return
	}
	limit := cast.ToInt64(s.config.Get(terminalconfig.SyncBackMax))
	if st, err := os.Stat(archive.Name()); err == nil && st.Size() > limit {
		log.Warn().Int64("bytes", st.Size()).Any("cap", s.config.Written(terminalconfig.SyncBackMax)).Str("override", terminalconfig.SyncBackMax).
			Msg(unmeasured)
		return
	}
	before, err := heldFiles(archive.Name(), true)
	if err != nil {
		log.Warn().Err(err).Msg(unmeasured)
		return
	}
	s.before = before
}

// heldFiles indexes regular files in archive by staged remote path, recording modification times and (when digests is true) SHA-256
// hashes. Hard links reuse the entry recorded for the earlier regular file they reference.
func heldFiles(archive string, digests bool) (map[string]heldFile, error) {
	out := map[string]heldFile{}
	err := readSyncArchive(archive, func(h *tar.Header, body io.Reader) error {
		if h.Typeflag != tar.TypeReg && h.Typeflag != tar.TypeGNUSparse && h.Typeflag != tar.TypeLink {
			return nil
		}
		// Normalize entry names identically to teardown extraction so remote paths match sync-back lookups.
		clean, ok := syncName(h.Name)
		if !ok {
			return nil
		}
		if h.Typeflag == tar.TypeLink {
			if from, named := syncName(h.Linkname); named {
				if held, known := out["/"+from]; known {
					out["/"+clean] = held
				}
			}
			return nil
		}
		held := heldFile{modified: h.ModTime}
		if digests {
			sum := sha256.New()
			if _, err := io.Copy(sum, body); err != nil {
				return err
			}
			held.digest = hex.EncodeToString(sum.Sum(nil))
		}
		out["/"+clean] = held
		return nil
	})
	return out, err
}

// worked filters out pre-existing remote files that were never modified during this session (matching both the baseline SHA-256 and
// archive modification time in arrived). Rewritten files have updated archive timestamps and are kept. Comparing tar timestamps avoids
// false positives when local temp filesystems have coarser timestamp resolution than the remote.
func (s *FileSync) worked(planned []landing, arrived map[string]heldFile) []landing {
	return slices.DeleteFunc(planned, func(l landing) bool {
		held, ok := s.before[l.remote]
		if at, staged := arrived[l.remote]; !ok || !staged || l.pushed || !at.modified.Equal(held.modified) {
			return false
		}
		if digest, err := fsx.Digest(l.staged); err != nil || digest != held.digest {
			return false
		}
		log.Debug().Str("remote", l.remote).Msg("sync_back: skipping file that already existed on remote before this session")
		return true
	})
}

// remoteFolders returns sorted, non-nested remote directories eligible for sync-back (folders accepting new files and parent folders
// for non-upload-only mapped files).
func remoteFolders(mapping []SyncFile) []string {
	var out []string
	for _, f := range mapping {
		dir := f.RemoteDir
		switch {
		case f.UploadOnly || f.Locked:
			continue
		case dir == "" && !f.DirOnly && f.Remote != "":
			dir = path.Dir(f.Remote)
		}
		if dir = path.Clean(dir); dir != "." && dir != "/" && !slices.Contains(out, dir) {
			out = append(out, dir)
		}
	}
	all := slices.Clone(out)
	out = slices.DeleteFunc(out, func(dir string) bool {
		return slices.ContainsFunc(all, func(other string) bool { return strings.HasPrefix(dir, other+"/") })
	})
	slices.Sort(out)
	return out
}

func (s *FileSync) sync(current []SyncFile) error {
	upload, synced, deleted, err := s.plan(current)
	if err != nil {
		return err
	}
	if len(upload) == 0 && len(deleted) == 0 {
		s.synced, s.last = synced, time.Now()
		return nil
	}
	staging, err := os.MkdirTemp("", "icebath-sync-push-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	var staged []SyncFile
	pushed := map[string]string{}
	for i, f := range upload {
		local := filepath.Join(staging, strconv.Itoa(i))
		if err := fsx.Copy(f.Host, local); err != nil {
			return err
		}
		digest, err := fsx.Digest(local)
		if err != nil {
			return err
		}
		pushed[f.Remote] = digest
		staged = append(staged, SyncFile{Host: local, Remote: f.Remote})
	}
	if err := s.push(staged, deleted); err != nil {
		return err
	}
	maps.Copy(s.pushed, pushed)
	for _, remote := range deleted {
		delete(synced, remote)
		delete(s.pushed, remote)
	}
	s.synced, s.last = synced, time.Now()
	return nil
}

// plan computes files to upload, updated sync state, and remote paths to delete.
func (s *FileSync) plan(current []SyncFile) ([]SyncFile, map[string]string, []string, error) {
	var upload []SyncFile
	synced := maps.Clone(s.synced)
	for _, f := range current {
		if f.DirOnly {
			continue
		}
		key, ok := fileKey(f.Host)
		if !ok || key != racyKey && s.synced[f.Remote] == key {
			continue
		}
		synced[f.Remote] = key
		if pushed, ok := s.pushed[f.Remote]; ok {
			digest, err := fsx.Digest(f.Host)
			if err != nil {
				return nil, nil, nil, err
			}
			if digest == pushed {
				continue
			}
		}
		upload = append(upload, f)
	}
	present := map[string]bool{}
	for _, f := range current {
		if !f.DirOnly {
			present[f.Remote] = true
		}
	}
	var deleted []string
	for remote := range s.synced {
		if !present[remote] {
			deleted = append(deleted, remote)
		}
	}
	slices.Sort(deleted)
	return upload, synced, deleted, nil
}

func (s *FileSync) push(upload []SyncFile, deleted []string) error {
	if len(upload) > 0 {
		if s.transport.BulkUpload != nil {
			if err := s.transport.BulkUpload(upload); err != nil {
				return err
			}
		} else {
			for _, f := range upload {
				if err := s.transport.Upload(f.Host, f.Remote); err != nil {
					return err
				}
			}
		}
		log.Debug().Int("count", len(upload)).Msg("file_sync: uploaded files")
	}
	if len(deleted) > 0 {
		if err := s.transport.Delete(deleted); err != nil {
			return err
		}
		log.Debug().Strs("paths", deleted).Msg("file_sync: deleted")
	}
	return nil
}

// RemoveCommand and MkdirCommand build remote shell commands for batch file operations.
func RemoveCommand(remotes []string) string { return "rm -f " + strs.Quote(remotes...) }
func MkdirCommand(dirs []string) string     { return "mkdir -p " + strs.Quote(dirs...) }

// Parents returns sorted unique parent directories for files.
func Parents(files []SyncFile) []string {
	var dirs []string
	for _, f := range files {
		if f.DirOnly {
			continue
		}
		if dir := path.Dir(f.Remote); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// SyncBack downloads remote changes, extracts them, and copies modified files back to the host under a profile lock. Failed download,
// extraction, or staging passes retry after backoff without holding the environment mutex so concurrent Sync calls are not blocked.
func (s *FileSync) SyncBack() {
	var last error
	for attempt := range syncBackAttempts {
		var due bool
		if due, last = s.syncBackHeld(); !due || last == nil {
			return
		}
		if attempt < syncBackAttempts-1 {
			log.Warn().Int("attempt", attempt+1).Err(last).Dur("delay", syncBackBackoff[attempt]).Msg("sync_back: attempt failed, retrying")
			time.Sleep(syncBackBackoff[attempt])
		}
	}
	log.Warn().Int("attempts", syncBackAttempts).Err(last).Msg("sync_back: all attempts failed")
}

// syncBackHeld runs one sync-back pass under the environment mutex. Returns due=false when BulkDownload is unset or Sync never ran.
// Even if no files were uploaded initially, sync-back still collects new files created inside profile skills and cache folders.
func (s *FileSync) syncBackHeld() (due bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transport.BulkDownload == nil {
		return false, nil
	}
	// The first Sync establishes the remote baseline, so before it runs nothing from this session needs syncing back.
	if !s.measured {
		log.Debug().Msg("sync_back: no sync ran, skipping")
		return false, nil
	}
	lock := filepath.Join(s.config.ProfileDir(s.config.Profile()), ".sync.lock")
	os.MkdirAll(filepath.Dir(lock), 0o755)
	return true, s.syncBackOnce(lock)
}

func (s *FileSync) syncBackOnce(lock string) error {
	unlock, err := fsx.Lock(context.Background(), lock, 24*time.Hour)
	if err != nil {
		return err
	}
	defer unlock()
	removeStaleSyncTemp()
	archive, err := os.CreateTemp("", fmt.Sprintf("%s%d-*.tar", syncBackPrefix, os.Getpid()))
	if err != nil {
		return err
	}
	archive.Close()
	defer os.Remove(archive.Name())
	planned := s.files()
	if err := s.transport.BulkDownload(archive.Name(), remoteFolders(planned)); err != nil {
		return err
	}
	limit := cast.ToInt64(s.config.Get(terminalconfig.SyncBackMax))
	if st, err := os.Stat(archive.Name()); err == nil && st.Size() > limit {
		log.Warn().Int64("bytes", st.Size()).Any("cap", s.config.Written(terminalconfig.SyncBackMax)).
			Str("override", terminalconfig.SyncBackMax).Msg("sync_back: remote tar exceeds the extraction cap, skipping extraction")
		return nil
	}
	staging, err := os.MkdirTemp("", fmt.Sprintf("%s%d-", syncBackPrefix, os.Getpid()))
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	// Stage extracted files inside a dedicated subdirectory under the 0700 temp folder. Links and special files commonly produced in
	// sandboxes (such as virtual environments or node_modules/.bin) are skipped without failing neighboring regular files.
	tree := filepath.Join(staging, "tree")
	skipped, err := extractSyncBack(archive.Name(), tree, limit)
	if errors.Is(err, errSyncBackOver) {
		log.Warn().Any("cap", s.config.Written(terminalconfig.SyncBackMax)).Str("override", terminalconfig.SyncBackMax).
			Msg("sync_back: the files in the remote tar exceed the extraction cap, skipping extraction")
		return nil
	}
	if err != nil {
		return err
	}
	if skipped > 0 {
		log.Warn().Int("skipped", skipped).Msg("sync_back: skipped links and special files in remote folders, which are not copied back")
	}
	// Everything that reads the staged files, hashing them included, runs before the lock record is held.
	landings, err := s.landings(tree, planned)
	if err != nil || len(landings) == 0 {
		return err
	}
	if len(s.before) > 0 {
		arrived, err := heldFiles(archive.Name(), false)
		if err != nil {
			return err
		}
		if landings = s.worked(landings, arrived); len(landings) == 0 {
			return nil
		}
	}
	// The lock state is read again once the files are planned, right before the writes it governs, and the lock record stays held until
	// the last write, so a skill locked meanwhile waits for this pass instead of taking changes after it showed as locked. The order is
	// .sync.lock, then the record lock, and nothing takes them the other way round.
	release, err := skills.HoldRecord(context.Background(), s.config)
	if err != nil {
		return err
	}
	defer release()
	mapping := s.files()
	locked, uploadOnly := lockedSpots(mapping), s.onlyFiles(mapping)
	// Individual file write errors do not abort remaining files or trigger redownloads. Path rejections are permanent, while transient
	// write failures already retry in place.
	applied, failed := 0, 0
	for _, l := range landings {
		wrote, err := l.land(locked, uploadOnly)
		if refused, ok := errors.AsType[refusedFile](err); ok {
			failed++
			log.Warn().Str("remote", refused.remote).Str("host", l.host).Str("reason", refused.reason).
				Msg("sync_back: skipped a file with an unsupported path on this host, applying remaining files")
			continue
		}
		if err != nil {
			failed++
			log.Warn().Err(err).Str("remote", l.remote).Str("host", l.host).
				Msg("sync_back: failed to write a file, skipping its sandbox change and continuing with remaining files")
			continue
		}
		if wrote {
			applied++
			s.landed(l)
		}
	}
	if applied > 0 || failed > 0 {
		log.Info().Int("count", applied).Int("left_out", failed).Msg("sync_back: applied changed files")
	}
	return nil
}

// onlyFiles builds the upload-only host path set (using onlyKey) from previously pushed upload-only paths, profile credential files,
// and upload-only entries in mapping.
func (s *FileSync) onlyFiles(mapping []SyncFile) map[string]bool {
	out := maps.Clone(s.uploadOnly)
	for _, mount := range CredentialFiles(s.config) {
		out[onlyKey(mount.Host)] = true
	}
	for _, f := range mapping {
		if f.UploadOnly {
			out[onlyKey(f.Host)] = true
		}
	}
	return out
}

// SyncTemp returns the temporary files and folders that copying sandbox files back created in the temporary folder.
func SyncTemp() []string {
	found, _ := filepath.Glob(filepath.Join(os.TempDir(), syncBackPrefix+"*"))
	return found
}

// removeStaleSyncTemp cleans up orphaned sync-back temp files from dead processes or past syncBackStale.
func removeStaleSyncTemp() {
	candidates, _ := filepath.Glob(filepath.Join(os.TempDir(), syncBackPrefix+"*"))
	for _, candidate := range candidates {
		st, err := os.Lstat(candidate)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		owner, _, _ := strings.Cut(strings.TrimPrefix(filepath.Base(candidate), syncBackPrefix), "-")
		pid, err := strconv.Atoi(owner)
		if (err != nil || Running(pid)) && time.Since(st.ModTime()) < syncBackStale {
			continue
		}
		os.RemoveAll(candidate)
	}
}

// errSyncBackOver indicates that extracted sync-back files exceed the configured byte cap.
var errSyncBackOver = errors.New("sync_back: the remote files exceed the extraction cap")

// syncName normalizes tar member name to a slash-separated path relative to the staging root, matching measure and extractSyncBack.
// Returns ok=false for root entries, path traversals escaping the tree, or Windows alternate data stream names.
func syncName(name string) (clean string, ok bool) {
	if runtime.GOOS == "windows" {
		name = strings.ReplaceAll(name, `\`, "/")
	}
	name = strings.TrimLeft(name, "/")
	if filepath.VolumeName(name) != "" || filepath.IsAbs(name) {
		return "", false
	}
	clean = path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	// Rejects Windows alternate data stream syntax (colons in path names).
	if runtime.GOOS == "windows" && strings.Contains(clean, ":") {
		return "", false
	}
	return clean, true
}

// syncMode returns the permissions a staged file gets from those in the archive: the owner can always read and write it, nobody else
// can write it, and it is executable only where the owner could execute it.
func syncMode(mode fs.FileMode) fs.FileMode {
	mode &= 0o755
	if mode&0o100 == 0 {
		mode &^= 0o111
	}
	return mode | 0o600
}

// extractSyncBack extracts regular files and directories from archive into tree and returns the count of skipped entries.
// Hard links pointing to previously staged regular files are materialized as file copies. Symlinks, devices, FIFOs, invalid hard links,
// escaping paths, and file/directory collisions are skipped and counted without aborting other entries. Extraction never creates symlinks
// and aborts with errSyncBackOver if total written bytes exceed limit.
func extractSyncBack(archive, tree string, limit int64) (skipped int, err error) {
	if err := os.MkdirAll(tree, 0o700); err != nil {
		return 0, err
	}
	root := fsx.Resolved(tree)
	left := limit
	// target returns where the member named name is staged, with its parent folder made, or "" when it cannot be staged.
	target := func(name string) (string, error) {
		clean, ok := syncName(name)
		if !ok {
			return "", nil
		}
		at := filepath.Join(root, filepath.FromSlash(clean))
		switch err := os.MkdirAll(filepath.Dir(at), 0o700); {
		case errors.Is(err, syscall.ENOTDIR), errors.Is(err, fs.ErrExist):
			return "", nil
		case err != nil:
			return "", err
		}
		if !fsx.Within(fsx.Resolved(filepath.Dir(at)), root) {
			return "", nil
		}
		return at, nil
	}
	// write stages body as the file at, which may hold size bytes of the budget.
	write := func(at string, body io.Reader, size int64, mode fs.FileMode, modified time.Time) error {
		if size > left {
			return errSyncBackOver
		}
		out, err := os.OpenFile(at, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		wrote, err := io.Copy(out, io.LimitReader(body, left+1))
		left -= wrote
		if closing := out.Close(); err == nil {
			err = closing
		}
		switch {
		case err != nil:
			return err
		case left < 0:
			return errSyncBackOver
		}
		if err := os.Chmod(at, syncMode(mode)); err != nil {
			return err
		}
		if !modified.IsZero() {
			_ = os.Chtimes(at, modified, modified)
		}
		return nil
	}
	leave := func(h *tar.Header, why string) {
		skipped++
		log.Debug().Str("member", h.Name).Int("type", int(h.Typeflag)).Str("why", why).Msg("sync_back: skipped an entry from the remote tar archive")
	}
	err = readSyncArchive(archive, func(h *tar.Header, body io.Reader) error {
		switch h.Typeflag {
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			return nil
		case tar.TypeDir:
			at, err := target(h.Name)
			if err != nil {
				return err
			}
			if at == "" {
				// Skip counting the root directory entry itself.
				if clean := path.Clean(strings.TrimLeft(h.Name, "/")); clean != "." {
					leave(h, "path cannot be staged")
				}
				return nil
			}
			if info, err := os.Lstat(at); err == nil && !info.IsDir() {
				leave(h, "existing file blocks directory path")
				return nil
			}
			return os.MkdirAll(at, 0o700)
		case tar.TypeReg, tar.TypeGNUSparse, tar.TypeLink:
			at, err := target(h.Name)
			if err != nil {
				return err
			}
			if at == "" {
				leave(h, "path cannot be staged")
				return nil
			}
			if info, err := os.Lstat(at); err == nil && !info.Mode().IsRegular() {
				leave(h, "existing directory blocks file path")
				return nil
			}
			if h.Typeflag != tar.TypeLink {
				return write(at, body, h.Size, h.FileInfo().Mode(), h.ModTime)
			}
			// Hard links have no inline data, so bytes are copied from the target file staged earlier in the archive.
			from, err := target(h.Linkname)
			if err != nil {
				return err
			}
			info, statErr := os.Lstat(from)
			if from == "" || from == at || statErr != nil || !info.Mode().IsRegular() {
				leave(h, "hard link target was not staged as a regular file")
				return nil
			}
			source, err := os.Open(from)
			if err != nil {
				return err
			}
			defer source.Close()
			return write(at, source, info.Size(), info.Mode(), info.ModTime())
		}
		leave(h, "not a regular file or directory")
		return nil
	})
	return skipped, err
}

// readSyncArchive streams every entry from the plain tar archive at archivePath to visit, stopping on the first error returned.
func readSyncArchive(archivePath string, visit func(h *tar.Header, body io.Reader) error) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	tr := tar.NewReader(f)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := visit(h, tr); err != nil {
			return err
		}
	}
}

// landing is one sandbox file planned to be written here: the staged copy, its remote path, the host path and the folder the write must
// stay inside, whether the sandbox was pushed this path, and whether this computer's copy changed since that push as well.
type landing struct {
	staged, remote, host, dir  string
	pushedDigest, stagedDigest string
	pushed, conflict           bool
	// aside is where the local copy is backed up before the sandbox version overwrites it on conflict.
	aside string
}

// Conflict copies are saved under <profile>/cache/sync-conflicts/<stamp>/<rel> and kept for 30 days.
const (
	conflictsFolder = "sync-conflicts"
	conflictStamp   = "20060102T150405Z"
	conflictsKept   = 30 * 24 * time.Hour
)

// conflictDir returns a unique timestamped directory under root for this sync-back pass.
// If another pass already used the same second, it appends a numeric suffix (-1, -2, ...).
func conflictDir(root string, now time.Time) string {
	base := now.UTC().Format(conflictStamp)
	candidate := filepath.Join(root, base)
	if !fsx.Lexists(candidate) {
		return candidate
	}
	for n := 1; ; n++ {
		candidate = filepath.Join(root, base+"-"+strconv.Itoa(n))
		if !fsx.Lexists(candidate) {
			return candidate
		}
	}
}

// conflictTime parses the UTC timestamp from a conflict pass directory name (<stamp> or <stamp>-N).
func conflictTime(name string) (time.Time, bool) {
	base, suffix, hasSuffix := strings.Cut(name, "-")
	if hasSuffix {
		if n, err := strconv.Atoi(suffix); err != nil || n < 1 {
			return time.Time{}, false
		}
	}
	at, err := time.Parse(conflictStamp, base)
	return at, err == nil
}

// asidePath returns the backup path inside folder for host: relative to profile when under the profile
// directory, or under outside/<volume>/<path> otherwise so files never collide.
func asidePath(folder, profile, host string) string {
	if rel, err := filepath.Rel(profile, host); err == nil && filepath.IsLocal(rel) {
		return filepath.Join(folder, rel)
	}
	full := host
	if abs, err := filepath.Abs(host); err == nil {
		full = abs
	}
	volume := filepath.VolumeName(full)
	named := strings.Map(func(r rune) rune {
		if r == ':' || r == '\\' || r == '/' {
			return -1
		}
		return r
	}, volume)
	return filepath.Join(folder, "outside", named, strings.TrimLeft(full[len(volume):], `/\`))
}

// setAside copies the regular file at host (without following symlinks) to aside, preserving mode and mtime.
// If aside already exists, it chooses a collision-safe sibling path and returns the path actually written.
func setAside(host, aside string) (string, error) {
	if aside == "" {
		return "", errors.New("no backup path provided for conflict copy")
	}
	linfo, err := os.Lstat(host)
	if err != nil {
		return "", err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return "", fmt.Errorf("conflict source %q is not a regular file", host)
	}
	in, err := os.OpenFile(host, os.O_RDONLY|noFollow, 0)
	if err != nil {
		return "", err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() {
		return "", fmt.Errorf("conflict source %q is not a regular file", host)
	}
	if err := os.MkdirAll(filepath.Dir(aside), 0o700); err != nil {
		return "", err
	}
	var out *os.File
	dest := aside
	for n := 0; ; n++ {
		if n > 0 {
			dest = aside + "-" + strconv.Itoa(n)
		}
		out, err = os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		break
	}
	perm := st.Mode().Perm()
	if err := fsx.Restrict(out, perm); err != nil {
		out.Close()
		os.Remove(dest)
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dest)
		return "", err
	}
	if err := out.Close(); err != nil {
		os.Remove(dest)
		return "", err
	}
	if err := os.Chmod(dest, perm); err != nil {
		os.Remove(dest)
		return "", err
	}
	if err := os.Chtimes(dest, time.Now(), st.ModTime()); err != nil {
		os.Remove(dest)
		return "", err
	}
	return dest, nil
}

// sweepConflicts removes timestamped conflict pass directories older than conflictsKept from root,
// leaving newer passes and unrelated entries untouched.
func sweepConflicts(root string, now time.Time) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if at, ok := conflictTime(entry.Name()); ok && entry.IsDir() && now.Sub(at) > conflictsKept {
			os.RemoveAll(filepath.Join(root, entry.Name()))
		}
	}
}

// landings builds the write plan from the extracted tree: staged files that changed from their pushed state, map to host targets, are not
// upload-only, and are not git repository metadata. Hashing runs before acquiring the lock record (matching worked), and final write
// eligibility is enforced under the lock in land.
func (s *FileSync) landings(tree string, mapping []SyncFile) ([]landing, error) {
	// An empty archive, from a remote holding none of the folders asked for, extracts to nothing.
	if !fsx.IsDir(tree) {
		return nil, nil
	}
	uploadOnly := s.onlyFiles(mapping)
	direct := map[string]SyncFile{}
	for _, f := range mapping {
		if _, seen := direct[f.Remote]; !f.DirOnly && f.Remote != "" && !seen {
			direct[f.Remote] = f
		}
	}
	repository := repositoryParts(tree, mapping, uploadOnly)
	// Backup directory for any files modified both locally and in the sandbox during this pass.
	profile, now := s.config.ProfileDir(s.config.Profile()), time.Now()
	conflicts := filepath.Join(profile, "cache", conflictsFolder)
	sweepConflicts(conflicts, now)
	aside := conflictDir(conflicts, now)
	var out []landing
	err := filepath.WalkDir(tree, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		// Staging writes only regular files, so skip any other entry types encountered.
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(tree, p)
		if err != nil {
			return err
		}
		l, ok, err := s.planned(p, "/"+filepath.ToSlash(rel), direct, mapping, uploadOnly, repository)
		if ok {
			if l.conflict {
				l.aside = asidePath(aside, profile, l.host)
			}
			out = append(out, l)
		}
		return err
	})
	return out, err
}

// planned plans one staged file at remote, reporting whether it is to land.
func (s *FileSync) planned(staged, remote string, direct map[string]SyncFile, mapping []SyncFile, uploadOnly, repository map[string]bool) (
	landing, bool, error) {
	pushed, hasPushed := s.pushed[remote]
	var stagedDigest string
	if hasPushed {
		var err error
		stagedDigest, err = fsx.Digest(staged)
		if err != nil || stagedDigest == pushed {
			return landing{}, false, err
		}
	}
	l := landing{staged: staged, remote: remote, pushed: hasPushed, pushedDigest: pushed, stagedDigest: stagedDigest}
	if f, ok := direct[remote]; ok {
		l.host, l.dir = f.Host, cmp.Or(f.HostDir, filepath.Dir(f.Host))
	} else {
		l.host, l.dir = inferHostDir(remote, mapping, uploadOnly)
	}
	switch {
	case l.host == "":
		log.Debug().Str("remote", remote).Msg("sync_back: skipping remote file with no host mapping")
		return landing{}, false, nil
	case uploadOnly[onlyKey(l.host)]:
		log.Debug().Str("remote", remote).Msg("sync_back: skipping upload-only credential file")
		return landing{}, false, nil
	case inRepository(remote, repository):
		log.Warn().Str("remote", remote).Str("host", l.host).
			Msg("sync_back: skipped file that would turn a local directory into a git repository")
		return landing{}, false, nil
	}
	if hasPushed {
		if st, err := os.Lstat(l.host); err == nil && st.Mode()&os.ModeSymlink == 0 && st.Mode().IsRegular() {
			if digest, err := fsx.Digest(l.host); err == nil && digest != pushed && digest != stagedDigest {
				l.conflict = true
			}
		}
	}
	return l, true, nil
}

// land writes one planned file while holding the record lock, reporting whether it wrote.
// Locked paths, upload-only files, and host files the sandbox was never pushed are left untouched.
func (l landing) land(locked []fsx.Spot, uploadOnly map[string]bool) (bool, error) {
	switch {
	case uploadOnly[onlyKey(l.host)]:
		log.Debug().Str("remote", l.remote).Msg("sync_back: skipping upload-only credential file")
		return false, nil
	case lockedHost(l.host, locked):
		log.Warn().Str("remote", l.remote).Str("host", l.host).
			Msg("sync_back: kept local copy of locked skill or skills record, skipping sandbox change")
		return false, nil
	case !l.pushed && fsx.Lexists(l.host):
		log.Warn().Str("remote", l.remote).Str("host", l.host).
			Msg("sync_back: kept existing local file that was never uploaded to the sandbox")
		return false, nil
	}
	kept := ""
	if l.conflict {
		// Validates the target path before backing it up so symlinks, directories, or directory escapes are refused first.
		_, target, existing, err := validateSyncedTarget(l.host, l.dir, false)
		if err != nil {
			if refused, ok := errors.AsType[refusedFile](err); ok {
				refused.remote = l.remote
				return false, refused
			}
			return false, err
		}
		if existing != nil {
			hostDigest, derr := fsx.Digest(target)
			if derr == nil && hostDigest != l.pushedDigest && hostDigest != l.stagedDigest {
				kept, err = setAside(target, l.aside)
				if err != nil {
					log.Warn().Err(err).Str("remote", l.remote).Str("host", l.host).
						Msg("sync_back: kept local file changed on both sides because backup copy failed, skipping sandbox change")
					return false, nil
				}
			}
		}
	}
	if err := writeSyncedFile(l.staged, l.host, l.dir); err != nil {
		if kept != "" {
			os.Remove(kept)
		}
		if refused, ok := errors.AsType[refusedFile](err); ok {
			refused.remote = l.remote
			return false, refused
		}
		return false, err
	}
	if kept != "" {
		log.Warn().Str("remote", l.remote).Str("host", l.host).Str("kept", kept).
			Msg("sync_back: file changed locally and in sandbox, applied sandbox version and backed up local copy")
	}
	return true, nil
}

// landed records a file sync-back wrote as one the remote holds in this state, so a later Sync does not push back what the sandbox
// gave. The file's version here is kept only for a remote path Sync already tracks: Sync deletes from the remote every tracked path
// the mapping no longer lists, and a new file the sandbox made is the mapping's to list or not.
func (s *FileSync) landed(l landing) {
	if digest, err := fsx.Digest(l.staged); err == nil {
		s.pushed[l.remote] = digest
	}
	if _, tracked := s.synced[l.remote]; tracked {
		if key, ok := fileKey(l.host); ok {
			s.synced[l.remote] = key
		}
	}
}

// repositoryParts returns remote paths to skip because they are git metadata (gitDirName) inside staged directories that, combined with
// existing host entries, would form a git repository (repositoryShaped). Skipping them prevents git from executing repo-configured hooks
// or monitors while allowing non-git files in those directories to sync normally.
//
// Because sandboxes may be case-sensitive while the host volume may be case-insensitive, staged folders that collide under case folding
// are evaluated together so split git metadata (for example HEAD in one folder and objects/refs in another) cannot merge on the host.
func repositoryParts(tree string, mapping []SyncFile, uploadOnly map[string]bool) map[string]bool {
	folders := map[string]string{}
	for _, f := range mapping {
		if _, seen := folders[path.Dir(f.Remote)]; !f.DirOnly && f.Remote != "" && !seen {
			folders[path.Dir(f.Remote)] = filepath.Dir(f.Host)
		}
	}
	// landed aggregates staged entries targeting the same case-folded host directory: folded entry names, distinct host paths,
	// and candidate git metadata remote paths.
	type landed struct {
		names map[string]bool
		hosts []string
		parts []string
	}
	groups := map[string]*landed{}
	filepath.WalkDir(tree, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return nil
		}
		rel, err := filepath.Rel(tree, p)
		if err != nil {
			return nil
		}
		remote := path.Clean("/" + filepath.ToSlash(rel))
		var parts []string
		for _, entry := range entries {
			if gitDirName(fsx.FoldAll(entry.Name())) {
				parts = append(parts, path.Join(remote, entry.Name()))
			}
		}
		if len(parts) == 0 {
			return nil
		}
		host := folders[remote]
		if host == "" {
			if inferred, _ := inferHostDir(path.Join(remote, "file"), mapping, uploadOnly); inferred != "" {
				host = filepath.Dir(inferred)
			}
		}
		// Staged folders without a mapped host directory are evaluated independently, and their files are skipped during planning anyway.
		key := remote
		if host != "" {
			key = fsx.FoldAll(host)
		}
		group := groups[key]
		if group == nil {
			group = &landed{names: map[string]bool{}}
			groups[key] = group
		}
		if host != "" && !slices.Contains(group.hosts, host) {
			group.hosts = append(group.hosts, host)
		}
		for _, entry := range entries {
			group.names[fsx.FoldAll(entry.Name())] = true
		}
		group.parts = append(group.parts, parts...)
		return nil
	})
	out := map[string]bool{}
	for _, group := range groups {
		for _, host := range group.hosts {
			held, err := os.ReadDir(host)
			if err != nil {
				continue
			}
			for _, entry := range held {
				group.names[fsx.FoldAll(entry.Name())] = true
			}
		}
		if repositoryShaped(group.names) {
			for _, part := range group.parts {
				out[part] = true
			}
		}
	}
	return out
}

// inRepository reports whether remote matches or lies beneath any path excluded by repositoryParts.
func inRepository(remote string, parts map[string]bool) bool {
	for at := remote; at != "/" && at != "."; at = path.Dir(at) {
		if parts[at] {
			return true
		}
	}
	return false
}

// inferHostDir maps a new remote file into a host folder that accepts new files, returning both the target path and its containing root.
// Paths containing excluded names are rejected: activated VCS, editor, and shell-hook names everywhere, plus excluded skill subdirectories
// (like node_modules) outside cache directories. Bare repository metadata (HEAD, objects, refs) is filtered separately by repositoryParts.
func inferHostDir(remote string, mapping []SyncFile, uploadOnly map[string]bool) (string, string) {
	for _, f := range mapping {
		if !f.AllowNewInDir || f.UploadOnly || uploadOnly[onlyKey(f.Host)] {
			continue
		}
		dir := strings.TrimRight(cmp.Or(f.RemoteDir, path.Dir(f.Remote)), "/")
		if dir == "" || !strings.HasPrefix(remote, dir+"/") {
			continue
		}
		rel := remote[len(dir)+1:]
		clean := path.Clean(rel)
		if rel == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
			continue
		}
		if slices.ContainsFunc(strings.Split(clean, "/"), func(part string) bool { return skipped(part, f.Cache) }) {
			continue
		}
		hostDir := cmp.Or(f.HostDir, filepath.Dir(f.Host))
		return filepath.Join(hostDir, filepath.FromSlash(clean)), hostDir
	}
	return "", ""
}

// onlyKey returns the form a host path takes in the upload-only set: home expanded, links resolved, and case folded on every platform,
// because a case-insensitive volume can hold the profile on any of them.
func onlyKey(host string) string { return fsx.FoldAll(fsx.Written(host)) }

// lockedSpots pre-resolves every Locked entry in mapping so lockedHost can quickly check planned writes.
func lockedSpots(mapping []SyncFile) []fsx.Spot {
	var out []fsx.Spot
	for _, f := range mapping {
		if f.Locked {
			out = append(out, fsx.Place(f.Host))
		}
	}
	return out
}

// lockedHost reports whether host lies at or inside one of the placed Locked rules in any form that reaches it: as written or through a
// link, in another case, or through a folder that is the same folder by identity, as on a case-insensitive volume or through a bind mount.
func lockedHost(host string, locked []fsx.Spot) bool {
	return slices.ContainsFunc(locked, fsx.Place(host).In)
}

// landedMode computes destination permissions for a synced file: new files inherit staged permissions, while existing host files keep
// their current permissions plus executable bits from the staged file wherever read permission is already granted.
func landedMode(staged fs.FileMode, existing fs.FileInfo) fs.FileMode {
	if existing == nil {
		return staged.Perm()
	}
	mode := existing.Mode().Perm()
	return mode | staged.Perm()&0o111&(mode>>2)
}

// refusedFile reports a permanent host path rejection during sync-back (escaping its root, traversing a symlink or non-directory, or
// colliding with a non-regular file). remote is the sandbox path and reason describes the rejection.
type refusedFile struct {
	remote, reason string
}

func (r refusedFile) Error() string {
	return "sync_back: refused " + r.remote + ": " + r.reason
}

// validateSyncedTarget checks that host stays within allowedDir with no symlink or non-directory ancestors and
// that any existing target is a regular non-symlink file. When createParents is true, missing directories are created.
func validateSyncedTarget(host, allowedDir string, createParents bool) (resolvedParent, target string, existing fs.FileInfo, err error) {
	absAllowed, err := filepath.Abs(allowedDir)
	if err != nil {
		return "", "", nil, err
	}
	absHost, err := filepath.Abs(host)
	if err != nil {
		return "", "", nil, err
	}
	if !fsx.Within(absHost, absAllowed) {
		return "", "", nil, refusedFile{reason: fmt.Sprintf("host target %q is outside allowed directory %q", host, allowedDir)}
	}
	if st, err := os.Lstat(absAllowed); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
			return "", "", nil, refusedFile{reason: fmt.Sprintf("root %q is a symlink or not a directory", absAllowed)}
		}
	} else if os.IsNotExist(err) {
		if !createParents {
			return "", "", nil, nil
		}
		if err := os.MkdirAll(absAllowed, 0o700); err != nil {
			return "", "", nil, err
		}
	} else {
		return "", "", nil, err
	}
	relParent, err := filepath.Rel(absAllowed, filepath.Dir(absHost))
	if err != nil {
		return "", "", nil, err
	}
	cur := absAllowed
	if relParent != "." {
		for _, part := range strings.Split(relParent, string(filepath.Separator)) {
			if part == "" || part == "." {
				continue
			}
			if part == ".." {
				return "", "", nil, refusedFile{reason: fmt.Sprintf("%q contains a path traversal segment", host)}
			}
			cur = filepath.Join(cur, part)
			st, err := os.Lstat(cur)
			switch {
			case err == nil && (st.Mode()&os.ModeSymlink != 0 || !st.IsDir()):
				return "", "", nil, refusedFile{reason: fmt.Sprintf("ancestor %q is a symlink or not a directory", cur)}
			case os.IsNotExist(err):
				if !createParents {
					return "", "", nil, nil
				}
				if err := os.Mkdir(cur, 0o700); err != nil && !os.IsExist(err) {
					return "", "", nil, err
				}
				switch st, err := os.Lstat(cur); {
				case err != nil:
					return "", "", nil, err
				case st.Mode()&os.ModeSymlink != 0 || !st.IsDir():
					return "", "", nil, refusedFile{reason: fmt.Sprintf("ancestor %q is not a regular directory", cur)}
				}
			case err != nil:
				return "", "", nil, err
			}
		}
	}
	resolvedAllowed := fsx.Resolved(absAllowed)
	resolvedParent = fsx.Resolved(cur)
	if resolvedAllowed == "" || resolvedParent == "" || !fsx.Within(resolvedParent, resolvedAllowed) {
		return "", "", nil, refusedFile{reason: fmt.Sprintf("resolved parent %q escapes allowed directory %q", resolvedParent, resolvedAllowed)}
	}
	target = filepath.Join(resolvedParent, filepath.Base(absHost))
	if !fsx.Within(target, resolvedAllowed) {
		return "", "", nil, refusedFile{reason: fmt.Sprintf("resolved target %q escapes allowed directory %q", target, resolvedAllowed)}
	}
	if st, err := os.Lstat(target); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return "", "", nil, refusedFile{reason: fmt.Sprintf("target %q is not a regular file", target)}
		}
		existing = st
	} else if !os.IsNotExist(err) {
		return "", "", nil, err
	}
	return resolvedParent, target, existing, nil
}

// writeSyncedFile atomically writes staged into host after verifying no symlink traversal escapes allowedDir.
// Permissions follow landedMode and mtime comes from the staged archive file. Path rejections return refusedFile.
func writeSyncedFile(staged, host, allowedDir string) error {
	resolvedParent, target, _, err := validateSyncedTarget(host, allowedDir, true)
	if err != nil {
		return err
	}
	src, err := os.Open(staged)
	if err != nil {
		return err
	}
	defer src.Close()
	from, err := src.Stat()
	switch {
	case err != nil:
		return err
	case !from.Mode().IsRegular():
		return refusedFile{reason: fmt.Sprintf("staged source %q is not a regular file", staged)}
	}
	tmp, err := os.CreateTemp(resolvedParent, ".icebath-sync-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpName)
		}
	}()
	// Writes the temp file with 0600 permissions and applies final permissions after writing finishes.
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	var existing fs.FileInfo
	if st, err := os.Lstat(target); err == nil {
		if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
			return refusedFile{reason: fmt.Sprintf("target %q is not a regular file", target)}
		}
		existing = st
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Chmod(tmpName, landedMode(from.Mode(), existing)); err != nil {
		return err
	}
	// The sandbox's time for the file, so the next push sees a file it already gave the sandbox in this state.
	if !from.ModTime().IsZero() {
		_ = os.Chtimes(tmpName, time.Now(), from.ModTime())
	}
	// A program that has the file open for a moment is waited for here, where one file is at stake and nothing is downloaded again.
	if err := fsx.Retry(func() error { return os.Rename(tmpName, target) }); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// TarFile writes host to tw under name, preserving mode and modification time.
func TarFile(tw *tar.Writer, host, name string) error {
	st, err := os.Stat(host)
	if err != nil {
		return err
	}
	header, err := tar.FileInfoHeader(st, "")
	if err != nil {
		return err
	}
	header.Name = name
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	f, err := os.Open(host)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(tw, f)
	return err
}
