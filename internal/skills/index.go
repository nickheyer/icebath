package skills

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Categories outside coding, which a session in a code project with the coding focus posture lists by name only
var NonCoding = []string{"apple", "communication", "cooking", "creative", "email", "finance", "gaming", "gifs", "health", "media", "music", "note-taking", "productivity", "shopping", "smart-home", "social-media", "travel", "yuanbao"}

// Names of the tools that list, read and change skills
const (
	ListTool   = "skills_list"
	ViewTool   = "skill_view"
	ManageTool = "skill_manage"
)

// Tools of skills, whose presence offers the index
var Tools = []string{ListTool, ViewTool, ManageTool}

// What the index is built for besides the scope: categories listed by name only, whether the session answers one query and ends, and the
// offered tools whose definition sets Basic, in the order offered, which the index names as the first resort a skill still beats
type IndexOptions struct {
	Demoted map[string]bool
	OneShot bool
	Basic   []string
}

// Most indexes the host keeps, the least recently used dropped first
const indexesKept = 32

// The part of an index read from the skill folders: its list and the notes after it, none when no skill is listed
type indexed struct {
	block, note string
	// Skills whose offering a fact of this machine decides, such as an app they require, with whether each could be offered then
	gated []gate
}

type gate struct {
	fm Frontmatter
	ok bool
}

// Indexes the host built, by the mark of what each was read from, the least recently used first
type indexMemo struct {
	// Generation of the host the indexes were built in, so a Forget since drops them
	generation uint64
	order      []string
	built      map[string]indexed
}

// SKILL.md files of a root the index reads, a trusted project's without those held back
type rootFiles struct {
	root
	files []string
}

const oneShotGuidance = "## Skills\n" +
	"Scan the skills below and load a skill with skill_view(name) only when it carries domain knowledge you lack " +
	"for THIS task (an API, a tool's commands, a project's conventions). Do not load general process skills " +
	"(testing, debugging, review methodology) for work you already know how to do.\n"

// One row of the index
type row struct{ name, description string }

// Category of a skill in the index: the folders above its own within its root, general for one at the root
func indexCategory(rel string) string {
	parts := strings.Split(rel, "/")
	switch {
	case len(parts) > 2:
		return strings.Join(parts[:len(parts)-2], "/")
	case len(parts) == 2:
		return parts[0]
	}
	return "general"
}

// The SKILL.md files of every root that exists, in precedence order
func (s *Scope) indexFiles() []rootFiles {
	var out []rootFiles
	for _, r := range s.roots(true) {
		if !fsx.Exists(r.dir) {
			continue
		}
		files := skillFiles(r.dir)
		if r.tier == TierProject {
			files = s.unquarantined(files)
		}
		out = append(out, rootFiles{r, files})
	}
	return out
}

// Entries of the index: every skill of the roots resolved as a lookup resolves it, visible when it can be offered here, its
// conditions let it show, it is not disabled by its folder's name and it is not kept for slash commands alone. And the skills whose
// offering a fact of this machine decides
func (s *Scope) indexEntries(roots []rootFiles, disabled map[string]bool) ([]Entry, []gate) {
	width := IndexWidth(s.Config)
	var scanned []Entry
	var gated []gate
	for _, r := range roots {
		for _, skillMD := range r.files {
			rel, err := filepath.Rel(r.dir, skillMD)
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			rel = filepath.ToSlash(rel)
			fm := Frontmatter{}
			description := ""
			compatible := true
			if file, ok := readSkill(skillMD); ok && file.strict {
				fm = file.fm
				description = clip(fm.Description(), width)
				compatible = s.compatible(fm)
				if len(list(fm["requires_apps"])) > 0 || len(list(fm["environments"])) > 0 {
					gated = append(gated, gate{fm, compatible})
				}
			}
			folder := filepath.Base(filepath.Dir(skillMD))
			name := folder
			if v, ok := fm["name"]; ok && config.Truthy(v) {
				name = text(v)
			}
			scanned = append(scanned, Entry{
				Name:        name,
				Description: description,
				Category:    indexCategory(rel),
				Tier:        r.tier,
				Root:        r.dir,
				Path:        skillMD,
				Rel:         filepath.ToSlash(filepath.Dir(rel)),
				Visible:     compatible && !disabled[folder] && s.shows(fm.conditions()) && !fm.Manual(),
				Frontmatter: fm,
			})
		}
	}
	return s.resolveEntries(scanned), gated
}

// Namespaced skills the index lists: enabled, offerable here, their conditions letting them show, not kept for slash commands alone
func (s *Scope) pluginRows(disabled map[string]bool) []row {
	width := IndexWidth(s.Config)
	var out []row
	for _, p := range s.Plugins() {
		if disabled[p.Qualified()] || !s.compatible(p.Frontmatter) || !s.shows(p.Frontmatter.conditions()) || p.Frontmatter.Manual() {
			continue
		}
		description := clip(strings.TrimSpace(p.Description), width)
		out = append(out, row{p.Qualified(), description})
	}
	return out
}

// The skills index of a turn's system prompt naming the basic tools given as the first resort a skill still beats, the profile's built in
// skills synced first. None when no tool of skills is offered
func (r *Registry) IndexNaming(ctx context.Context, env *prompt.Env, basic []string) (string, error) {
	if !offering(env) {
		return "", nil
	}
	s := r.Turn(env)
	if err := s.Seed(ctx); err != nil {
		return "", err
	}
	opts := options(env)
	opts.Basic = basic
	return s.Index(ctx, opts), nil
}

// The skills index of the system prompt, none when no skill can be listed. Its list is built once for what it is read from, kept by the
// host until a skill file, a root, a setting, the surface, the tools or a namespaced skill it reads changes, or until a fact of this machine
// that decides whether a skill can be offered does
func (s *Scope) Index(ctx context.Context, opts IndexOptions) string {
	disabled := s.Disabled()
	roots := s.indexFiles()
	plugins := s.pluginRows(disabled)
	st := s.registry.shared()
	mark, settled := s.indexMark(roots, disabled, opts.Demoted, plugins)
	var built indexed
	found, generation := false, uint64(0)
	if settled {
		built, found, generation = st.recallIndex(mark)
	}
	if !found || !s.gatesHold(built.gated) {
		built = s.listIndex(roots, disabled, plugins, opts.Demoted)
		if settled {
			st.keepIndex(mark, generation, built)
		}
	}
	return built.text(opts)
}

// Mark of what the index reads: the profile's folder, every root with the version of each skill file it holds, the width of a description,
// the surface, the tools and toolsets offered, the disabled names, the categories listed by name only and the namespaced rows. false while
// a skill file changed a moment ago, since a change right after may keep its version
func (s *Scope) indexMark(roots []rootFiles, disabled, demoted map[string]bool, plugins []row) (string, bool) {
	h := sha256.New()
	field(h, "dir", s.Dir())
	field(h, "width", strconv.Itoa(IndexWidth(s.Config)))
	field(h, "platform", s.Platform)
	for _, r := range roots {
		field(h, "root", strconv.Itoa(r.tier), r.dir)
		for _, file := range r.files {
			version, settled := fsx.Settled(file)
			if !settled {
				return "", false
			}
			field(h, "file", file, version)
		}
	}
	if s.Tools == nil && s.Toolsets == nil {
		field(h, "tools unknown")
	} else {
		field(h, "tools", sorted(s.Tools)...)
		field(h, "toolsets", sorted(s.Toolsets)...)
	}
	field(h, "disabled", sorted(disabled)...)
	field(h, "demoted", sorted(demoted)...)
	for _, r := range plugins {
		field(h, "plugin", r.name, r.description)
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// Writes a field of a mark, each part by its length, so no text of one part reads as another
func field(h hash.Hash, name string, parts ...string) {
	fmt.Fprintf(h, "%d:%s;%d", len(name), name, len(parts))
	for _, part := range parts {
		fmt.Fprintf(h, ";%d:%s", len(part), part)
	}
	h.Write([]byte{'\n'})
}

// Whether every skill whose offering a fact of this machine decides can still be offered as it could when the index was built
func (s *Scope) gatesHold(gated []gate) bool {
	for _, g := range gated {
		if s.compatible(g.fm) != g.ok {
			return false
		}
	}
	return true
}

// The index kept under the mark, and the generation a build that replaces it begins in. false when none is kept or the skill folders were
// forgotten since it was built
func (st *state) recallIndex(mark string) (indexed, bool, uint64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	m := &st.indexes
	if m.generation != st.generation {
		*m = indexMemo{generation: st.generation}
	}
	built, ok := m.built[mark]
	if ok {
		m.order = append(slices.DeleteFunc(m.order, func(k string) bool { return k == mark }), mark)
	}
	return built, ok, st.generation
}

// Keeps an index built under its mark unless the skill folders were forgotten since the build began, the least recently used dropped
// past indexesKept
func (st *state) keepIndex(mark string, generation uint64, built indexed) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.generation != generation {
		return
	}
	m := &st.indexes
	if m.generation != st.generation {
		*m = indexMemo{generation: st.generation}
	}
	if m.built == nil {
		m.built = map[string]indexed{}
	}
	if _, ok := m.built[mark]; ok {
		m.order = slices.DeleteFunc(m.order, func(k string) bool { return k == mark })
	}
	m.built[mark] = built
	m.order = append(m.order, mark)
	for len(m.order) > indexesKept {
		delete(m.built, m.order[0])
		m.order = slices.Delete(m.order, 0, 1)
	}
}

// The list of the index and the notes after it, from the skills of the roots and the namespaced rows
func (s *Scope) listIndex(roots []rootFiles, disabled map[string]bool, plugins []row, demoted map[string]bool) indexed {
	entries, gated := s.indexEntries(roots, disabled)
	byCategory := map[string][]row{}
	listed := map[string]bool{}
	var unloadable []string
	for _, e := range entries {
		if !e.Visible || e.Status == Shadowed || disabled[e.Name] || e.Load != "" && disabled[e.Load] {
			continue
		}
		if e.Load == "" {
			if !slices.Contains(unloadable, e.Name) {
				unloadable = append(unloadable, e.Name)
			}
			continue
		}
		description := e.Description
		if e.Tier == TierProject {
			description = strings.TrimSpace("[project] " + description)
		}
		category := cmp.Or(e.Category, "general")
		byCategory[category] = append(byCategory[category], row{e.Load, description})
		listed[e.Load] = true
	}
	for _, r := range plugins {
		if !listed[r.name] {
			listed[r.name] = true
			byCategory["plugin"] = append(byCategory["plugin"], r)
		}
	}
	slices.Sort(unloadable)
	block, note := render(byCategory, demoted, unloadable)
	return indexed{block: block, note: note, gated: gated}
}

// The list of the index, each category's skills with their descriptions, a demoted category's by name only, and the notes after it. None
// when no skill is listed
func render(byCategory map[string][]row, demotedTop map[string]bool, unloadable []string) (string, string) {
	if len(byCategory) == 0 {
		return "", ""
	}
	demoted := map[string]bool{}
	for category := range byCategory {
		top, _, _ := strings.Cut(category, "/")
		if demotedTop[top] {
			demoted[category] = true
		}
	}
	note := ""
	if len(demoted) > 0 {
		note = "\n(Categories marked [names only] are outside the current coding context, so their descriptions are omitted. The skills work normally and load with skill_view(name) as usual.)"
	}
	if len(unloadable) > 0 {
		note += "\n(A copy of " + strings.Join(unloadable, ", ") + " is not listed: it shares both its name and its path with a different skill in the same skills directory tier (e.g. another external_dirs entry), so skill_view cannot load it. Rename one.)"
	}
	var lines []string
	for _, category := range sorted(setOf(byCategory)) {
		rows := byCategory[category]
		if demoted[category] {
			names := map[string]bool{}
			for _, r := range rows {
				names[r.name] = true
			}
			lines = append(lines, "  "+category+" [names only]: "+strings.Join(sorted(names), ", "))
			continue
		}
		slices.SortStableFunc(rows, func(a, b row) int { return cmp.Compare(a.name, b.name) })
		rows = slices.CompactFunc(rows, func(a, b row) bool { return a.name == b.name })
		indent := "    "
		if len(rows) == 1 {
			indent = "  "
		} else {
			lines = append(lines, "  "+category+":")
		}
		for _, r := range rows {
			if r.description != "" {
				lines = append(lines, indent+"- "+r.name+": "+r.description)
			} else {
				lines = append(lines, indent+"- "+r.name)
			}
		}
	}
	return "<available_skills>\n" + strings.Join(lines, "\n") + "\n</available_skills>", note
}

// The index text: the guidance to load skills around the list, naming the basic tools a skill still beats, or the shorter guidance of a
// session that answers one query. None when no skill is listed
func (b indexed) text(opts IndexOptions) string {
	if b.block == "" {
		return ""
	}
	if opts.OneShot {
		return oneShotGuidance + "\n" + b.block + b.note
	}
	basic := "basic tools"
	if len(opts.Basic) > 0 {
		basic += " like " + strings.Join(opts.Basic, " or ")
	}
	return "## Skills\n" +
		"Before replying, scan the skills below. If a skill matches or is even partially relevant to your " +
		"task, you MUST load it with skill_view(name) and follow its instructions. Err on the side of " +
		"loading: extra context is always better than missing critical steps, pitfalls, " +
		"or established workflows. Skills contain specialized knowledge (API endpoints, tool-specific " +
		"commands, and proven workflows) that outperforms general-purpose approaches. Load the skill " +
		"even if you think you could handle the task with " + basic + ". " +
		"Skills also encode the user's preferred approach, conventions, and quality standards for tasks like " +
		"code review, planning, and testing. Load them even for tasks you already know how to do, because " +
		"the skill defines how it should be done here.\n" +
		"If a skill has issues, fix it with skill_manage(action='patch').\n" +
		"After difficult/iterative tasks, offer to save as a skill. If a skill you loaded was missing steps, " +
		"had wrong commands, or needed pitfalls you discovered, update it before finishing.\n\n" +
		b.block + "\n\nOnly proceed without loading a skill if genuinely none are relevant to the task." + b.note
}

// Keys of a map as a set
func setOf[V any](m map[string]V) map[string]bool {
	out := make(map[string]bool, len(m))
	for key := range m {
		out[key] = true
	}
	return out
}

const (
	notePrefix  = "[System: The skills available in this conversation changed after its system prompt was built."
	addedHead   = "Now available (load with skill_view(name) when relevant, like the skills listed in the system prompt):"
	removedHead = "No longer available:"
	accurate    = " The skills listed in the system prompt are accurate again. Earlier skill-change notes are superseded."
	addedIndent = "    - "
)

var (
	indexBlock = regexp.MustCompile(`(?s)<available_skills>\n?(.*?)</available_skills>`)
	namesOnly  = regexp.MustCompile(`\[names only\]:[` + spaceClass + `]*(.+)$`)
)

// Name of an index row, the part before ": " so a qualified name stays whole
func rowName(line string) string {
	stripped := strings.TrimSpace(line)
	if len(stripped) < 2 {
		return ""
	}
	name, _, _ := strings.Cut(stripped[2:], ": ")
	return strings.TrimSpace(name)
}

// Row of every skill the index in a prompt lists, by name. One listed by name only maps to nothing
func listing(prompt string) map[string]string {
	out := map[string]string{}
	m := indexBlock.FindStringSubmatch(prompt)
	if m == nil {
		return out
	}
	for _, line := range strings.Split(m[1], "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "- ") {
			if name := rowName(line); name != "" {
				if _, seen := out[name]; !seen {
					out[name] = strings.TrimRightFunc(line, unicode.IsSpace)
				}
				continue
			}
		}
		if names := namesOnly.FindStringSubmatch(line); names != nil {
			for _, name := range strings.Split(names[1], ",") {
				if name = strings.TrimSpace(name); name != "" {
					if _, seen := out[name]; !seen {
						out[name] = ""
					}
				}
			}
		}
	}
	return out
}

// Names a change note added and removed
type delta struct{ added, removed map[string]bool }

// Note telling the model how the skills differ from those its prompt lists
func changeNote(added map[string]string, removed map[string]bool) string {
	if len(added) == 0 && len(removed) == 0 {
		return notePrefix + accurate + "]"
	}
	parts := []string{notePrefix}
	if len(added) > 0 {
		parts = append(parts, addedHead)
		for _, name := range sorted(setOf(added)) {
			line := strings.TrimLeftFunc(added[name], unicode.IsSpace)
			if line == "" {
				line = "- " + name
			}
			parts = append(parts, addedIndent+line[2:])
		}
	}
	if len(removed) > 0 {
		parts = append(parts, removedHead+" "+strings.Join(sorted(removed), ", "))
	}
	return strings.Join(parts, "\n") + "]"
}

// Names a note added and removed, read back from its text after the prefix
func readNote(note string) delta {
	lines := strings.Split(note, "\n")
	d := delta{added: map[string]bool{}, removed: map[string]bool{}}
	if len(lines) > 1 && lines[1] == addedHead {
		for _, line := range lines[2:] {
			if !strings.HasPrefix(line, addedIndent) {
				break
			}
			d.added[rowName(strings.TrimSuffix(line, "]"))] = true
		}
	}
	for _, line := range lines[1:] {
		if tail, ok := strings.CutPrefix(line, removedHead); ok {
			for _, name := range strings.Split(strings.TrimSuffix(tail, "]"), ",") {
				if name = strings.TrimSpace(name); name != "" {
					d.removed[name] = true
				}
			}
			break
		}
	}
	return d
}

// Text of a message without the note of skill changes a turn added to it
func Unnoted(text string) string {
	if at := strings.LastIndex(text, "\n\n"+notePrefix); at >= 0 {
		return text[:at]
	}
	return text
}

// A note for the next turn when the skills the scope can load differ from those the session's prompt lists by something the model
// was not told yet, in the newest note of its user messages. None when there is nothing new to tell. The prompt keeps the index it was
// built with, so its cache holds
func (s *Scope) Changes(ctx context.Context, prompt string, opts IndexOptions, history []string) string {
	stored := listing(prompt)
	if len(stored) == 0 {
		return ""
	}
	now := listing(s.Index(ctx, opts))
	told := delta{added: map[string]bool{}, removed: map[string]bool{}}
	for _, text := range slices.Backward(history) {
		if at := strings.LastIndex(text, notePrefix); at >= 0 {
			told = readNote(text[at+len(notePrefix):])
			break
		}
	}
	believed := setOf(stored)
	for name := range told.added {
		believed[name] = true
	}
	for name := range told.removed {
		delete(believed, name)
	}
	if len(believed) == len(now) && !slices.ContainsFunc(sorted(setOf(now)), func(name string) bool { return !believed[name] }) {
		return ""
	}
	added, removed := map[string]string{}, map[string]bool{}
	for name, line := range now {
		if _, ok := stored[name]; !ok {
			added[name] = line
		}
	}
	for name := range stored {
		if _, ok := now[name]; !ok {
			removed[name] = true
		}
	}
	return changeNote(added, removed)
}
