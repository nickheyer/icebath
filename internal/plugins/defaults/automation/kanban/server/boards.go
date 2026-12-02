package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Tasks of the board by status, the archived ones counted too when asked, as /kanban boards counts them, and left out for the columns of
// the screen; none for an archived board or one whose file can't be opened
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

// File a board keeps its tasks in
func (v *Verbs) file(slug string) string {
	return filepath.Join(v.boards.Folder(slug), "kanban.db")
}

// Slug the one word of a verb of the boards names, checked
func (c *call) named(why string) (string, error) {
	word, err := c.One(why)
	if err != nil {
		return "", err
	}
	return board.Slug(word)
}

// Lists the boards, archived ones too when asked, each with its tasks by status, the board in use marked; with --json the list of their
// objects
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
		return "(no boards — create one with `/kanban boards create <slug>`)", nil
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

// Makes a board, or brings back one archived under the slug, and makes it the board in use when asked
func (v *Verbs) boardsCreate(c *call) (string, error) {
	slug, err := c.named("Name the board by a slug, such as atm10-server.")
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
	before, err := v.boards.Board(slug)
	archived := err == nil && before.Archived
	made, created, err := v.boards.Create(slug, board.BoardSpec{Name: c.Pointer("name"), Description: c.Pointer("description"),
		Icon: c.Pointer("icon"), Color: c.Pointer("color"), Workdir: workdir, Project: c.Pointer("project")})
	if err != nil {
		return "", err
	}
	became := "created"
	switch {
	case archived:
		became = "brought back from its archive"
	case !created:
		became = "already exists"
	}
	lines := []string{fmt.Sprintf("Board '%s' %s.", made.Slug, became), "  Display name: " + made.Name}
	switch {
	case made.Project != "":
		lines = append(lines, "  Project:      "+v.bound(made.Project))
	case archived && before.Project != "" && !c.Has("project"):
		// A board brought back lets go of the project it was bound to when that was archived or deleted while the board was archived
		lines = append(lines, "  Project:      none; it was bound to "+v.bound(before.Project)+" when it was archived")
	}
	lines = append(lines, "  DB path:      "+v.file(made.Slug))
	if !c.Has("use") {
		return strings.Join(append(lines, fmt.Sprintf("  Use `/kanban boards use %s` to make it current.", made.Slug)), "\n"), nil
	}
	if err := v.boards.Use(made.Slug); err != nil {
		return "", err
	}
	return strings.Join(append(lines, fmt.Sprintf("  Switched to '%s'.", made.Slug)), "\n"), nil
}

// Makes the board the one in use
func (v *Verbs) boardsUse(c *call) (string, error) {
	slug, err := c.named("Name the board to use by its slug.")
	if err != nil {
		return "", err
	}
	found, err := v.boards.Board(slug)
	switch {
	case errors.Is(err, board.ErrNoBoard):
		return "", fmt.Errorf("kanban boards switch: board '%s' does not exist. Create it with `/kanban boards create %s`.", slug, slug)
	case err != nil:
		return "", err
	case found.Archived:
		return "", fmt.Errorf("kanban boards switch: board '%s' is archived.", slug)
	}
	if err := v.boards.Use(slug); err != nil {
		return "", err
	}
	return fmt.Sprintf("Active board is now '%s'.", slug), nil
}

// Gives the board the name after its slug
func (v *Verbs) boardsRename(c *call) (string, error) {
	if len(c.Words) < 2 {
		return "", c.Wrong("Name the board by its slug, then give its new name.")
	}
	slug, err := board.Slug(c.Words[0])
	if err != nil {
		return "", err
	}
	name := joined(c.Words[1:])
	changed, err := v.boards.Change(slug, board.BoardSpec{Name: &name})
	switch {
	case errors.Is(err, board.ErrNoBoard):
		return "", fmt.Errorf("kanban boards rename: board '%s' does not exist.", slug)
	case err != nil:
		return "", err
	}
	return fmt.Sprintf("Board '%s' renamed to '%s'.", changed.Slug, changed.Name), nil
}

// Sets the repository a worktree task of the board with no folder of its own is made in, or clears it
func (v *Verbs) boardsWorkdir(c *call) (string, error) {
	if len(c.Words) == 0 || len(c.Words) > 2 {
		return "", c.Wrong("Name the board by its slug, then the whole path of the repository, or nothing to clear it.")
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
		return "", fmt.Errorf("kanban boards workdir: board '%s' does not exist.", slug)
	case err != nil:
		return "", err
	case changed.Workdir == "":
		return fmt.Sprintf("Board '%s' default workdir cleared.", changed.Slug), nil
	}
	return fmt.Sprintf("Board '%s' default workdir set to '%s'.", changed.Slug, changed.Workdir), nil
}

// Binds the board to the project the words after its slug name, by its id, slug or name, so its new tasks are linked to it, or to none for
// no words, none or -
func (v *Verbs) boardsProject(c *call) (string, error) {
	if len(c.Words) == 0 {
		return "", c.Wrong("Name the board by its slug, then the project its new tasks are linked to, or nothing or none for no project.")
	}
	slug, err := board.Slug(c.Words[0])
	if err != nil {
		return "", err
	}
	// A name of several words names the project as a whole, quoted or not
	text := joined(c.Words[1:])
	changed, err := v.boards.Change(slug, board.BoardSpec{Project: &text})
	switch {
	case errors.Is(err, board.ErrNoBoard):
		if found, err := v.boards.Board(slug); err == nil && found.Archived {
			return "", fmt.Errorf("The board %s is archived. `/kanban boards create %s` brings it back, then it can be bound.", slug, slug)
		}
		return "", fmt.Errorf("kanban boards project: board '%s' does not exist.", slug)
	case err != nil:
		return "", err
	case changed.Project == "":
		return fmt.Sprintf("Board '%s' is bound to no project now.", changed.Slug), nil
	}
	return fmt.Sprintf("Board '%s' is bound to the project %s now: its new tasks are linked to it.", changed.Slug,
		v.boards.ProjectName(changed.Project)), nil
}

// The project a board is bound to as /kanban boards shows it: its title and slug, and archived when it is, or its id when it is gone from
// this computer
func (v *Verbs) bound(id string) string {
	host := v.boards.Projects()
	if host == nil {
		return id
	}
	kept, err := host.List(true)
	if err != nil {
		return id
	}
	// The project is found by its id alone, never by a name of another that reads like it
	at := slices.IndexFunc(kept, func(place projects.Project) bool { return strings.EqualFold(place.ID, id) })
	switch {
	case at < 0:
		return id + " (no longer on this computer)"
	case kept[at].Archived:
		return fmt.Sprintf("%s (%s, archived)", kept[at].Title(), kept[at].Slug)
	}
	return fmt.Sprintf("%s (%s)", kept[at].Title(), kept[at].Slug)
}

// Archives the board, which /kanban boards create brings back, or deletes it for good
func (v *Verbs) boardsRemove(c *call) (string, error) {
	slug, err := c.named("Name the board to remove by its slug.")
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
	return fmt.Sprintf("Board '%s' archived → %s\nBring it back with `/kanban boards create %s`.", slug, folder, slug), nil
}

// Shows the board the words run on, the board in use when they name none: its name, what it is about, its file and its tasks by status
func (v *Verbs) boardsShow(c *call) (string, error) {
	if err := c.bare(); err != nil {
		return "", err
	}
	found, err := v.boards.Board(c.slug)
	if err != nil {
		return "", err
	}
	counts := v.counts(c.ctx, found, true)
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

// Writes the board, the one the words run on when they name none, as an archive another icebath imports: what it wrote, and with --json
// an object of the board, the archive, its size in bytes and the rows of each table and the files it holds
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
		return "", c.Wrong("Name one board to export, or none for the board in use.")
	}
	to := ""
	if c.Has("to") {
		typed := c.Value("to")
		if typed == "" {
			return "", c.Wrong("--to needs the path of the archive, or of the folder it goes in, after it.")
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
	return fmt.Sprintf("Exported board '%s' → %s\n  Size:        %s\n  Tasks:       %d\n  Comments:    %d\n  Attachments: %d\n"+
		"Import it with `/kanban boards import <archive>`.", out.Board, out.Archive, bytesOf(out.Size), out.Counts["tasks"],
		out.Counts["task_comments"], out.Counts["attachment_files"]), nil
}

// Makes a board of an archive an export wrote, under the slug it was exported as or the one asked, the board in use too when asked: what
// it made, and with --json an object of the board made and the slug asked for, its name, folder and file, the board it was exported from,
// the rows of each table, the attachments restored, the tasks parked, what to look at, and whether it is the board in use
func (v *Verbs) boardsImport(c *call) (string, error) {
	typed, err := c.One("Name the archive to import by its whole path, such as ~/board.tar.gz.")
	if err != nil {
		return "", err
	}
	path, err := v.path(c, typed)
	if err != nil {
		return "", err
	}
	in, err := v.boards.Import(c.ctx, path, c.Value("as"), c.Has("use"))
	if err != nil {
		return "", err
	}
	if c.Has("json") {
		// The manifest keeps when the board was exported as seconds since 1970
		exported, _ := strconv.ParseInt(in.Source["exported_at"], 10, 64)
		source := object{{"board", strs.Nullable(in.Source["board"])}, {"exported_at", some(exported)},
			{"icebath_version", strs.Nullable(in.Source["icebath_version"])}}
		return jsonText(object{{"board", in.Board}, {"requested_board", in.Asked}, {"renamed", in.Renamed}, {"name", in.Name},
			{"path", in.Folder}, {"db_path", v.file(in.Board)}, {"source", source}, {"counts", tables(in.Counts)},
			{"attachments_restored", in.Restored}, {"tasks_parked", in.Parked}, {"warnings", strs.List(in.Warnings)}, {"activated", in.Used}})
	}
	lines := []string{fmt.Sprintf("Imported board '%s' (%s).", in.Board, in.Name)}
	if in.Renamed {
		lines = append(lines, fmt.Sprintf("  Renamed from '%s' — that slug was taken.", in.Asked))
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
	return strings.Join(lines, "\n"), nil
}
