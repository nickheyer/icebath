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

// Copies of a config file kept for each reason it is copied, the newest first
const BackupKeep = 5

// Reasons a config file is copied
const (
	// Read and parsed, the copy a broken file falls back to
	Good = "good"
	// Found broken, kept for the user to compare with their fix
	Corrupt = "corrupt"
)

// Folder of the dated copies of a config file, beside it
func BackupsDir(path string) string {
	return filepath.Join(filepath.Dir(path), "backups", "config")
}

// Copies of a config file kept, the newest first, of one reason when given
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

// Copies a config file into its backups for the reason, 0600 as the credentials it may hold call for, keeping the newest keep of that
// reason: the copy, or empty when there was nothing to copy or the newest copy already holds the same bytes. A copy that fails is told and
// skipped, never failing what the file was read or written for. A refusal in a folder another account owns, such as that of a profile
// that runs as its own system account, is told only where the log is detailed: that account keeps the folder, so every read of a new
// version of the file would be refused alike
func Backup(path, reason string, keep int) string {
	return backup(path, reason, keep, false)
}

// Copies a config file as Backup does. While something other than icebath decides the modes of the files (kept), such as a package manager
// whose group shares the install, the copy has the mode the file has, so every account that reads the file reads its copies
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
			log.Debug().Msgf("Could not back up %s (%s), since another account owns its folder: %v", path, reason, err)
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

// Document and settings of the newest good copy of a config file, every name as the copy spells it. nil when there is none, or when it
// no longer reads or parses, which is told: an older copy is never tried, as it holds settings the user no longer had when the file broke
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
