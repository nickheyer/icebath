package skills

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// FileChange describes a file or directory edit proposed by a generic file tool.
// Before is nil for creations; After is nil for deletions.
type FileChange struct {
	Path          string
	Before, After *string
}

// Owned identifies the skill containing a path, its resolved directory, and the slash-normalized path inside it.
type Owned struct{ Name, Dir, File string }

// FilesGated reports the outcome of gating generic file edits inside skill directories.
type FilesGated struct {
	// Held or Refused indicates the edit was staged for approval or rejected without writing.
	Held, Refused bool
	// Message returned to the tool when Held or Refused is true.
	Message string
}

// onlyFiles is the shared error fragment for unstageable paths inside a skill.
const onlyFiles = "only SKILL.md and files under references, templates, scripts and assets can be staged for approval"

// Owner finds the nearest enclosing skill for path, including directories where SKILL.md is being created.
func (s *Scope) Owner(path string) (Owned, bool) {
	if strings.TrimSpace(path) == "" {
		return Owned{}, false
	}
	target, root := fsx.Resolved(path), ""
	for _, base := range append(s.Dirs(), s.CreateDir()) {
		if base == "" {
			continue
		}
		if dir := fsx.Resolved(base); fsx.Below(target, dir) && len(dir) > len(root) {
			root = dir
		}
	}
	if root == "" {
		return Owned{}, false
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return Owned{}, false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i := len(parts); i >= 1; i-- {
		if slices.ContainsFunc(parts[:i], func(part string) bool { return excluded[part] }) {
			continue
		}
		dir := filepath.Join(root, filepath.FromSlash(strings.Join(parts[:i], "/")))
		file := strings.Join(parts[i:], "/")
		if file != "SKILL.md" && !fsx.IsFile(filepath.Join(dir, "SKILL.md")) {
			continue
		}
		if i > 1 && slices.Contains(supportDirs, parts[i-1]) && fsx.IsFile(filepath.Join(filepath.Dir(dir), "SKILL.md")) {
			continue
		}
		return Owned{Name: cmp.Or(s.nameOf(dir), filepath.Base(dir)), Dir: dir, File: file}, true
	}
	return Owned{}, false
}

// nameOf returns the identifier skill_manage uses to resolve dir, or empty if shadowed by a higher-precedence skill.
func (s *Scope) nameOf(dir string) string {
	skillMD := filepath.Join(dir, "SKILL.md")
	if !fsx.IsFile(skillMD) {
		return ""
	}
	candidates := []string{filepath.Base(dir)}
	if rel, err := filepath.Rel(fsx.Resolved(s.Dir()), dir); err == nil && filepath.IsLocal(rel) {
		candidates = append(candidates, filepath.ToSlash(rel))
	}
	candidates = append(candidates, readName(skillMD, ""))
	for _, name := range strs.Unique(candidates) {
		if name == "" {
			continue
		}
		if found, ok := s.Find(name); ok && fsx.Resolved(found) == dir {
			return name
		}
	}
	return ""
}

// fileWrite represents a pending write or removal inside an owned skill directory.
type fileWrite struct {
	owned         Owned
	path          string
	before, after *string
	// True if path is a directory.
	folder bool
}

// unchanged reports whether c makes no effective change to disk.
func unchanged(c FileChange) bool {
	if c.Before != nil && c.After != nil {
		return *c.Before == *c.After
	}
	return c.Before == nil && c.After == nil && !fsx.Lexists(c.Path)
}

// writesOf collects file writes inside profile skills, associating files under newly created SKILL.md directories with that skill.
func (s *Scope) writesOf(changes []FileChange) []fileWrite {
	type owned struct {
		change FileChange
		owner  Owned
		inside bool
	}
	var all []owned
	made := map[string]Owned{}
	for _, c := range changes {
		if unchanged(c) {
			continue
		}
		o, ok := s.Owner(c.Path)
		if ok && o.File == "SKILL.md" && c.After != nil && !fsx.IsFile(filepath.Join(o.Dir, "SKILL.md")) {
			made[o.Dir] = o
		}
		all = append(all, owned{c, o, ok})
	}
	var out []fileWrite
	for _, each := range all {
		target := fsx.Resolved(each.change.Path)
		for dir, skill := range made {
			if !fsx.Below(target, dir) || each.inside && len(dir) <= len(each.owner.Dir) {
				continue
			}
			if rel, err := filepath.Rel(dir, target); err == nil {
				each.owner, each.inside = Owned{Name: skill.Name, Dir: dir, File: filepath.ToSlash(rel)}, true
			}
		}
		if each.inside {
			out = append(out, expanded(each.owner, each.change)...)
		}
	}
	return out
}

// expanded expands a FileChange into fileWrite items, converting deleted subdirectories into individual file removals.
func expanded(o Owned, c FileChange) []fileWrite {
	switch {
	case !fsx.IsDir(c.Path):
		before := c.Before
		if before == nil && c.After == nil {
			before = textOf(c.Path)
		}
		return []fileWrite{{owned: o, path: c.Path, before: before, after: c.After}}
	case o.File == "" || c.After != nil:
		return []fileWrite{{owned: o, path: c.Path, before: c.Before, after: c.After, folder: true}}
	}
	var out []fileWrite
	for _, rel := range files(c.Path) {
		file := filepath.Join(c.Path, filepath.FromSlash(rel))
		out = append(out, fileWrite{owned: Owned{Name: o.Name, Dir: o.Dir, File: o.File + "/" + rel}, path: file, before: textOf(file)})
	}
	return out
}

// replayOf converts fileWrites into skill_manage operations, returning a rejection reason if they cannot be staged atomically.
func (s *Scope) replayOf(writes []fileWrite) ([]Op, string) {
	var made, rest []Op
	for _, w := range writes {
		op, why := s.opOf(w)
		switch {
		case why != "":
			return nil, why
		case op == nil:
		case op.Action == "create":
			made = append(made, *op)
		default:
			rest = append(rest, *op)
		}
	}
	ops := append(made, rest...)
	switch {
	case len(ops) > 1 && slices.ContainsFunc(ops, func(op Op) bool { return op.Action == "delete" }):
		return nil, "a deleted skill directory cannot be combined with other changes in one approval"
	case len(ops) > maxOps:
		return nil, fmt.Sprintf("more than %d skill changes cannot be staged in one approval", maxOps)
	}
	if len(ops) > 1 {
		for i := range ops {
			if ops[i].Action == "edit" {
				ops[i].Action = "patch"
			}
		}
	}
	return ops, ""
}

// opOf converts a single fileWrite into a skill_manage Op, or returns a rejection reason.
func (s *Scope) opOf(w fileWrite) (*Op, string) {
	o, file := w.owned, w.owned.File
	exists := fsx.IsFile(filepath.Join(o.Dir, "SKILL.md"))
	name := filepath.Base(o.Dir)
	if exists {
		if name = s.nameOf(o.Dir); name == "" {
			return nil, "the skill in " + o.Dir + " cannot be staged for approval because another skill with that name takes precedence in skill_manage"
		}
	}
	parts := strings.Split(file, "/")
	support := len(parts) >= 2 && slices.Contains(supportDirs, parts[0])
	switch {
	case w.folder && file == "" && w.after == nil:
		return &Op{Action: "delete", Name: name}, ""
	case w.folder:
		return nil, onlyFiles
	case w.after != nil && !utf8.ValidString(*w.after):
		return nil, "only UTF-8 text can be staged for approval, and " + o.Name + "/" + file + " contains non-text bytes"
	case file == "SKILL.md" && !exists:
		if w.after == nil {
			return nil, ""
		}
		category, why := s.creatable(o.Dir)
		if why != "" {
			return nil, why
		}
		op := Op{Action: "create", Name: name, Content: w.after}
		if category != "" {
			op.Category = category
		}
		return &op, ""
	case file == "SKILL.md" && w.after == nil, support && w.after == nil:
		return &Op{Action: "remove_file", Name: name, FilePath: &file}, ""
	case file == "SKILL.md":
		return &Op{Action: "edit", Name: name, Content: w.after}, ""
	case support:
		return &Op{Action: "write_file", Name: name, FilePath: &file, FileContent: w.after}, ""
	}
	return nil, onlyFiles
}

// creatable validates whether a new skill directory can be created by skill_manage and returns its category or a rejection reason.
func (s *Scope) creatable(dir string) (string, string) {
	base := cmp.Or(s.CreateDir(), s.Dir())
	where := "a new skill can be staged for approval only in " + base + " or one category subdirectory below it"
	rel, err := filepath.Rel(fsx.Resolved(base), dir)
	if err != nil || !filepath.IsLocal(rel) {
		return "", where
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	name, category := parts[len(parts)-1], ""
	if len(parts) == 2 {
		category = parts[0]
	}
	switch {
	case len(parts) > 2 || categoryError(category) != "":
		return "", where
	case nameError(name) != "":
		return "", "skill_manage cannot create a skill named " + name + ", so it cannot be staged for approval"
	}
	if _, found := s.Find(name); found {
		return "", "a skill named " + name + " already exists, so a duplicate cannot be staged for approval"
	}
	return category, ""
}

// shownWrites formats fileWrites as unified diffs or summary lines for an approval prompt.
func shownWrites(writes []fileWrite) string {
	parts := make([]string, 0, len(writes))
	for _, w := range writes {
		label := w.owned.Name + "/" + w.owned.File
		switch {
		case w.folder && w.owned.File == "" && w.after == nil:
			parts = append(parts, "Deletes skill "+w.owned.Name+".")
		case w.folder && w.after == nil:
			parts = append(parts, "Removes directory "+w.owned.File+" from skill "+w.owned.Name+".")
		case w.folder:
			parts = append(parts, "Creates directory "+w.owned.File+" in skill "+w.owned.Name+".")
		case w.after == nil:
			parts = append(parts, "Removes "+w.owned.File+" from skill "+w.owned.Name+".")
		case !utf8.ValidString(*w.after):
			parts = append(parts, "Writes "+strs.Size(float64(len(*w.after)))+" of binary data to "+label+".")
		default:
			parts = append(parts, cmp.Or(diff.Files(strs.Deref(w.before), *w.after, label), "The contents of "+label+" are unchanged."))
		}
	}
	return strings.Join(parts, "\n\n")
}

// writeEdits converts fileWrites into tools.Edit entries for the approval UI.
func writeEdits(writes []fileWrite) []tools.Edit {
	var edits []tools.Edit
	for _, w := range writes {
		switch {
		case w.folder && w.after == nil:
			edits = append(edits, removals(w.path)...)
		case w.folder:
		default:
			edits = append(edits, tools.Edit{Path: w.path, Before: w.before, After: w.after})
		}
	}
	return merged(edits)
}

// named formats the affected skill names as an English phrase.
func named(writes []fileWrite) string {
	var names []string
	for _, w := range writes {
		if !slices.Contains(names, w.owned.Name) {
			names = append(names, w.owned.Name)
		}
	}
	if len(names) == 1 {
		return "skill " + names[0]
	}
	return "skills " + strs.And(names)
}

// ApproveFiles enforces skills.write_approval for generic file tool edits inside skill directories.
// Interactive calls prompt the user every time; unattended or unpromptable calls stage replayable ops or refuse unstageable edits.
func (s *Scope) ApproveFiles(ctx context.Context, env *tools.Env, changes []FileChange) (FilesGated, error) {
	if !skillsconfig.Approval(s.Config) || actor(ctx) == ActorUser {
		return FilesGated{}, nil
	}
	writes := s.writesOf(changes)
	ops, why := s.replayOf(writes)
	if len(ops) == 0 && why == "" {
		return FilesGated{}, nil
	}
	var gate func(ctx context.Context, gate tools.Gate) error
	platform := s.Platform
	if env != nil {
		gate, platform = env.Gate, cmp.Or(platform, env.Platform)
	}
	alone, unable, reason := nobodyAnswers(platform, gate != nil), "nobody could approve this here", ""
	switch {
	case reviewing(ctx) != nil:
		reason = "Made by a background review while unattended."
	case actor(ctx) == ActorCurator:
		reason = "Made by the curator while unattended."
	case gate == nil:
		reason = "No approval prompt was available here."
	default:
		err := gate(ctx, tools.Gate{Key: RiskWrite, Description: RiskWrite, Target: shownWrites(writes), Strict: true,
			Edits: writeEdits(writes)})
		if err == nil {
			return FilesGated{}, nil
		}
		held := false
		if reason, held = unapproved(err); !held {
			return FilesGated{Refused: true, Message: "The change to " + named(writes) + " was not approved. " + strs.Full(err.Error()) +
				" Nothing was written."}, nil
		}
		switch reason {
		case nobodyThere:
			alone = true
		case "Timed out waiting for approval.":
			unable = "timed out waiting for approval"
		default:
			unable = "nobody approved this here"
		}
	}
	if why != "" {
		return FilesGated{Refused: true, Message: "skills.write_approval is on and " + unable + ", and " + why + ". Nothing was written."}, nil
	}
	held, err := s.queued(ctx, ops, summarized(ops), reason, platform)
	if err != nil {
		return FilesGated{Refused: true, Message: "Failed to stage change for approval: " + strs.Sentence(pathError(err)) +
			" Nothing was written."}, err
	}
	return FilesGated{Held: true, Message: s.heldMessage(held.ID, alone)}, nil
}
