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

// NonCoding lists non-coding skill categories demoted to names-only in coding-focused sessions.
var NonCoding = []string{"apple", "communication", "cooking", "creative", "email", "finance", "gaming", "gifs", "health", "media", "music", "note-taking", "productivity", "shopping", "smart-home", "social-media", "travel", "yuanbao"}

// Tool names for listing, viewing, and managing skills.
const (
	ListTool   = "skills_list"
	ViewTool   = "skill_view"
	ManageTool = "skill_manage"
)

// Tools lists all skill tool names; offering any enables the skill index.
var Tools = []string{ListTool, ViewTool, ManageTool}

// IndexOptions configures system prompt skill index rendering.
type IndexOptions struct {
	Demoted map[string]bool
	OneShot bool
	Basic   []string
}

// indexesKept caps the number of cached indexes in the LRU memo.
const indexesKept = 32

// indexed holds a rendered skill index block and its host-dependent visibility gates.
type indexed struct {
	block, note string
	// Host-gated skills and their evaluated visibility state.
	gated []gate
}

type gate struct {
	fm Frontmatter
	ok bool
}

// indexMemo caches rendered skill indexes in LRU order.
type indexMemo struct {
	// Registry generation when entries were cached, invalidated on Forget.
	generation uint64
	order      []string
	built      map[string]indexed
}

// rootFiles pairs a skill root with its unquarantined SKILL.md paths.
type rootFiles struct {
	root
	files []string
}

const oneShotGuidance = "## Skills\n" +
	"Scan the skills below and load a skill with skill_view(name) only when it contains domain knowledge you are missing " +
	"for THIS task (an API, a tool's commands, a project's conventions). Do not load general process skills " +
	"(testing, debugging, review methodology) for work you already know how to do.\n"

// row represents a single entry in the skill index.
type row struct{ name, description string }

// indexCategory derives the index category path from a root-relative SKILL.md path.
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

// indexFiles returns existing skill roots and their unquarantined SKILL.md paths in precedence order.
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

// indexEntries scans roots into resolved entries and collects host-gated skills.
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

// pluginRows returns index rows for enabled, compatible, non-manual plugin skills.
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

// IndexNaming seeds built-in skills and builds the system prompt skill index if skill tools are offered.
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

// Index builds or returns a cached system prompt skill index, returning empty if no skills are listable.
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

// indexMark hashes all inputs affecting the skill index, returning false if any skill file is unsettled.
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
	field(h, "locks", s.lockMark())
	for _, r := range plugins {
		field(h, "plugin", r.name, r.description)
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// field writes a length-prefixed field into the cache key hash to prevent delimiter collisions.
func field(h hash.Hash, name string, parts ...string) {
	fmt.Fprintf(h, "%d:%s;%d", len(name), name, len(parts))
	for _, part := range parts {
		fmt.Fprintf(h, ";%d:%s", len(part), part)
	}
	h.Write([]byte{'\n'})
}

// gatesHold reports whether all host-gated skills still evaluate to the same visibility.
func (s *Scope) gatesHold(gated []gate) bool {
	for _, g := range gated {
		if s.compatible(g.fm) != g.ok {
			return false
		}
	}
	return true
}

// recallIndex looks up a cached index by mark and updates its LRU position.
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

// keepIndex stores a built index unless Forget was called, evicting the least recently used entry past indexesKept.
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

// listIndex builds the categorized index block and footer notes from roots and plugin rows.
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

// render formats the categorized <available_skills> block and any demotion or collision notes.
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
		note += "\n(A copy of " + strings.Join(unloadable, ", ") + " is not listed: it shares both its name and its path with a different skill in the same skills directory tier (e.g. another external_dirs entry), so skill_view cannot load it. Rename either copy.)"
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

// text wraps the index block with full or one-shot loading guidance.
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

// setOf returns a boolean set containing all keys from m.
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

// rowName extracts the skill name from an index line before ": ".
func rowName(line string) string {
	stripped := strings.TrimSpace(line)
	if len(stripped) < 2 {
		return ""
	}
	name, _, _ := strings.Cut(stripped[2:], ": ")
	return strings.TrimSpace(name)
}

// listing parses the <available_skills> block in prompt into a map of skill name to index line.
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

// delta tracks skill names added and removed in a change note.
type delta struct{ added, removed map[string]bool }

// changeNote formats a mid-conversation note describing added and removed skills.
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

// readNote parses added and removed skill names from a change note.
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

// Unnoted strips the trailing skill-change note from a user message.
func Unnoted(text string) string {
	if at := strings.LastIndex(text, "\n\n"+notePrefix); at >= 0 {
		return text[:at]
	}
	return text
}

// Changes returns a skill-change note for the next turn if available skills changed since the system prompt and prior user notes.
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
