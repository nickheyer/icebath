package board

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"modernc.org/sqlite"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Repair reports the outcome of a database check or repair (ok, mendable, repaired, corrupt, or missing).
type Repair struct {
	Status, File, Backup string
	Messages, After      []string
	Reindexed            []string
}

// Maximum corrupt database backups retained per board.
const keptAside = 10

// Patterns matching PRAGMA integrity_check index errors repairable via REINDEX, compiled on first use.
var repairable = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{regexp.MustCompile(`^wrong # of entries in index (.+)$`), regexp.MustCompile(`^row \d+ missing from index (.+)$`)}
})

// Repair backs up the board database and repairs index-only corruption using REINDEX.
func (b *Boards) Repair(ctx context.Context, slug string) (Repair, error) {
	return b.inspectFile(ctx, slug, true)
}

// Check runs a read-only integrity check on the board database without modifying it.
func (b *Boards) Check(ctx context.Context, slug string) (Repair, error) {
	return b.inspectFile(ctx, slug, false)
}

// inspectFile checks database integrity and, when mending is true, backs up and reindexes repairable index corruption.
func (b *Boards) inspectFile(ctx context.Context, slug string, mending bool) (Repair, error) {
	slug, err := b.pick(slug)
	if err != nil {
		return Repair{}, err
	}
	// Serialize against Store opens during inspection.
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.live(slug) {
		return Repair{}, ErrNoBoard
	}
	out := Repair{File: filepath.Join(b.Folder(slug), "kanban.db")}
	// Clear cached refusal so the next open re-evaluates the file.
	delete(b.refused, out.File)
	if info, err := os.Stat(out.File); err != nil || info.Size() == 0 {
		out.Status = "missing"
		return out, nil
	}
	// Use the open Store only if it still points to the current file on disk.
	if s, open := b.stores[slug]; open && s.unchanged() {
		return s.repair(ctx, out, mending)
	}
	err = sqlitex.FirstOpen(out.File, 5*time.Second, func(bool) error {
		uri, err := b.source(out.File)
		if err != nil {
			return err
		}
		probe, err := sql.Open("sqlite", uri)
		if err != nil {
			return err
		}
		messages, ok, err := integrity(ctx, probe)
		probe.Close()
		if err != nil {
			if !broken(err) {
				return err
			}
			out.Status, out.Messages = "corrupt", []string{"SQLite cannot read the file: " + said(err)}
			if mending {
				out.Backup = keepAside(out.File)
			}
			return nil
		}
		out.Messages = messages
		if ok {
			out.Status = "ok"
			return nil
		}
		out.Reindexed = indexOnly(messages)
		switch {
		case !mending && len(out.Reindexed) == 0:
			out.Status = "corrupt"
			return nil
		case !mending:
			out.Status = "mendable"
			return nil
		}
		// Copy while no SQLite connection is open in this process to avoid releasing POSIX locks.
		out.Backup = keepAside(out.File)
		if len(out.Reindexed) == 0 {
			out.Status = "corrupt"
			return nil
		}
		probe, err = sql.Open("sqlite", uri)
		if err != nil {
			return err
		}
		defer probe.Close()
		return mend(ctx, probe, &out)
	})
	if err != nil {
		return Repair{}, plainly(slug, out.File, err)
	}
	if mending {
		log.Info().Str("board", slug).Str("status", out.Status).Str("backup", out.Backup).Strs("reindexed", out.Reindexed).
			Msg("Checked board database")
	}
	return out, nil
}

// repair checks an open Store using its own connections and backs up via VACUUM INTO before reindexing.
func (s *Store) repair(ctx context.Context, out Repair, mending bool) (Repair, error) {
	err := s.read(ctx, func(q sqlitex.Querier) error {
		messages, ok, err := integrity(ctx, q)
		if err != nil {
			if !broken(err) {
				return err
			}
			// VACUUM INTO fails on unreadable files, and raw byte copies would drop active POSIX locks.
			out.Status, out.Messages = "corrupt", []string{"SQLite cannot read the file: " + said(err)}
			return nil
		}
		out.Messages = messages
		if ok {
			out.Status = "ok"
			return nil
		}
		if !mending {
			out.Status = "corrupt"
			if out.Reindexed = indexOnly(messages); len(out.Reindexed) > 0 {
				out.Status = "mendable"
			}
			return nil
		}
		backup := fmt.Sprintf("%s.corrupt.%s.bak", out.File, time.Now().Format("20060102-150405"))
		if _, err := q.ExecContext(ctx, `VACUUM INTO ?`, backup); err != nil {
			log.Warn().Str("board", s.slug).Err(err).Msg("Failed to back up corrupt board database")
		} else {
			out.Backup = backup
			pruneAside(out.File, backup)
		}
		if out.Reindexed = indexOnly(messages); len(out.Reindexed) == 0 {
			out.Status = "corrupt"
			return nil
		}
		return mend(ctx, q, &out)
	})
	if err != nil {
		return Repair{}, err
	}
	if mending {
		log.Info().Str("board", s.slug).Str("status", out.Status).Str("backup", out.Backup).Strs("reindexed", out.Reindexed).
			Msg("Checked board database")
	}
	return out, nil
}

// mend runs REINDEX on the corrupt indexes and updates out with post-repair integrity status.
func mend(ctx context.Context, q sqlitex.Querier, out *Repair) error {
	after, ok, err := reindex(ctx, q, out.Reindexed)
	switch {
	case err != nil && contended(err):
		return err
	case err != nil:
		out.Status, out.After = "corrupt", []string{"REINDEX failed: " + said(err)}
	case ok:
		out.Status, out.After = "repaired", after
	default:
		out.Status, out.After = "corrupt", after
	}
	return nil
}

// integrity runs PRAGMA integrity_check and returns the raw messages and whether the check passed.
func integrity(ctx context.Context, q sqlitex.Querier) ([]string, bool, error) {
	rows, err := q.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var messages []string
	for rows.Next() {
		var message sql.NullString
		if err := rows.Scan(&message); err != nil {
			return nil, false, err
		}
		if message.Valid {
			messages = append(messages, message.String)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return messages, len(messages) == 1 && strings.EqualFold(strings.TrimSpace(messages[0]), "ok"), nil
}

// indexOnly extracts unique index names if all integrity errors are repairable by REINDEX, or nil otherwise.
func indexOnly(messages []string) []string {
	var names []string
	patterns := repairable()
	for _, message := range messages {
		message = strings.TrimSpace(message)
		if message == "" {
			continue
		}
		name := ""
		for _, pattern := range patterns {
			if found := pattern.FindStringSubmatch(message); found != nil {
				name = strings.TrimSpace(found[1])
				break
			}
		}
		if name == "" {
			return nil
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// reindex rebuilds the named indexes, falling back to full REINDEX if needed, and re-checks integrity.
func reindex(ctx context.Context, q sqlitex.Querier, names []string) ([]string, bool, error) {
	whole := false
	for _, name := range names {
		if _, err := q.ExecContext(ctx, "REINDEX "+sqlitex.Quote(name)); err != nil {
			if contended(err) {
				return nil, false, err
			}
			whole = true
			break
		}
	}
	if !whole {
		after, ok, err := integrity(ctx, q)
		if err != nil || ok {
			return after, ok, err
		}
	}
	if _, err := q.ExecContext(ctx, "REINDEX"); err != nil {
		return nil, false, err
	}
	return integrity(ctx, q)
}

// broken reports whether err is SQLITE_CORRUPT (11) or SQLITE_NOTADB (26).
func broken(err error) bool {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return false
	}
	code := problem.Code() & 0xff
	return code == 11 || code == 26
}

// keepAside atomically copies a corrupt database and its WAL/SHM files to a content-hashed backup.
func keepAside(path string) string {
	digest, err := fsx.Digest(path)
	if err != nil {
		log.Warn().Str("path", path).Err(err).Msg("Failed to digest corrupt board database for backup")
		return ""
	}
	backup := path + ".corrupt." + digest[:16] + ".bak"
	if !fsx.Lexists(backup) {
		if err := copyAside(path, backup); err != nil {
			log.Warn().Str("path", path).Err(err).Msg("Failed to back up corrupt board database")
			return ""
		}
	}
	for _, journal := range []string{"-wal", "-shm"} {
		if fsx.IsFile(path+journal) && !fsx.Lexists(backup+journal) {
			if err := copyAside(path+journal, backup+journal); err != nil {
				log.Warn().Str("path", path+journal).Err(err).Msg("Failed to back up corrupt board journal")
			}
		}
	}
	pruneAside(path, backup)
	return backup
}

// copyAside writes a backup via a temporary file and atomic rename.
func copyAside(from, to string) error {
	part := to + ".part"
	if err := fsx.Copy(from, part); err != nil {
		os.Remove(part)
		return err
	}
	if err := os.Rename(part, to); err != nil {
		os.Remove(part)
		return err
	}
	return nil
}

// pruneAside deletes the oldest corrupt backups beyond keptAside, excluding keep.
func pruneAside(path, keep string) {
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return
	}
	type copied struct {
		path string
		at   time.Time
	}
	var found []copied
	prefix := filepath.Base(path) + ".corrupt."
	for _, entry := range entries {
		name := entry.Name()
		full := filepath.Join(filepath.Dir(path), name)
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".bak") || full == keep {
			continue
		}
		if info, err := entry.Info(); err == nil && info.Mode().IsRegular() {
			found = append(found, copied{path: full, at: info.ModTime()})
		}
	}
	slices.SortFunc(found, func(x, y copied) int { return cmp.Or(y.at.Compare(x.at), strings.Compare(y.path, x.path)) })
	for _, old := range found[min(len(found), keptAside-1):] {
		for _, file := range []string{old.path, old.path + "-wal", old.path + "-shm"} {
			os.Remove(file)
		}
	}
}
