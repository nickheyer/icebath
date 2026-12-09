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
	"time"

	"github.com/rs/zerolog/log"
	"modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// How a repair went: ok, repaired, corrupt or missing. For a check, mendable in place of repaired, for damage a repair mends
type Repair struct {
	Status, File, Backup string
	Messages, After      []string
	Reindexed            []string
}

// Copies of damaged files of one board kept beside it at most
const keptAside = 10

// What the integrity check says of an index whose entries no longer match its table, which REINDEX makes again from the table
var repairable = []*regexp.Regexp{regexp.MustCompile(`^wrong # of entries in index (.+)$`),
	regexp.MustCompile(`^row \d+ missing from index (.+)$`)}

// Checks the file of the board whole, and mends damage to its indexes alone with REINDEX once a copy of it is kept aside
func (b *Boards) Repair(ctx context.Context, slug string) (Repair, error) {
	return b.inspectFile(ctx, slug, true)
}

// Checks the file of the board whole and changes nothing: ok, missing, corrupt, or mendable for damage a repair mends
func (b *Boards) Check(ctx context.Context, slug string) (Repair, error) {
	return b.inspectFile(ctx, slug, false)
}

// Checks the file of the board whole, and while mending mends damage to its indexes alone once a copy of it is kept aside
func (b *Boards) inspectFile(ctx context.Context, slug string, mending bool) (Repair, error) {
	slug, err := b.pick(slug)
	if err != nil {
		return Repair{}, err
	}
	// No store of the board opens while it is checked
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.live(slug) {
		return Repair{}, ErrNoBoard
	}
	out := Repair{File: filepath.Join(b.Folder(slug), "kanban.db")}
	// The next open checks the file again, whatever the repair finds
	delete(b.refused, out.File)
	if info, err := os.Stat(out.File); err != nil || info.Size() == 0 {
		out.Status = "missing"
		return out, nil
	}
	// A file replaced under an open store is held by none of its connections, which hold the one replaced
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
			out.Status, out.Messages = "corrupt", []string{"SQLite can't read the file: " + said(err)}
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
		// The copy is read with no connection of this process open on the file, whose locks closing the copy's handle would let go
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
			Msg("Checked a board's file")
	}
	return out, nil
}

// Repair of a board whose store is open in this process, through the store's own connections: the copy kept aside is written by SQLite
// with VACUUM INTO, since reading the file with a connection of this process open on it would let go of SQLite's locks
func (s *Store) repair(ctx context.Context, out Repair, mending bool) (Repair, error) {
	err := s.read(ctx, func(q sqlitex.Querier) error {
		messages, ok, err := integrity(ctx, q)
		if err != nil {
			if !broken(err) {
				return err
			}
			// A copy SQLite writes of a file it can't read whole fails too, and a byte copy would let go of the locks of this process
			out.Status, out.Messages = "corrupt", []string{"SQLite can't read the file: " + said(err)}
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
			log.Warn().Str("board", s.slug).Err(err).Msg("A copy of a damaged board's file could not be kept aside")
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
			Msg("Checked a board's file")
	}
	return out, nil
}

// Rebuilds the indexes the repair names and says how the file is after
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

// What PRAGMA integrity_check says of the file the querier reaches, one message a row, and whether it is clean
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

// Indexes the messages name, each once in the order they come, when every message is damage REINDEX mends. nil when one is not
func indexOnly(messages []string) []string {
	var names []string
	for _, message := range messages {
		message = strings.TrimSpace(message)
		if message == "" {
			continue
		}
		name := ""
		for _, pattern := range repairable {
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

// Rebuilds the indexes named, then every index when one of them can't be or the file is still not clean. What the check says after,
// and whether it is clean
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

// Whether SQLite turned the file down as no database or as damaged, rather than failing to reach it
func broken(err error) bool {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return false
	}
	code := problem.Code() & 0xff
	return code == 11 || code == 26
}

// Keeps a copy of the file and its journals beside it, named by the digest of its bytes so the same damage is kept once. The copy, empty
// when it could not be made. Called only while no connection of this process has the file open
func keepAside(path string) string {
	digest, err := fsx.Digest(path)
	if err != nil {
		log.Warn().Str("path", path).Err(err).Msg("A damaged board's file could not be read to keep a copy of it")
		return ""
	}
	backup := path + ".corrupt." + digest[:16] + ".bak"
	if !fsx.Lexists(backup) {
		if err := copyAside(path, backup); err != nil {
			log.Warn().Str("path", path).Err(err).Msg("A copy of a damaged board's file could not be kept aside")
			return ""
		}
	}
	for _, journal := range []string{"-wal", "-shm"} {
		if fsx.IsFile(path+journal) && !fsx.Lexists(backup+journal) {
			if err := copyAside(path+journal, backup+journal); err != nil {
				log.Warn().Str("path", path+journal).Err(err).Msg("A damaged board file's journal could not be backed up")
			}
		}
	}
	pruneAside(path, backup)
	return backup
}

// Copies the file under a name of its own first and renames it into place, so a copy cut short is never taken for the whole one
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

// Removes the oldest copies of damaged files kept beside the file past keptAside, and their journals, never the one just kept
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
