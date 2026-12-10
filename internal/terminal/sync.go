package terminal

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
}

// Transport defines file transfer callbacks for a remote backend.
type Transport struct {
	Upload func(host, remote string) error
	Delete func(remotes []string) error
	// Optional batch upload; falls back to single-file Upload when nil.
	BulkUpload func(files []SyncFile) error
	// Writes a tar archive of remote files to path; nil disables sync-back.
	BulkDownload func(tar string) error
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
		s.uploadOnly[fsx.Written(mount.Host)] = true
	}
	for _, f := range current {
		if f.UploadOnly {
			s.uploadOnly[fsx.Written(f.Host)] = true
		}
	}
	previousSynced, previousPushed := maps.Clone(s.synced), maps.Clone(s.pushed)
	if err := s.sync(current); err != nil {
		s.synced, s.pushed = previousSynced, previousPushed
		log.Warn().Err(err).Msg("file_sync: sync failed, rolled back state")
	}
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
		present[f.Remote] = true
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
		if dir := path.Dir(f.Remote); !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	slices.Sort(dirs)
	return dirs
}

// SyncBack downloads remote changes, extracts them, and copies modified files back to the host under a profile lock.
func (s *FileSync) SyncBack() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.transport.BulkDownload == nil {
		return
	}
	if len(s.pushed) == 0 && len(s.synced) == 0 {
		log.Debug().Msg("sync_back: no prior push state, skipping")
		return
	}
	lock := filepath.Join(s.config.ProfileDir(s.config.Profile()), ".sync.lock")
	os.MkdirAll(filepath.Dir(lock), 0o755)
	var last error
	for attempt := range syncBackAttempts {
		if last = s.syncBackOnce(lock); last == nil {
			return
		}
		if attempt < syncBackAttempts-1 {
			log.Warn().Int("attempt", attempt+1).Err(last).Dur("delay", syncBackBackoff[attempt]).Msg("sync_back: attempt failed, retrying")
			time.Sleep(syncBackBackoff[attempt])
		}
	}
	log.Warn().Int("attempts", syncBackAttempts).Err(last).Msg("sync_back: all attempts failed")
}

func (s *FileSync) syncBackOnce(lock string) error {
	unlock, err := fsx.Lock(context.Background(), lock, 24*time.Hour)
	if err != nil {
		return err
	}
	defer unlock()
	mapping := s.files()
	removeStaleSyncTemp()
	archive, err := os.CreateTemp("", fmt.Sprintf("%s%d-*.tar", syncBackPrefix, os.Getpid()))
	if err != nil {
		return err
	}
	archive.Close()
	defer os.Remove(archive.Name())
	if err := s.transport.BulkDownload(archive.Name()); err != nil {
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
	// Extract into a subdirectory inside the 0700 staging dir because packages.Extract resets permissions on the target directory.
	tree := filepath.Join(staging, "tree")
	if err := packages.Extract(archive.Name(), tree); err != nil {
		return err
	}
	uploadOnly := maps.Clone(s.uploadOnly)
	for _, mount := range CredentialFiles(s.config) {
		uploadOnly[fsx.Written(mount.Host)] = true
	}
	for _, f := range mapping {
		if f.UploadOnly {
			uploadOnly[fsx.Written(f.Host)] = true
		}
	}
	applied := 0
	err = filepath.WalkDir(tree, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(tree, p)
		if err != nil {
			return err
		}
		n, err := s.apply(p, "/"+filepath.ToSlash(rel), mapping, uploadOnly)
		applied += n
		return err
	})
	if err != nil {
		return err
	}
	if applied > 0 {
		log.Info().Int("count", applied).Msg("sync_back: applied changed files")
	}
	return nil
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

// apply copies a single modified remote file back to its host path, returning 1 if updated.
func (s *FileSync) apply(staged, remote string, mapping []SyncFile, uploadOnly map[string]bool) (int, error) {
	pushed, hasPushed := s.pushed[remote]
	if hasPushed {
		digest, err := fsx.Digest(staged)
		if err != nil {
			return 0, err
		}
		if digest == pushed {
			return 0, nil
		}
	}
	host := ""
	for _, f := range mapping {
		if f.Remote == remote {
			host = f.Host
		}
	}
	if host == "" {
		host = inferHost(remote, mapping, uploadOnly)
	}
	if host == "" {
		log.Debug().Str("remote", remote).Msg("sync_back: skipping remote file with no host mapping")
		return 0, nil
	}
	if uploadOnly[fsx.Written(host)] {
		log.Debug().Str("remote", remote).Msg("sync_back: skipping upload-only credential file")
		return 0, nil
	}
	if hasPushed {
		if digest, err := fsx.Digest(host); err == nil && digest != pushed {
			log.Warn().Str("remote", remote).
				Msg("sync_back: conflict, host modified since push and remote also changed, applying the remote version")
		}
	}
	if err := os.MkdirAll(filepath.Dir(host), 0o755); err != nil {
		return 0, err
	}
	if err := fsx.Copy(staged, host); err != nil {
		return 0, err
	}
	return 1, nil
}

// inferHost maps a new remote file to a host path alongside a sibling file in the same remote directory.
func inferHost(remote string, mapping []SyncFile, uploadOnly map[string]bool) string {
	for _, f := range mapping {
		if uploadOnly[fsx.Written(f.Host)] {
			continue
		}
		if dir := path.Dir(f.Remote); strings.HasPrefix(remote, dir+"/") {
			return filepath.Join(filepath.Dir(f.Host), filepath.FromSlash(remote[len(dir)+1:]))
		}
	}
	return ""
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
