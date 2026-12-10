package config

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// BackupKeep is the maximum number of backups retained per reason, newest first.
const BackupKeep = 5

// Backup reasons.
const (
	// Good marks a valid config backup used as a fallback when the active file fails to parse.
	Good = "good"
	// Corrupt marks a broken config file saved for inspection.
	Corrupt = "corrupt"
)

// BackupsDir returns the directory for dated config backups alongside path.
func BackupsDir(path string) string {
	return filepath.Join(filepath.Dir(path), "backups", "config")
}

// Backups returns backup file paths for path, newest first, optionally filtered by reason.
func Backups(path, reason string) []string {
	dir := BackupsDir(path)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	prefix := filepath.Base(path) + "."
	if reason != "" {
		prefix += reason + "."
	}
	var out []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), prefix) {
			out = append(out, filepath.Join(dir, entry.Name()))
		}
	}
	slices.Sort(out)
	slices.Reverse(out)
	return out
}

// Backup copies path into its backups directory with 0600 permissions, retaining up to keep copies per reason.
// Returns the new backup path, or "" if the file is empty, unchanged, or fails to copy. Errors are logged and ignored.
func Backup(path, reason string, keep int) string {
	return backup(path, reason, keep, false)
}

// backup copies path into its backups directory, preserving the source file permissions when kept is true.
func backup(path, reason string, keep int, kept bool) string {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return ""
	}
	perm := os.FileMode(0o600)
	if kept {
		if info, err := os.Stat(path); err == nil {
			perm = info.Mode().Perm()
		}
	}
	fail := func(err error) string {
		if errors.Is(err, fs.ErrPermission) && foreign(BackupsDir(path)) {
			log.Debug().Msgf("Skipping backup for %s (%s); directory is owned by another account: %v", path, reason, err)
			return ""
		}
		log.Warn().Msgf("Could not back up %s (%s): %v", path, reason, err)
		return ""
	}
	existing := Backups(path, reason)
	if len(existing) > 0 {
		newest, err := os.ReadFile(existing[0])
		if err != nil {
			return fail(err)
		}
		if bytes.Equal(newest, data) {
			return ""
		}
	}
	dest := filepath.Join(BackupsDir(path), filepath.Base(path)+"."+reason+"."+time.Now().Format("20060102-150405"))
	if fsx.Lexists(dest) {
		return ""
	}
	if err := fsx.Write(dest, data, perm); err != nil {
		return fail(err)
	}
	for _, stale := range append([]string{dest}, existing...)[min(max(keep, 1), len(existing)+1):] {
		if err := os.Remove(stale); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(err)
		}
	}
	return dest
}

// newestGood parses and returns the latest Good backup for path, or nil if missing or unreadable.
func newestGood(path string) (*yaml.Node, map[string]any) {
	copies := Backups(path, Good)
	if len(copies) == 0 {
		return nil, nil
	}
	data, err := os.ReadFile(copies[0])
	var doc *yaml.Node
	var tree map[string]any
	if err == nil {
		doc, tree, err = parse(data)
	}
	if err != nil {
		log.Warn().Msgf("Last-known-good backup %s is unreadable: %s", copies[0], details(err))
		return nil, nil
	}
	return doc, tree
}
