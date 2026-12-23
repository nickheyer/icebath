package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// counts returns task counts by status for an active board, optionally including archived tasks, or nil if unavailable.
func (v *Verbs) counts(ctx context.Context, found board.Board, archived bool) map[string]int {
	if found.Archived {
		return nil
	}
	store, err := v.boards.Open(found.Slug)
	if err != nil {
		return nil
	}
	counts, err := store.Counts(ctx, archived)
	if err != nil {
		return nil
	}
	return counts
}

// file returns the SQLite database path for a board slug.
func (v *Verbs) file(slug string) string {
	return filepath.Join(v.boards.Folder(slug), "kanban.db")
}

// named parses and validates a single board slug argument.
func (c *call) named(why string) (string, error) {
	word, err := c.One(why)
	if err != nil {
		return "", err
	}
	return board.Slug(word)
}

// boardsList lists boards and their task counts, optionally including archived boards and JSON output.
func (v *Verbs) boardsList(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	boards, err := v.boards.List(c.Has("all"))
	if err != nil {
		return "", err
	}
	current := v.boards.Current()
	if c.Has("json") {
		out := make([]object, len(boards))
		for i, found := range boards {
			out[i] = v.boardDict(c.ctx, found, current)
		}
		return jsonText(out)
	}
	if len(boards) == 0 {
		return "(no boards yet)", nil
	}
	lines := []string{fmt.Sprintf("%-2s  %-24s  %-28s  COUNTS", "", "SLUG", "NAME")}
	for _, found := range boards {
		marker, name := " ", found.Name
		if found.Slug == current {
			marker = "●"
		}
		if found.Archived {
			name += " [archived]"
		}
		lines = append(lines, fmt.Sprintf("%-2s  %-24s  %-28s  %s", marker, found.Slug, name, tally(v.counts(c.ctx, found, true),
			"(empty)")))
	}
	lines = append(lines, "", "Current board: "+current)
	if len(boards) > 1 {
		lines = append(lines, "Switch boards with `/kanban boards use <slug>`.")
	}
	return strings.Join(lines, "\n"), nil
}

// madeBoard is a board a create made or restored: whether it is new, the board before a restore (whose project binding a restore may
// clear), and whether it became the default.
type madeBoard struct {
	board   board.Board
	created bool
	before  board.Board
	used    bool
}

// boardMade creates board slug, or restores it when it is archived, applying spec and making it the default when use is set. An active
// board with the slug is refused with *board.Exists and left unchanged.
func (v *Verbs) boardMade(slug string, spec board.BoardSpec, use bool) (madeBoard, error) {
	before, _ := v.boards.Board(slug)
	made, created, err := v.boards.Create(slug, spec)
	if err != nil {
		return madeBoard{}, err
	}
	out := madeBoard{board: made, created: created, before: before}
	if use {
		if err := v.boards.Use(made.Slug); err != nil {
			return madeBoard{}, err
		}
		out.used = true
	}
	return out, nil
}

// boardsCreate creates a board or restores an archived one, optionally switching to it.
func (v *Verbs) boardsCreate(c *call) (string, error) {
	slug, err := c.named("Specify a board slug, such as atm10-server.")
	if err != nil {
		return "", err
	}
	var workdir *string
	if c.Has("workdir") {
		folder := ""
		if typed := c.Value("workdir"); typed != "" {
			if folder, err = v.path(c, typed); err != nil {
				return "", err
			}
		}
		workdir = &folder
	}
	made, err := v.boardMade(slug, board.BoardSpec{Name: c.Pointer("name"), Description: c.Pointer("description"), Workdir: workdir,
		Project: c.Pointer("project")}, c.Has("use"))
	if _, taken := errors.AsType[*board.Exists](err); taken {
		return "", fmt.Errorf("Board %s already exists. Change it with /kanban boards rename %s <name>, /kanban boards workdir %s <path>, "+
			"or /kanban boards project %s <project>.", slug, slug, slug, slug)
	}
	if err != nil {
		return "", err
	}
	became := "created"
	if !made.created {
		became = "restored from archive"
	}
	lines := []string{fmt.Sprintf("Board '%s' %s.", made.board.Slug, became), "  Display name: " + made.board.Name}
	switch {
	case made.board.Project != "":
		lines = append(lines, "  Project:      "+v.bound(made.board.Project))
	case !made.created && made.before.Project != "" && !c.Has("project"):
		// A restored board loses the binding of a project archived or deleted while the board was archived.
		lines = append(lines, "  Project:      none (previously bound to "+v.bound(made.before.Project)+")")
	}
	lines = append(lines, "  DB path:      "+v.file(made.board.Slug))
	if !made.used {
		return strings.Join(append(lines, fmt.Sprintf("  Use `/kanban boards use %s` to make it current.", made.board.Slug)), "\n"), nil
	}
	return strings.Join(append(lines, fmt.Sprintf("  Switched to '%s'.", made.board.Slug)), "\n"), nil
}

// boardUsed makes board slug the default, refusing a missing or archived board.
func (v *Verbs) boardUsed(typed string) (board.Board, error) {
	slug, err := board.Slug(typed)
	if err != nil {
		return board.Board{}, err
	}
	found, err := v.boards.Board(slug)
	switch {
	case errors.Is(err, board.ErrNoBoard):
		return board.Board{}, &lost{text: fmt.Sprintf("Board %s does not exist. Create it with /kanban boards create %s.", slug, slug)}
	case err != nil:
		return board.Board{}, err
	case found.Archived:
		return board.Board{}, &declined{text: fmt.Sprintf("Board %s is archived. Restore it with /kanban boards create %s.", slug, slug),
			cause: &board.Refusal{Kind: board.RefusedState, Message: "board is archived"}}
	}
	if err := v.boards.Use(slug); err != nil {
		return board.Board{}, err
	}
	return found, nil
}

// boardsUse sets the active board.
func (v *Verbs) boardsUse(c *call) (string, error) {
	slug, err := c.named("Specify the slug for the board to use.")
	if err != nil {
		return "", err
	}
	if _, err := v.boardUsed(slug); err != nil {
		return "", err
	}
	return fmt.Sprintf("Active board is now '%s'.", slug), nil
}

// boardsRename updates a board's display name.
func (v *Verbs) boardsRename(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Specify the board slug, then its new name.")
	}
	slug, err := board.Slug(c.Words[0])
	if err != nil {
		return "", err
	}
	name := joined(c.Words[1:])
	changed, err := v.boards.Change(slug, board.BoardSpec{Name: &name})
	switch {
	case errors.Is(err, board.ErrNoBoard):
		return "", &lost{text: fmt.Sprintf("Board %s does not exist.", slug)}
	case err != nil:
		return "", err
	}
	return fmt.Sprintf("Board '%s' renamed to '%s'.", changed.Slug, changed.Name), nil
}

// boardsWorkdir sets or clears the default git repository directory for worktree tasks on a board.
func (v *Verbs) boardsWorkdir(c *call) (string, error) {
	if len(c.Words) == 0 || len(c.Words) > 2 {
		return "", c.Wrong("Specify the board slug, then the repository's absolute path. Omit the path to clear it.")
	}
	slug, err := board.Slug(c.Words[0])
	if err != nil {
		return "", err
	}
	path := ""
	if len(c.Words) == 2 {
		if path, err = v.path(c, c.Words[1]); err != nil {
			return "", err
		}
	}
	changed, err := v.boards.Change(slug, board.BoardSpec{Workdir: &path})
	switch {
	case errors.Is(err, board.ErrNoBoard):
		return "", &lost{text: fmt.Sprintf("Board %s does not exist.", slug)}
	case err != nil:
		return "", err
	case changed.Workdir == "":
		return fmt.Sprintf("Board '%s' default workdir cleared.", changed.Slug), nil
	}
	return fmt.Sprintf("Board '%s' default workdir set to '%s'.", changed.Slug, changed.Workdir), nil
}

// boardsProject binds a board to a project by ID, slug, or name, or clears the binding when omitted or set to none/-.
func (v *Verbs) boardsProject(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Specify the board slug, then the project for its new tasks. Omit the project to clear it.")
	}
	slug, err := board.Slug(c.Words[0])
	if err != nil {
		return "", err
	}
	// Join multi-word project names so unquoted names resolve cleanly.
	text := joined(c.Words[1:])
	changed, err := v.boards.Change(slug, board.BoardSpec{Project: &text})
	switch {
	case errors.Is(err, board.ErrNoBoard):
		if found, err := v.boards.Board(slug); err == nil && found.Archived {
			return "", fmt.Errorf("Board %s is archived. Run `/kanban boards create %s` to restore it first.", slug, slug)
		}
		return "", &lost{text: fmt.Sprintf("Board %s does not exist.", slug)}
	case err != nil:
		return "", err
	case changed.Project == "":
		return fmt.Sprintf("Board '%s' project binding cleared.", changed.Slug), nil
	}
	return fmt.Sprintf("Board '%s' bound to project %s, so new tasks link to it.", changed.Slug,
		v.boards.ProjectName(changed.Project)), nil
}

// bound formats a bound project ID as its name and slug, saying when the project is archived or missing.
func (v *Verbs) bound(id string) string {
	host := v.boards.Projects()
	if host == nil {
		return id
	}
	kept, err := host.List(true)
	if err != nil {
		return id
	}
	// Match strictly by project ID to avoid collisions with another project's name.
	at := slices.IndexFunc(kept, func(place projects.Project) bool { return strings.EqualFold(place.ID, id) })
	switch {
	case at < 0:
		return id + " (missing locally)"
	case kept[at].Archived:
		return fmt.Sprintf("%s (%s, archived)", kept[at].Name, kept[at].Slug)
	}
	return fmt.Sprintf("%s (%s)", kept[at].Name, kept[at].Slug)
}

// boardsRemove archives or permanently deletes a board.
func (v *Verbs) boardsRemove(c *call) (string, error) {
	slug, err := c.named("Specify the slug for the board to remove.")
	if err != nil {
		return "", err
	}
	folder, err := v.boards.Remove(slug, !c.Has("delete"))
	switch {
	case err != nil:
		return "", err
	case folder == "":
		return fmt.Sprintf("Board '%s' deleted.", slug), nil
	}
	return fmt.Sprintf("Board '%s' archived → %s\nRestore it with `/kanban boards create %s`.", slug, folder, slug), nil
}

// boardShown returns board slug (the current board when empty) with its task counts including archived tasks.
func (v *Verbs) boardShown(ctx context.Context, slug string) (board.Board, map[string]int, error) {
	found, err := v.boards.Board(slug)
	if err != nil {
		return board.Board{}, nil, err
	}
	return found, v.counts(ctx, found, true), nil
}

// boardsShow prints metadata, database path, and task counts for the target board.
func (v *Verbs) boardsShow(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	found, counts, err := v.boardShown(c.ctx, c.slug)
	if err != nil {
		return "", err
	}
	lines := []string{"Current board: " + found.Slug, "  Display name: " + found.Name}
	if found.Description != "" {
		lines = append(lines, "  Description:  "+found.Description)
	}
	if found.Workdir != "" {
		lines = append(lines, "  Workdir:      "+found.Workdir)
	}
	if found.Project != "" {
		lines = append(lines, "  Project:      "+v.bound(found.Project))
	}
	tasks := fmt.Sprintf("  Tasks:        %d total", total(counts))
	if len(counts) > 0 {
		tasks += " (" + tally(counts, "") + ")"
	}
	return strings.Join(append(lines, "  DB path:      "+v.file(found.Slug), tasks), "\n"), nil
}

// exportText describes an export.
func exportText(out board.Exported) string {
	return fmt.Sprintf("Exported board '%s' → %s\n  Size:        %s\n  Tasks:       %d\n  Comments:    %d\n  Attachments: %d\n"+
		"Import it with `/kanban boards import <archive>`.", out.Board, out.Archive, bytesOf(out.Size), out.Counts["tasks"],
		out.Counts["task_comments"], out.Counts["attachment_files"])
}

// boardsExport exports a board into a portable archive file.
func (v *Verbs) boardsExport(c *call) (string, error) {
	slug := c.slug
	switch len(c.Words) {
	case 0:
	case 1:
		named, err := board.Slug(c.Words[0])
		if err != nil {
			return "", err
		}
		slug = named
	default:
		return "", c.Wrong("Specify one board to export, or omit it to export the current board.")
	}
	to := ""
	if c.Has("to") {
		typed := c.Value("to")
		if typed == "" {
			return "", c.Wrong("--to requires an archive path or target directory.")
		}
		var err error
		if to, err = v.path(c, typed); err != nil {
			return "", err
		}
	}
	out, err := v.boards.Export(c.ctx, slug, to, !c.Has("no-attachments"), c.Has("logs"))
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		return jsonText(object{{"board", out.Board}, {"archive", out.Archive}, {"size", out.Size}, {"counts", tables(out.Counts)}})
	}
	return exportText(out), nil
}

// imported creates a board from the archive at path, or from content when it is not empty, named slug (empty uses the archive's slug,
// renamed when taken), and makes it the default when use is set.
func (v *Verbs) imported(ctx context.Context, path string, content []byte, slug string, use bool) (board.Imported, error) {
	if len(content) > 0 {
		file, err := os.CreateTemp("", "icebath-board-import-*.tar.gz")
		if err != nil {
			return board.Imported{}, err
		}
		defer os.Remove(file.Name())
		_, err = file.Write(content)
		if closed := file.Close(); err == nil {
			err = closed
		}
		if err != nil {
			return board.Imported{}, err
		}
		path = file.Name()
	}
	if strings.TrimSpace(path) == "" {
		return board.Imported{}, misuse("Send the archive bytes, or the absolute path of an archive on the server's computer.")
	}
	return v.boards.Import(ctx, path, slug, use)
}

// importText describes an import.
func (v *Verbs) importText(in board.Imported) string {
	lines := []string{fmt.Sprintf("Imported board '%s' (%s).", in.Board, in.Name)}
	if in.Renamed {
		lines = append(lines, fmt.Sprintf("  Renamed from '%s' because that slug was taken.", in.Asked))
	}
	lines = append(lines, "  Path:  "+in.Folder, fmt.Sprintf("  Tasks: %d", in.Counts["tasks"]))
	for _, warning := range in.Warnings {
		lines = append(lines, "  Note:  "+warning)
	}
	if in.Used {
		lines = append(lines, fmt.Sprintf("  Active board is now '%s'.", in.Board))
	} else {
		lines = append(lines, fmt.Sprintf("  Switch to it with `/kanban boards use %s`.", in.Board))
	}
	return strings.Join(lines, "\n")
}

// boardsImport creates a board from an exported archive file.
func (v *Verbs) boardsImport(c *call) (string, error) {
	typed, err := c.One("Specify the absolute path to the archive to import, such as ~/board.tar.gz.")
	if err != nil {
		return "", err
	}
	path, err := v.path(c, typed)
	if err != nil {
		return "", err
	}
	in, err := v.imported(c.ctx, path, nil, c.Value("as"), c.Has("use"))
	if err != nil {
		return "", c.usage(err)
	}
	if c.Has("json") {
		// Manifest stores export timestamp as Unix seconds.
		exported, _ := strconv.ParseInt(in.Source["exported_at"], 10, 64)
		source := object{{"board", strs.Nullable(in.Source["board"])}, {"exported_at", some(exported)},
			{"icebath_version", strs.Nullable(in.Source["icebath_version"])}}
		return jsonText(object{{"board", in.Board}, {"requested_board", in.Asked}, {"renamed", in.Renamed}, {"name", in.Name},
			{"path", in.Folder}, {"db_path", v.file(in.Board)}, {"source", source}, {"counts", tables(in.Counts)},
			{"attachments_restored", in.Restored}, {"tasks_parked", in.Parked}, {"warnings", strs.List(in.Warnings)}, {"activated", in.Used}})
	}
	return v.importText(in), nil
}
