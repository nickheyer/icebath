package config

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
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
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	made, _ := backup(path, reason, keep, data, nil)
	return made
}

// backup saves data, the bytes read from path, as a new backup for reason unless the newest backup for reason already holds them, and
// retains up to keep copies. It returns the new copy as made, or the newest copy as had when that one already holds data, and leaves
// both empty when data is empty or the copy fails. Errors are logged and ignored. kept is asked only when a copy is written: true gives
// the copy the permissions of path, and false or a nil kept gives it 0600.
func backup(path, reason string, keep int, data []byte, kept func() bool) (made, had string) {
	if len(data) == 0 {
		return "", ""
	}
	fail := func(err error) (string, string) {
		if errors.Is(err, fs.ErrPermission) && foreign(BackupsDir(path)) {
			log.Debug().Msgf("Skipping backup for %s (%s); directory is owned by another account: %v", path, reason, err)
			return "", ""
		}
		log.Warn().Msgf("Could not back up %s (%s): %v", path, reason, err)
		return "", ""
	}
	existing := Backups(path, reason)
	if len(existing) > 0 {
		same, err := alike(existing[0], data)
		if err != nil {
			return fail(err)
		}
		if same {
			return "", existing[0]
		}
	}
	dest := filepath.Join(BackupsDir(path), filepath.Base(path)+"."+reason+"."+time.Now().Format("20060102-150405"))
	if fsx.Lexists(dest) {
		return "", ""
	}
	perm := os.FileMode(0o600)
	if kept != nil && kept() {
		if info, err := os.Stat(path); err == nil {
			perm = info.Mode().Perm()
		}
	}
	if err := fsx.Write(dest, data, perm); err != nil {
		return fail(err)
	}
	for _, stale := range append([]string{dest}, existing...)[min(max(keep, 1), len(existing)+1):] {
		if err := os.Remove(stale); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fail(err)
		}
	}
	return dest, ""
}

// heldCopy returns the newest backup of path for reason when it holds exactly data, or "" when none does. It writes nothing.
func heldCopy(path, reason string, data []byte) string {
	existing := Backups(path, reason)
	if len(data) == 0 || len(existing) == 0 {
		return ""
	}
	if same, err := alike(existing[0], data); err == nil && same {
		return existing[0]
	}
	return ""
}

// alike reports whether the file at path holds exactly data. When the open file is a regular file of another size than data, the size
// answers and nothing is read.
func alike(path string, data []byte) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()
	if info, err := file.Stat(); err == nil && info.Mode().IsRegular() && info.Size() != int64(len(data)) {
		return false, nil
	}
	// Reading one byte past data finds a longer file without reading the rest of it.
	held := make([]byte, len(data)+1)
	n, err := io.ReadFull(file, held)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return false, err
	}
	return bytes.Equal(held[:n], data), nil
}

// newestGood parses and returns the first of copies, the Good backups of one config file listed newest first, or nil if copies is
// empty or its first file is unreadable.
func newestGood(copies []string) (*yaml.Node, map[string]any) {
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
