package skills

import (
	"cmp"
	"context"
	"errors"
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

// A change the generic file tools would make to a file: the text it holds before, nil for none, and after, nil when it goes. A folder that
// goes is one change of its path, with nothing before or after
type FileChange struct {
	Path          string
	Before, After *string
}

// Where a path lands among the profile's skills: the name skill_manage finds the skill by, its folder resolved, and the path inside it with
// slashes, empty for the folder itself
type Owned struct{ Name, Dir, File string }

// What became of generic file changes inside skills; the zero value lets them go ahead
type FilesGated struct {
	// The changes wait for the user's approval, or are refused, and nothing is written either way
	Held, Refused bool
	// What the tool answers in place of the changes
	Message string
}

// What can be held for approval of a skill's files, the one part of a sentence every refusal of other files of a skill shares
const onlyFiles = "only SKILL.md and files under references, templates, scripts and assets can be held for approval"

// The skill of the profile's skill folders a path lies in, a folder a SKILL.md is about to be made in counted as one, false for a path in
// none: the skill folders themselves, the archive and the other folders never scanned for skills hold none. The folder new skills are made
// in counts before it is there. The skill is the nearest folder above the path holding a SKILL.md, never a support folder of another skill,
// and its name is the one skill_manage finds it by, its folder's name where no name leads back to it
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

// Name skill_manage finds the skill of the folder by: its folder's name, its path in the profile's own skills folder or the name its
// SKILL.md declares, the first that leads back to the folder. Empty when none does, as for a skill another of its name comes before, and
// for a folder holding no SKILL.md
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

// One file a change inside a skill writes or removes, or a folder of it: the skill and where in it, the path as the change names it, and the
// text before and after, nil where there is none
type fileWrite struct {
	owned         Owned
	path          string
	before, after *string
	// The path is a folder
	folder bool
}

// Whether the change leaves the path as it is: the same text before and after, or nothing before or after where nothing is
func unchanged(c FileChange) bool {
	if c.Before != nil && c.After != nil {
		return *c.Before == *c.After
	}
	return c.Before == nil && c.After == nil && !fsx.Lexists(c.Path)
}

// The writes inside the profile's skills the changes make, in their order: a folder that goes counted file by file, a skill's own folder
// whole, and a file below a SKILL.md being made counted in the skill it makes, which is nearer than any skill around it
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

// The writes of one change inside a skill: a file as it is given, its text before read from the disk for a removal that gives none, a folder
// that goes as every file under it, and a skill's own folder whole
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

// The skill_manage operations that make the writes as one write, a skill they make first, and why they can't be held for approval when they
// can't, as the part of a sentence that says it. A batch takes the whole new text of a SKILL.md as a patch carrying it, its one form of a
// full rewrite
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
		return nil, "a skill folder removed together with other changes can't be held for approval as one write"
	case len(ops) > maxOps:
		return nil, fmt.Sprintf("more than %d changes to skills at once can't be held for approval as one write", maxOps)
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

// The skill_manage operation that makes one write, nil for one that leaves nothing for skill_manage to change, or why none can: a skill's
// folder goes as a delete, its SKILL.md is made as a create, rewritten as an edit or removed, a file under its support folders written or
// removed. No other file of a skill, nothing but text, and no skill another of its name comes before can be held
func (s *Scope) opOf(w fileWrite) (*Op, string) {
	o, file := w.owned, w.owned.File
	exists := fsx.IsFile(filepath.Join(o.Dir, "SKILL.md"))
	name := filepath.Base(o.Dir)
	if exists {
		if name = s.nameOf(o.Dir); name == "" {
			return nil, "the skill in " + o.Dir + " can't be held for approval, as another skill of its name comes first for skill_manage"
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
		return nil, "only text can be held for approval, and " + o.Name + "/" + file + " would hold bytes that are not text"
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

// Category skill_manage makes a new skill in the folder under, or why it makes none there: only right in the folder new skills go to or one
// category folder below it, under a name it takes that no skill has yet
func (s *Scope) creatable(dir string) (string, string) {
	base := cmp.Or(s.CreateDir(), s.Dir())
	where := "a new skill can be held for approval only where skill_manage makes skills, in " + base + " or one category folder below it"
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
		return "", "skill_manage takes no skill named " + name + ", so a new skill of that name can't be held for approval"
	}
	if _, found := s.Find(name); found {
		return "", "a skill named " + name + " already exists, so skill_manage would not make another and the new one can't be held for approval"
	}
	return category, ""
}

// The writes as the user reads them before allowing them: each file's unified diff, or what becomes of it in words
func shownWrites(writes []fileWrite) string {
	parts := make([]string, 0, len(writes))
	for _, w := range writes {
		label := w.owned.Name + "/" + w.owned.File
		switch {
		case w.folder && w.owned.File == "" && w.after == nil:
			parts = append(parts, "Deletes the skill "+w.owned.Name+".")
		case w.folder && w.after == nil:
			parts = append(parts, "Removes the folder "+w.owned.File+" from the skill "+w.owned.Name+".")
		case w.folder:
			parts = append(parts, "Makes the folder "+w.owned.File+" in the skill "+w.owned.Name+".")
		case w.after == nil:
			parts = append(parts, "Removes "+w.owned.File+" from the skill "+w.owned.Name+".")
		case !utf8.ValidString(*w.after):
			parts = append(parts, "Writes "+strs.Size(float64(len(*w.after)))+" that are not text to "+label+".")
		default:
			parts = append(parts, cmp.Or(diff.Files(strs.Deref(w.before), *w.after, label), "The text of "+label+" is unchanged."))
		}
	}
	return strings.Join(parts, "\n\n")
}

// The writes as the changes to files an approval shows beside what it asks, a folder that goes as every file under it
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

// The skills the writes change, as a sentence names them
func named(writes []fileWrite) string {
	var names []string
	for _, w := range writes {
		if !slices.Contains(names, w.owned.Name) {
			names = append(names, w.owned.Name)
		}
	}
	if len(names) == 1 {
		return "the skill " + names[0]
	}
	return "the skills " + strs.And(names)
}

// What becomes of generic file changes inside the profile's skills under skills.write_approval, which the file tools ask after their own
// guards and before they write. The zero value lets them go ahead: with the setting off, for a user's own change, for changes outside every
// skill and for changes the user allows. The agent asks the user every time, showing every change, with no answer that lets a later change
// through. A review or the curator never asks. Where nobody answers, the changes are held as the skill_manage operations that make them,
// which approving applies, the reply naming where the user reviews them and, where nobody can answer, the folder they wait in. Changes no
// operation can make are refused then. A denial refuses. An error when the changes could not be held, which refuses them too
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
		reason = "A background review made it while nobody watched."
	case actor(ctx) == ActorCurator:
		reason = "The curator made it while nobody watched."
	case gate == nil:
		reason = "Nobody could be asked where it was made."
	default:
		err := gate(ctx, tools.Gate{Key: RiskWrite, Description: RiskWrite, Target: shownWrites(writes), Strict: true,
			Edits: writeEdits(writes)})
		if err == nil {
			return FilesGated{}, nil
		}
		refusal, ok := errors.AsType[*tools.Refusal](err)
		switch {
		case ok && refusal.Outcome == "blocked":
			reason, alone = "Nobody was there to approve it.", true
		case ok && refusal.Outcome == "timeout":
			reason, unable = "Nobody answered in time.", "nobody answered in time"
		default:
			return FilesGated{Refused: true, Message: "The change to " + named(writes) + " was not approved. " + strs.Full(err.Error()) +
				" Nothing was written."}, nil
		}
	}
	if why != "" {
		return FilesGated{Refused: true, Message: "skills.write_approval is on and " + unable + ", and " + why + ". Nothing was written."}, nil
	}
	held, err := s.queued(ctx, ops, summarized(ops), reason, platform)
	if err != nil {
		return FilesGated{Refused: true, Message: "The change could not be held for approval: " + strs.Sentence(pathError(err)) +
			" Nothing was written."}, err
	}
	return FilesGated{Held: true, Message: s.heldMessage(held.ID, alone)}, nil
}
