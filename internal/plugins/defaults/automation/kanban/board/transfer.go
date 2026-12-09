package board

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Format an export of a board is written in, and the newest version of it this icebath reads
const (
	archiveFormat  = "icebath-kanban-board"
	archiveVersion = 1
)

// Tables an export counts the rows of
var counted = []string{"tasks", "task_links", "task_comments", "task_events", "task_runs", "task_attachments"}

// What manifest.json of an export says of it
type manifest struct {
	Format   string          `json:"format"`
	Version  int             `json:"format_version"`
	Board    string          `json:"board"`
	Name     string          `json:"board_name"`
	Exported int64           `json:"exported_at"`
	Icebath  string          `json:"icebath_version"`
	Includes map[string]bool `json:"includes"`
	Counts   map[string]int  `json:"counts"`
}

// What an export made
type Exported struct {
	Board, Archive string
	Size           int64
	Counts         map[string]int
}

// Writes the board as a .tar.gz of one folder: its file scrubbed of what belongs to this computer, its board.json, its attachments and
// its logs when asked
func (b *Boards) Export(ctx context.Context, slug, path string, attachments, logs bool) (Exported, error) {
	slug, err := b.pick(slug)
	if err != nil {
		return Exported{}, err
	}
	s, err := b.Open(slug)
	if err != nil {
		return Exported{}, err
	}
	board, err := b.Board(slug)
	if err != nil {
		return Exported{}, err
	}
	archive, err := archivePath(b.root(), slug, path)
	if err != nil {
		return Exported{}, err
	}
	staging, err := os.MkdirTemp("", "icebath-board-export-")
	if err != nil {
		return Exported{}, err
	}
	defer os.RemoveAll(staging)
	staged := filepath.Join(staging, slug)
	if err := os.MkdirAll(staged, 0o700); err != nil {
		return Exported{}, err
	}
	// A copy SQLite writes from one read of the board, so the export is of one moment of it while workers go on writing
	snapshot := filepath.Join(staged, "kanban.db")
	err = s.read(ctx, func(q sqlitex.Querier) error {
		_, err := q.ExecContext(ctx, `VACUUM INTO ?`, snapshot)
		return err
	})
	if err != nil {
		return Exported{}, err
	}
	counts, err := scrubCopy(ctx, snapshot)
	if err != nil {
		return Exported{}, err
	}
	// The repository of its worktrees and the project it is bound to are of this computer
	board.Workdir, board.Project, board.Archived = "", "", false
	if err := writeJSON(filepath.Join(staged, "board.json"), board); err != nil {
		return Exported{}, err
	}
	counts["attachment_files"], counts["log_files"] = 0, 0
	if attachments {
		if counts["attachment_files"], err = copyFolder(s.attachments(), filepath.Join(staged, "attachments")); err != nil {
			return Exported{}, err
		}
	}
	if logs {
		if counts["log_files"], err = copyFolder(s.logs(), filepath.Join(staged, "logs")); err != nil {
			return Exported{}, err
		}
	}
	held := manifest{Format: archiveFormat, Version: archiveVersion, Board: slug, Name: cmp.Or(board.Name, slug),
		Exported: time.Now().Unix(), Icebath: buildVersion(), Includes: map[string]bool{"attachments": attachments, "logs": logs},
		Counts: counts}
	if err := writeJSON(filepath.Join(staged, "manifest.json"), held); err != nil {
		return Exported{}, err
	}
	if err := packBoard(staging, slug, archive); err != nil {
		return Exported{}, err
	}
	info, err := os.Stat(archive)
	if err != nil {
		return Exported{}, err
	}
	log.Info().Str("board", slug).Str("archive", archive).Int64("bytes", info.Size()).Msg("Exported a board")
	return Exported{Board: slug, Archive: archive, Size: info.Size(), Counts: counts}, nil
}

// Where an export goes: the path given as a whole path ending .tar.gz, <slug>.tar.gz in it when it names a folder; else
// exports/<slug>-<time>.tar.gz in the folder of the boards
func archivePath(home, slug, text string) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return filepath.Join(home, "exports", slug+"-"+time.Now().Format("20060102-150405")+".tar.gz"), nil
	}
	path := filepath.Clean(fsx.ExpandHome(text))
	switch {
	case !filepath.IsAbs(path):
		return "", fmt.Errorf("The archive needs an absolute path such as ~/%s.tar.gz, and %s is not absolute.", slug, text)
	case fsx.IsDir(path):
		return filepath.Join(path, slug+".tar.gz"), nil
	}
	return strings.TrimSuffix(strings.TrimSuffix(path, ".tar.gz"), ".tgz") + ".tar.gz", nil
}

// Writes the value as 2-space JSON with a final newline
func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return fsx.Write(path, append(data, '\n'), 0o600)
}

// Takes out of the copy of a board at the path what belongs to this computer and counts its rows, leaving the copy one file. What is
// taken out is overwritten as it goes and the file is written again whole after, so none of it is left in the pages of the copy
func scrubCopy(ctx context.Context, path string) (map[string]int, error) {
	uri, err := sqlitex.URI(path, "_pragma=secure_delete(1)")
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=DELETE"); err != nil {
		return nil, err
	}
	begun, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer begun.Rollback()
	if err := scrubLocal(ctx, begun, time.Now()); err != nil {
		return nil, err
	}
	if err := begun.Commit(); err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, "VACUUM"); err != nil {
		return nil, err
	}
	return tableCounts(ctx, db)
}

// Takes out of a board what belongs to the computer it is on: the follows of its chats and sessions, claims, worker sessions, failure
// counts, the folders and branches its tasks work in and the projects they are linked to, as the tasks keep them and as the events of
// their making, their starts and their cleanups name them. Running tasks go back to the column they were claimed from and their runs end
// reclaimed
func scrubLocal(ctx context.Context, q sqlitex.Querier, now time.Time) error {
	for _, step := range []struct {
		statement string
		args      []any
	}{
		{`DELETE FROM subscriptions`, nil},
		{`UPDATE tasks SET status = COALESCE((SELECT r.lane FROM task_runs r WHERE r.id = tasks.current_run), ?) WHERE status = ?`,
			[]any{Ready, Running}},
		{`UPDATE tasks SET claim = '', current_run = NULL, heartbeat_at = NULL, session = '', failures = 0, last_failure = ''`, nil},
		{`UPDATE tasks SET project = '', workspace_path = '', branch = ''`, nil},
		{`UPDATE task_events SET payload = json_remove(payload, '$.project', '$.workspace_path', '$.branch') WHERE kind = ? AND ` +
			`json_valid(payload)`, []any{EventCreated}},
		{`UPDATE task_events SET payload = json_remove(payload, '$.workspace') WHERE kind = ? AND json_valid(payload)`, []any{EventSpawned}},
		{`UPDATE task_events SET payload = json_remove(payload, '$.path', '$.why') WHERE kind = ? AND json_valid(payload)`,
			[]any{EventCleanupShared}},
		{`UPDATE task_events SET payload = json_remove(payload, '$.workspace_path', '$.branch', '$.previous_path') WHERE kind = ? AND ` +
			`json_valid(payload)`, []any{EventRehomed}},
		{`UPDATE task_runs SET outcome = CASE WHEN outcome = '' THEN ? ELSE outcome END, ended_at = ? WHERE ended_at IS NULL`,
			[]any{OutcomeReclaimed, now.Unix()}},
		{`UPDATE task_runs SET claim = '', session = '', heartbeat_at = NULL`, nil},
	} {
		if _, err := q.ExecContext(ctx, step.statement, step.args...); err != nil {
			return err
		}
	}
	return nil
}

// Rows of each table an export counts, by the table
func tableCounts(ctx context.Context, q sqlitex.Querier) (map[string]int, error) {
	counts := map[string]int{}
	for _, table := range counted {
		var n int
		if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			return nil, err
		}
		counts[table] = n
	}
	return counts, nil
}

// Copies the regular files below a folder into another, made as needed, links and anything else left out. How many
func copyFolder(from, to string) (int, error) {
	copied := 0
	err := filepath.WalkDir(from, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			if at == from && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(from, at)
		if err != nil {
			return err
		}
		target := filepath.Join(to, rel)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		if err := fsx.Copy(at, target); err != nil {
			return err
		}
		copied++
		return nil
	})
	return copied, err
}

// Writes the folder of the slug in staging as a .tar.gz at the archive, whole or not at all
func packBoard(staging, slug, archive string) error {
	if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(archive), "."+filepath.Base(archive)+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	zw := gzip.NewWriter(out)
	tw := tar.NewWriter(zw)
	err = filepath.WalkDir(filepath.Join(staging, slug), func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil || !info.IsDir() && !info.Mode().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(staging, at)
		if err != nil {
			return err
		}
		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(rel)
		header.Uid, header.Gid, header.Uname, header.Gname = 0, 0, "", ""
		if info.IsDir() {
			header.Name += "/"
			return tw.WriteHeader(header)
		}
		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		in, err := os.Open(at)
		if err != nil {
			return err
		}
		defer in.Close()
		_, err = io.Copy(tw, in)
		return err
	})
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = zw.Close()
	}
	if err == nil {
		err = out.Sync()
	}
	if closed := out.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(out.Name(), 0o600); err != nil {
		return err
	}
	return os.Rename(out.Name(), archive)
}

// Version of this icebath as a user reads it
func buildVersion() string {
	return install.Running().Shown()
}

// What an import made
type Imported struct {
	Board, Asked, Name, Folder string
	Renamed                    bool
	Source                     map[string]string
	Counts                     map[string]int
	Restored, Parked           int
	Warnings                   []string
	Used                       bool
}

// Makes a board of an archive an export wrote, under the slug given, otherwise the one it was exported as, numbered when a board has it;
// the board in use too when asked
func (b *Boards) Import(ctx context.Context, path, slug string, use bool) (Imported, error) {
	archive := filepath.Clean(fsx.ExpandHome(strings.TrimSpace(path)))
	switch {
	case !filepath.IsAbs(archive):
		return Imported{}, fmt.Errorf("The archive needs an absolute path such as ~/board.tar.gz, and %s is not absolute.",
			strings.TrimSpace(path))
	case !fsx.IsFile(archive):
		return Imported{}, fmt.Errorf("There is no archive at %s.", archive)
	}
	// Unpacked beside the boards, so its parts move into place by a rename
	if err := os.MkdirAll(b.root(), 0o700); err != nil {
		return Imported{}, err
	}
	staging, err := os.MkdirTemp(b.root(), ".import-")
	if err != nil {
		return Imported{}, err
	}
	defer os.RemoveAll(staging)
	top, err := unpackBoard(archive, staging)
	if err != nil {
		return Imported{}, err
	}
	extracted := filepath.Join(staging, top)
	held, err := readManifest(extracted)
	if err != nil {
		return Imported{}, err
	}
	if err := vetCopy(ctx, filepath.Join(extracted, "kanban.db")); err != nil {
		return Imported{}, err
	}
	asked := strings.TrimSpace(slug)
	requested, err := Slug(cmp.Or(asked, held.Board, top))
	if err != nil {
		if asked != "" {
			return Imported{}, err
		}
		return Imported{}, fmt.Errorf("icebath can't determine the board's slug from the archive. Import it again with a slug: "+
			"/kanban boards import %s --as <slug>.", archive)
	}
	var exported Board
	if data, err := os.ReadFile(filepath.Join(extracted, "board.json")); err == nil {
		if err := json.Unmarshal([]byte(unmarked(data)), &exported); err != nil {
			exported = Board{}
		}
	}
	if err := os.MkdirAll(filepath.Join(b.root(), "boards"), 0o700); err != nil {
		return Imported{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	// The folder is made only where none is, so an import of another icebath that took the slug meanwhile moves this one to the next
	var target, folder string
	for {
		target = b.freeSlug(requested)
		folder = b.Folder(target)
		err := os.Mkdir(folder, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return Imported{}, err
		}
	}
	imported := false
	defer func() {
		if imported {
			return
		}
		if s, open := b.stores[target]; open {
			delete(b.stores, target)
			s.close()
		}
		os.RemoveAll(folder)
	}()
	for _, part := range []string{"kanban.db", "attachments", "logs"} {
		if err := os.Rename(filepath.Join(extracted, part), filepath.Join(folder, part)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Imported{}, err
		}
	}
	board := Board{Slug: target, Name: cmp.Or(strings.TrimSpace(exported.Name), strings.TrimSpace(held.Name), named(target)),
		Description: strings.TrimSpace(exported.Description), Icon: strings.TrimSpace(exported.Icon),
		Color: strings.TrimSpace(exported.Color), Created: exported.Created}
	if err := b.save(&board); err != nil {
		return Imported{}, err
	}
	s, err := b.opened(target)
	if err != nil {
		return Imported{}, err
	}
	restored, parked, warnings, err := s.relocate(ctx, target)
	if err != nil {
		return Imported{}, err
	}
	var counts map[string]int
	err = s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		counts, err = tableCounts(ctx, q)
		return err
	})
	if err != nil {
		return Imported{}, err
	}
	if use {
		if err := b.Use(target); err != nil {
			return Imported{}, err
		}
	}
	imported = true
	log.Info().Str("board", target).Str("archive", archive).Int("parked", parked).Int("restored", restored).Msg("Imported a board")
	source := map[string]string{"board": held.Board, "exported_at": strconv.FormatInt(held.Exported, 10), "icebath_version": held.Icebath}
	return Imported{Board: target, Asked: requested, Name: board.Name, Folder: folder, Renamed: target != requested, Source: source,
		Counts: counts, Restored: restored, Parked: parked, Warnings: warnings, Used: use}, nil
}

// Unpacks a .tar.gz into the folder: folders and regular files that stay inside it and nothing else. The one folder at its top
func unpackBoard(archive, into string) (string, error) {
	f, err := os.Open(archive)
	if err != nil {
		return "", err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("%s is not a board archive (a .tar.gz file): %s", archive, strs.Sentence(err.Error()))
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	tops := map[string]bool{}
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("The board archive can't be read: %s", strs.Sentence(err.Error()))
		}
		name := path.Clean(strings.ReplaceAll(header.Name, `\`, "/"))
		if name == "." || header.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if !filepath.IsLocal(filepath.FromSlash(name)) {
			return "", fmt.Errorf("The archive contains %s, which points outside the archive, so nothing was imported.", header.Name)
		}
		top, _, _ := strings.Cut(name, "/")
		tops[top] = true
		target := filepath.Join(into, filepath.FromSlash(name))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				return "", err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				return "", err
			}
			out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return "", err
			}
			_, err = io.Copy(out, tr)
			if closed := out.Close(); err == nil {
				err = closed
			}
			if err != nil {
				return "", err
			}
		default:
			return "", fmt.Errorf("The archive contains %s, which is not a file or a folder, so nothing was imported.", header.Name)
		}
	}
	var top string
	for name := range tops {
		top = name
	}
	if len(tops) != 1 || !fsx.IsDir(filepath.Join(into, top)) {
		return "", errors.New("A board archive holds exactly one folder at its top, so nothing was imported.")
	}
	return top, nil
}

// Manifest of an unpacked export, refused unless it is of a board in a version of the format this icebath reads
func readManifest(folder string) (manifest, error) {
	data, err := os.ReadFile(filepath.Join(folder, "manifest.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return manifest{}, errors.New("The archive is not an icebath board export: it has no manifest.json.")
	}
	if err != nil {
		return manifest{}, err
	}
	var held manifest
	if err := json.Unmarshal([]byte(unmarked(data)), &held); err != nil {
		return manifest{}, fmt.Errorf("The archive's manifest can't be read: %s", strs.Sentence(err.Error()))
	}
	switch {
	case held.Format != archiveFormat:
		return manifest{}, fmt.Errorf("The archive is not an icebath board export: its format is %s.", strconv.Quote(held.Format))
	case held.Version < 1:
		return manifest{}, errors.New("The archive's manifest has no board format version.")
	case held.Version > archiveVersion:
		return manifest{}, fmt.Errorf("The archive uses board format version %d, and this icebath reads up to version %d. Update "+
			"icebath, then import it again.", held.Version, archiveVersion)
	}
	return held, nil
}

// Refuses the file of a board an archive holds unless it is whole, a board's, and of a layout this icebath opens
func vetCopy(ctx context.Context, path string) error {
	if !fsx.IsFile(path) {
		return errors.New("The archive has no kanban.db, so it has no board.")
	}
	if kind, _, err := sqlitex.Damaged(path); err != nil || kind != "" {
		return errors.New("The kanban.db the archive holds is damaged, so the board was not imported.")
	}
	uri, err := sqlitex.URI(path, "")
	if err != nil {
		return err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return err
	}
	defer db.Close()
	var id int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return fmt.Errorf("The kanban.db the archive holds can't be read: %s", strs.Sentence(said(err)))
	}
	if id != 0 && id != application {
		return errors.New("The kanban.db in the archive is not an icebath board, so it was not imported.")
	}
	messages, ok, err := integrity(ctx, db)
	if err != nil || !ok {
		what := "it can't be checked"
		if err == nil && len(messages) > 0 {
			what = strs.Line(messages[0])
		}
		return fmt.Errorf("The kanban.db the archive holds is damaged (%s), so the board was not imported.", what)
	}
	want, err := sqlitex.Declare(ctx, schema)
	if err != nil {
		return err
	}
	if _, err := sqlitex.Inspect(ctx, db, want); err != nil {
		if mismatch, other := errors.AsType[*sqlitex.Mismatch](err); other {
			return fmt.Errorf("The board in the archive was created by another icebath version, so it was not imported. %s",
				mismatch.Error())
		}
		return err
	}
	if !holds(ctx, db, "tasks") {
		return nil
	}
	// Folders and files of the board are named by the ids of its tasks, so an id that is no plain name could reach outside the board
	ids, err := rowsOf(ctx, db, scanID, `SELECT id FROM tasks`)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !taskName.MatchString(id) {
			return fmt.Errorf("The board in the archive has a task named %s, which is not a task id, so it was not imported.",
				strconv.Quote(id))
		}
	}
	var orphans int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_foreign_key_check`).Scan(&orphans); err != nil {
		return err
	}
	if orphans > 0 {
		return fmt.Errorf("The board in the archive has %s for tasks that are not on it, so it was not imported.",
			strs.Count(orphans, "row"))
	}
	return nil
}

// What the id of a task is: t_ and lower case hex digits, a plain name the folders and files of the task are named by
var taskName = regexp.MustCompile(`^t_[0-9a-f]+$`)

// Whether the database the querier reaches has the table
func holds(ctx context.Context, q sqlitex.Querier, table string) bool {
	var n int
	return q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&n) == nil && n > 0
}

// freeSlug gives the slug when no board has it, otherwise the first of slug-2, slug-3 and on that none has. A slug is the board's folder
// name and is at most 64 characters, so its stem is cut to 58 to leave room for the number. It is called holding the boards' lock.
func (b *Boards) freeSlug(slug string) string {
	if _, ok := b.meta(slug); !ok && !fsx.Lexists(b.Folder(slug)) {
		return slug
	}
	stem := strings.TrimRight(strs.Head(slug, 58), "-_")
	if stem == "" {
		stem = "board"
	}
	for n := 2; ; n++ {
		candidate := fmt.Sprintf("%s-%d", stem, n)
		if _, ok := b.meta(candidate); !ok && !fsx.Lexists(b.Folder(candidate)) {
			return candidate
		}
	}
}

// Anchors the rows of an imported board to this computer: what belonged to the computer it came from taken out, attachments pointed at
// their files here or dropped where the archive held none, tasks that worked in a folder of that computer parked in triage, every task
// given an imported event. The attachments kept, the tasks parked and what a user is told of it
func (s *Store) relocate(ctx context.Context, slug string) (int, int, []string, error) {
	var restored, parked int
	var warnings []string
	err := s.write(ctx, func(t *tx) error {
		restored, parked, warnings = 0, 0, nil
		if err := scrubLocal(ctx, t, t.now); err != nil {
			return err
		}
		kept, err := rowsOf(ctx, t, scanAttachment, `SELECT `+attachmentColumns+` FROM task_attachments`)
		if err != nil {
			return err
		}
		dropped := 0
		for _, a := range kept {
			landed := filepath.Join(s.attachments(), a.Task, filepath.Base(a.Path))
			if fsx.Below(landed, s.attachments()) && fsx.IsFile(landed) {
				if _, err := t.Exec(`UPDATE task_attachments SET stored_path = ? WHERE id = ?`, landed, a.ID); err != nil {
					return err
				}
				restored++
				continue
			}
			if _, err := t.Exec(`DELETE FROM task_attachments WHERE id = ?`, a.ID); err != nil {
				return err
			}
			dropped++
		}
		if dropped > 0 {
			warnings = append(warnings, fmt.Sprintf("%d attachment record(s) dropped because the files were not in the archive", dropped))
		}
		// Tasks a pass would take up, review among them, and those that move on to ready by themselves
		moved, err := rowsOf(ctx, t, scanID, `SELECT id FROM tasks WHERE workspace_kind IN (?, ?) AND status IN (?, ?, ?, ?, ?)`,
			Dir, Worktree, Ready, Running, Review, Todo, Scheduled)
		if err != nil {
			return err
		}
		away := map[string]bool{}
		for _, id := range moved {
			away[id] = true
		}
		if _, err := t.Exec(`UPDATE tasks SET workspace_path = '', branch = ''`); err != nil {
			return err
		}
		if parked = len(moved); parked > 0 {
			args := []any{Triage}
			for _, id := range moved {
				args = append(args, id)
			}
			if _, err := t.Exec(`UPDATE tasks SET status = ? WHERE id IN (`+marks(parked)+`)`, args...); err != nil {
				return err
			}
			warnings = append(warnings, fmt.Sprintf("%d task(s) moved to triage: their workspace was a directory or git worktree on the "+
				"exporting machine and needs to be pointed somewhere on this one: /kanban workspace <id> dir:<path> or worktree:<path> points "+
				"each, which the board's splits leave alone until then", parked))
		}
		all, err := rowsOf(ctx, t, scanID, `SELECT id FROM tasks ORDER BY created_at, id`)
		if err != nil {
			return err
		}
		for _, id := range all {
			if err := t.event(id, 0, EventImported, map[string]any{"board": slug, "parked": away[id]}); err != nil {
				return err
			}
		}
		return nil
	})
	return restored, parked, warnings, err
}

// Whether the task waits as an import parked it: the newest of its import and the changes of its workspace is an import that parked it,
// its workspace a folder of the computer it was exported from and pointed at none of this one since
func (s *Store) Parked(ctx context.Context, id string) (bool, error) {
	parked := false
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var kind, payload string
		err := q.QueryRowContext(ctx, `SELECT kind, payload FROM task_events WHERE task_id = ? AND kind IN (?, ?) ORDER BY id DESC LIMIT 1`,
			id, EventImported, EventRehomed).Scan(&kind, &payload)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		parked = parking(Event{Kind: kind, Payload: jsonMap(payload)})
		return nil
	})
	return parked, err
}

// Whether the event, the newest of the import and the workspace changes of its task, leaves the task parked by its import
func parking(event Event) bool {
	return event.Kind == EventImported && payloadFlag(event, "parked")
}

// Id of a row whose one column is a task's id
func scanID(row scanner) (string, error) {
	var id string
	err := row.Scan(&id)
	return id, err
}
