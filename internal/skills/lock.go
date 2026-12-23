package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Lock represents the hub installation manifest stored in .hub/lock.json.
type Lock struct {
	Version int `json:"version"`
	// Installed maps installed skill names to their metadata.
	Installed map[string]*Installed `json:"installed"`
}

// Installed describes a single hub-installed skill entry.
type Installed struct {
	// Source registry name, such as "official".
	Source string `json:"source"`
	// Hub identifier, such as "official/devops/docker".
	Identifier string `json:"identifier"`
	// Trust tier: builtin, trusted, or community.
	Trust string `json:"trust_level"`
	// Pre-install security scan verdict.
	Verdict string `json:"scan_verdict"`
	// SHA-256 content hash of the installed directory.
	ContentHash string `json:"content_hash"`
	// Slash-separated install directory relative to the skills directory.
	InstallPath string         `json:"install_path"`
	Files       []string       `json:"files"`
	Metadata    map[string]any `json:"metadata"`
	InstalledAt string         `json:"installed_at"`
	UpdatedAt   string         `json:"updated_at"`

	// Pre-install scan provenance JSON (bundle hash, scanner version, verdict, findings).
	ScanProvenance json.RawMessage `json:"scan_provenance,omitempty"`
}

func lockPath(skillsDir string) string {
	return filepath.Join(skillsDir, hubFolder, "lock.json")
}

// ReadLock reads .hub/lock.json under skillsDir, returning an empty Lock if absent.
func ReadLock(skillsDir string) (*Lock, error) {
	lock := &Lock{Version: 1, Installed: map[string]*Installed{}}
	data, err := os.ReadFile(lockPath(skillsDir))
	if errors.Is(err, fs.ErrNotExist) {
		return lock, nil
	}
	if err != nil {
		return nil, err
	}
	data = []byte(strings.TrimPrefix(string(data), "\uFEFF"))
	if err := json.Unmarshal(data, lock); err != nil {
		return nil, fmt.Errorf("cannot read skills hub lock %s: %w", lockPath(skillsDir), err)
	}
	if lock.Installed == nil {
		lock.Installed = map[string]*Installed{}
	}
	return lock, nil
}

// WriteLock atomically writes the hub lock file under skillsDir.
func WriteLock(skillsDir string, lock *Lock) error {
	data, err := json.MarshalIndent(lock, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Replace(lockPath(skillsDir), append(data, '\n'), 0o644)
}

// hubNames returns all installed skill names and declared names under .hub/lock.json.
func (s *Scope) hubNames() map[string]bool {
	out := map[string]bool{}
	lock, err := ReadLock(s.Dir())
	if err != nil {
		return out
	}
	root := fsx.Resolved(s.Dir())
	for name, entry := range lock.Installed {
		out[name] = true
		if entry == nil || strings.TrimSpace(entry.InstallPath) == "" {
			continue
		}
		dir := entry.InstallPath
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(s.Dir(), filepath.FromSlash(dir))
		}
		if dir = fsx.Resolved(dir); fsx.Within(dir, root) && fsx.Exists(filepath.Join(dir, "SKILL.md")) {
			out[readName(filepath.Join(dir, "SKILL.md"), filepath.Base(dir))] = true
		}
	}
	return out
}

// HubInstalled reports whether name was installed from the skills hub.
func (s *Scope) HubInstalled(name string) bool {
	return s.hubNames()[name]
}

// ContentHash returns a truncated SHA-256 digest of all files and relative paths in dir.
func ContentHash(dir string) string {
	h := sha256.New()
	if !fsx.IsDir(dir) {
		data, err := os.ReadFile(dir)
		if err != nil {
			return "sha256:"
		}
		h.Write(data)
	} else {
		for _, rel := range files(dir) {
			data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
			if err != nil {
				return "sha256:"
			}
			h.Write([]byte(rel))
			h.Write([]byte{0})
			h.Write(data)
		}
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))[:16]
}

// files returns sorted slash-separated relative file paths under dir.
func files(dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if rel, err := filepath.Rel(dir, p); err == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// now returns the current UTC timestamp formatted for hub lock records.
func now() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000+00:00")
}
