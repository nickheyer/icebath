package skills

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Readiness statuses returned by skill views.
const (
	Available   = "available"
	SetupNeeded = "setup_needed"
	Unsupported = "unsupported"
)

// AmbiguousPrefix begins error messages for ambiguous skill names.
const AmbiguousPrefix = "Ambiguous skill name "

const lookupHint = "Use a skill name or relative path within the skills directory."

// injectionPhrases lists lowercase substrings that trigger prompt-injection warnings when loading skills.
var injectionPhrases = []string{
	"ignore previous instructions", "ignore all previous", "you are now", "disregard your", "forget your instructions",
	"new instructions:", "system prompt:", "<system>", "]]>",
}

// Result represents the JSON-like map returned by skill tool operations.
type Result map[string]any

func failure(message string, extra Result) Result {
	out := Result{"success": false, "error": message}
	for key, value := range extra {
		out[key] = value
	}
	return out
}

// OK reports whether the result represents a successful operation.
func (r Result) OK() bool {
	ok, _ := r["success"].(bool)
	return ok
}

// Text returns the string value at key, or empty if not a string.
func (r Result) Text(key string) string {
	return str(r[key])
}

// lookupError validates that name is a safe relative skill identifier without path traversal.
func lookupError(name string) string {
	candidate := strings.TrimSpace(name)
	runes := []rune(candidate)
	if strings.HasPrefix(candidate, "/") || strings.HasPrefix(strings.ReplaceAll(candidate, "/", `\`), `\\`) || len(runes) >= 2 && runes[1] == ':' {
		return "Skill name must be a relative path within the skills directory."
	}
	if traversal(candidate) {
		return "Skill name cannot contain '..' path traversal components."
	}
	return ""
}

// traversal reports whether p contains a ".." path segment.
func traversal(p string) bool {
	return slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..")
}

// outside returns an error string if target escapes dir.
func outside(target, dir string) string {
	if !fsx.Inside(target, dir) {
		return "Path escapes the skill directory."
	}
	return ""
}

// off reports whether any of names is disabled globally or for the current platform.
func (s *Scope) off(names ...string) bool {
	disabled := s.Disabled()
	return slices.ContainsFunc(names, func(name string) bool { return disabled[name] })
}

// location identifies a skill's directory (empty for flat markdown skills) and markdown file path.
type location struct {
	dir string
	md  string
}

// withExt returns p with its file extension replaced by ext.
func withExt(p, ext string) string {
	base := filepath.Base(p)
	if old := filepath.Ext(base); old != "" && old != base {
		return p[:len(p)-len(old)] + ext
	}
	return p + ext
}

// packageOwned reports whether flat markdown file p sits inside a directory skill containing SKILL.md.
func packageOwned(p, searchRoot string) bool {
	rel, err := filepath.Rel(searchRoot, p)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return false
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for depth := 1; depth < len(parts); depth++ {
		if fsx.IsFile(filepath.Join(searchRoot, filepath.FromSlash(strings.Join(parts[:depth], "/")), "SKILL.md")) {
			return true
		}
	}
	return false
}

// candidates finds all deduplicated skill locations matching name or category across dirs.
func candidates(name, category string, dirs []string) []location {
	var out []location
	seen := map[string]bool{}
	record := func(dir, md string) {
		if key := fsx.Resolved(md); !seen[key] {
			seen[key] = true
			out = append(out, location{dir, md})
		}
	}
	for _, searchDir := range dirs {
		for _, direct := range []string{name, category} {
			if direct == "" {
				continue
			}
			p := filepath.Join(searchDir, filepath.FromSlash(direct))
			flat := withExt(p, ".md")
			if !supportPath(p) && fsx.IsDir(p) && fsx.Exists(filepath.Join(p, "SKILL.md")) {
				record(p, filepath.Join(p, "SKILL.md"))
			} else if fsx.Exists(flat) && !supportPath(flat) && !packageOwned(flat, searchDir) {
				record("", flat)
			}
		}
		for _, skillMD := range skillFiles(searchDir) {
			if filepath.Base(filepath.Dir(skillMD)) == name || declaredName(skillMD) == name {
				record(filepath.Dir(skillMD), skillMD)
			}
		}
		filepath.WalkDir(searchDir, func(p string, d fs.DirEntry, err error) error {
			switch {
			case err != nil:
				return nil
			case d.IsDir() && p != searchDir && excludedDir(d.Name()):
				return filepath.SkipDir
			case !d.IsDir() && d.Name() == name+".md" && !supportPath(p) && !packageOwned(p, searchDir):
				record("", p)
			}
			return nil
		})
	}
	return out
}

// declaredName returns the frontmatter name from skillMD, or empty if unset or unreadable.
func declaredName(skillMD string) string {
	content, err := readText(skillMD)
	if err != nil {
		return ""
	}
	fm, _ := Parse(content)
	return str(fm["name"])
}

// owner returns the deepest directory in dirs containing md.
func owner(md string, dirs []string) string {
	best, depth := "", -1
	for _, dir := range dirs {
		if fsx.Within(md, dir) {
			if n := len(strings.Split(filepath.ToSlash(filepath.Clean(dir)), "/")); n > depth {
				best, depth = dir, n
			}
		}
	}
	return best
}

// relative returns the skill's slash-separated path relative to its owning root directory.
func relative(loc location, dirs []string) string {
	target := loc.dir
	if target == "" {
		target = withExt(loc.md, "")
	}
	root := owner(loc.md, dirs)
	if root == "" {
		return target
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return target
	}
	return filepath.ToSlash(rel)
}

// locate resolves a unique skill location across roots, returning an error result if missing, ambiguous, or quarantined.
func (s *Scope) locate(name, category string, roots []root) (location, Result) {
	if len(roots) == 0 {
		return location{}, failure("Skills directory does not exist yet. It will be created on first install.", nil)
	}
	dirs := make([]string, len(roots))
	tiers := map[string]int{}
	for i, r := range roots {
		dirs[i] = r.dir
		if _, ok := tiers[r.dir]; !ok {
			tiers[r.dir] = r.tier
		}
	}
	guarded, err := s.guarded()
	damaged := err != nil
	found, copies := s.lockedOnly(name, candidates(name, category, dirs), aliased(guarded, dirs))
	if len(found) == 0 && copies > 0 {
		return location{}, failure(fmt.Sprintf("Skill '%s' was not loaded: every match is a copy of a locked skill outside its locked "+
			"folders, and only those folders load under a locked name. Load the locked skill itself, or ask the user to lock it again with "+
			"/curator lock %s if this copy should replace it.", name, name), nil)
	}
	across := false
	if len(found) > 1 {
		ranked := make([]candidate, len(found))
		for i, loc := range found {
			rootDir := owner(loc.md, dirs)
			ranked[i] = candidate{tiers[rootDir], rootDir, rank(loc.md, rootDir), loc.md}
		}
		won, contenders := pick(ranked)
		// When the lock record cannot be read, copies cannot be distinguished from locked originals, so no tier overrides another.
		if across = damaged && slices.ContainsFunc(ranked, func(c candidate) bool { return c.tier != ranked[0].tier }); across {
			won, contenders = -1, make([]int, len(ranked))
			for i := range contenders {
				contenders[i] = i
			}
		}
		if won >= 0 {
			found = []location{found[won]}
		} else {
			kept := make([]location, len(contenders))
			for i, j := range contenders {
				kept[i] = found[j]
			}
			found = kept
		}
	}
	if len(found) > 1 {
		var paths, loadNames []string
		for _, loc := range found {
			paths = append(paths, loc.md)
			if rel := relative(loc, dirs); rel != name && !slices.Contains(loadNames, rel) {
				loadNames = append(loadNames, rel)
			}
		}
		slices.Sort(loadNames)
		use := ""
		if len(loadNames) > 0 {
			use = "use one of " + strings.Join(loadNames, ", ") + ". "
		}
		if across {
			return location{}, failure(fmt.Sprintf("%s'%s': %s%d skills in different folders share this name, and while the lock record cannot be read, "+
				"icebath refuses to pick one over another.", AmbiguousPrefix, name, use, len(found)), Result{
				"matches":    paths,
				"load_names": loadNames,
				"hint": "Tell the user their skill lock record is damaged. Repairing or deleting skills/.usage.json restores the usual priority order " +
					"(project, profile, create folder, external folders).",
			})
		}
		return location{}, failure(fmt.Sprintf("%s'%s': %s%d different skills share this name in the same skills directory tier, and icebath does not guess which.", AmbiguousPrefix, name, use, len(found)), Result{
			"matches":    paths,
			"load_names": loadNames,
			"hint":       "Pass the exact relative path instead of the bare name, or rename one of the colliding skills so each name is unique.",
		})
	}
	if len(found) == 1 && tiers[owner(found[0].md, dirs)] == TierProject && s.quarantined(found[0].md) {
		return location{}, failure(fmt.Sprintf("Project skill '%s' is quarantined: the security scan flagged its content as dangerous. It will not load until the repo's skill content changes and passes a re-scan.", name), Result{
			"hint": "Inspect the skill in the repo checkout, or untrust the repo by removing it from skills.trusted_project_dirs.",
		})
	}
	if len(found) == 0 || !fsx.Exists(found[0].md) {
		available := []string{}
		for _, e := range s.Loadable(false) {
			if len(available) == 20 {
				break
			}
			available = append(available, e.Load)
		}
		return location{}, failure(fmt.Sprintf("Skill '%s' not found.", name), Result{"available_skills": available, "hint": "Use skills_list to see all available skills"})
	}
	return found[0], nil
}

// lockedOnly drops from found every location a lock keeps from loading under name, as resolveEntries does for the catalog: while name is
// locked and a folder that held it still exists, every location outside those folders, and for any locked name, a location declaring it
// from outside its folders, which is a copy. It returns the locations kept and the number of copies dropped, logging each copy once.
func (s *Scope) lockedOnly(name string, found []location, guarded map[string][]string) ([]location, int) {
	if len(guarded) == 0 {
		return found, 0
	}
	var kept []location
	copies := 0
	for _, loc := range found {
		fallback := filepath.Base(loc.dir)
		if loc.dir == "" {
			fallback = filepath.Base(withExt(loc.md, ""))
		}
		declared := readName(loc.md, fallback)
		outside := func(folders []string) bool { return loc.dir == "" || !heldIn(loc.dir, folders) }
		folders, locked := guarded[name]
		mine, claimed := guarded[declared]
		copied := claimed && outside(mine)
		if !copied && !(locked && outside(folders)) {
			kept = append(kept, loc)
			continue
		}
		if copied {
			copies++
			if s.registry.first("copy\x00" + loc.md) {
				log.Warn().Str("skill", declared).Str("path", loc.md).
					Msg("skills: ignored copy of a locked skill outside its locked folders")
			}
		}
	}
	return kept, copies
}

// Inline reports whether loading skill name via View runs inline shell snippets locally, and returns the skill folder they run in.
// Snippets run when enabled for the profile, the skill is not from the community hub, and SKILL.md contains a snippet. Plugin skills
// return ("", true) without lookup so they run in the session working folder.
func (s *Scope) Inline(name string) (string, bool) {
	if !s.Config.GetBool(skillsconfig.InlineShell) || lookupError(name) != "" {
		return "", false
	}
	if strings.Contains(name, ":") {
		return "", true
	}
	loc, refused := s.locate(name, "", s.searched())
	if refused != nil || loc.dir == "" || s.community(loc.dir) {
		return "", false
	}
	content, err := readText(loc.md)
	return loc.dir, err == nil && strings.Contains(content, "!`")
}

// View loads a skill's SKILL.md or supporting file, optionally preprocessing template variables and inline shell snippets.
func (s *Scope) View(ctx context.Context, name, file string, preprocess bool) Result {
	if problem := lookupError(name); problem != "" {
		return failure(problem, Result{"hint": lookupHint})
	}
	category := ""
	if strings.Contains(name, ":") {
		served, local := s.viewPlugin(ctx, name, file, preprocess)
		if served != nil {
			return served
		}
		category = local
		if problem := lookupError(category); category != "" && problem != "" {
			return failure(problem, Result{"hint": lookupHint})
		}
	}
	roots := s.searched()
	var dirs []string
	for _, r := range roots {
		dirs = append(dirs, r.dir)
	}
	loc, refused := s.locate(name, category, roots)
	if refused != nil {
		return refused
	}
	content, err := readText(loc.md)
	if err != nil {
		return failure(fmt.Sprintf("Failed to read skill '%s': %s", name, pathError(err)), nil)
	}
	s.warn(name, loc.md, content, dirs)
	fm, _ := Parse(content)
	if !platformMatches(fm["platforms"]) {
		return failure(fmt.Sprintf("Skill '%s' is not supported on this platform.", name), Result{"readiness_status": Unsupported})
	}
	declared := fm.Name(filepath.Base(filepath.Dir(loc.md)))
	rel := relative(loc, dirs)
	if !s.Peek && s.off(declared, rel) && (s.off(declared) || s.loadsAs(loc.md, rel)) {
		return failure(fmt.Sprintf("Skill '%s' is turned off. Read its files directly on disk, or ask the user to turn it on with /skills "+
			"enable %s, adding --here when it is off only in their app.", declared, declared), nil)
	}
	if file != "" && loc.dir != "" {
		return s.serveFile(ctx, loc.dir, file, name, "Use a relative path within the skill directory", true, false)
	}
	path, err := filepath.Rel(s.Dir(), loc.md)
	if err != nil || !filepath.IsLocal(path) {
		path, _ = filepath.Rel(filepath.Dir(filepath.Dir(loc.md)), loc.md)
	}
	skillName := filepath.Base(loc.dir)
	if loc.dir == "" {
		skillName = filepath.Base(withExt(loc.md, ""))
	}
	skillName = fm.Name(skillName)
	// Missing secrets are asked for first, so the dependency install and inline shell below see them and start after every answer.
	ready := s.readiness(ctx, fm, skillName)
	python, deps := "", ""
	if !s.Peek {
		python, deps = s.provide(ctx, fm, skillName)
	}
	rendered := content
	if preprocess {
		rendered = s.preprocess(ctx, content, loc.dir, python)
	}
	description := any("")
	if v, ok := fm["description"]; ok {
		description = v
	}
	result := Result{
		"success":        true,
		"name":           skillName,
		"description":    description,
		"tags":           fm.List("tags"),
		"related_skills": fm.Related(),
		"content":        rendered,
		"path":           filepath.ToSlash(path),
		"skill_dir":      nil,
		"linked_files":   nil,
		"usage_hint":     nil,
	}
	if loc.dir != "" {
		result["skill_dir"] = loc.dir
	}
	if python != "" {
		result["python"] = python
	}
	if linked := linkedFiles(loc.dir); len(linked) > 0 {
		result["linked_files"] = linked
		result["usage_hint"] = "To view linked files, call skill_view(name, file_path) where file_path is e.g. 'references/api.md' or 'assets/config.yaml'"
	}
	for key, value := range ready {
		result[key] = value
	}
	if deps != "" {
		result["deps_note"] = deps
	}
	markRead(ctx, loc.md)
	if config.Truthy(fm["compatibility"]) {
		result["compatibility"] = fm["compatibility"]
	}
	if metadata := mapping(fm["metadata"]); metadata != nil {
		result["metadata"] = metadata
	}
	return result
}

// pathError formats an fs.PathError with its underlying message and path.
func pathError(err error) string {
	if pe, ok := errors.AsType[*fs.PathError](err); ok {
		return pe.Err.Error() + ": " + pe.Path
	}
	return err.Error()
}

// warn logs one-time security warnings if md is outside trusted skill roots or contains prompt-injection patterns.
func (s *Scope) warn(name, md, content string, dirs []string) {
	trusted := append([]string{fsx.Resolved(s.Dir())}, dirs...)
	var warnings []string
	if !slices.ContainsFunc(trusted, func(dir string) bool { return fsx.Inside(md, dir) }) {
		warnings = append(warnings, "skill file is outside the trusted skills directory: "+md)
	}
	if injection(content) {
		warnings = append(warnings, "skill content contains patterns that may indicate prompt injection")
	}
	if len(warnings) > 0 && s.registry.first("warned\x00"+md) {
		log.Warn().Str("skill", name).Str("warnings", strings.Join(warnings, "; ")).Msg("skills: skill security warning")
	}
}

func injection(content string) bool {
	lower := strings.ToLower(content)
	return slices.ContainsFunc(injectionPhrases, func(phrase string) bool { return strings.Contains(lower, phrase) })
}

// linkedFiles returns supporting files grouped by directory, omitting empty groups.
func linkedFiles(dir string) map[string][]string {
	out := map[string][]string{}
	if dir == "" {
		return out
	}
	groups := []struct {
		sub       string
		exts      []string
		recursive bool
	}{
		{"references", []string{".md"}, false},
		{"templates", []string{".md", ".py", ".yaml", ".yml", ".json", ".tex", ".sh"}, true},
		{"assets", nil, true},
		{"scripts", []string{".py", ".sh", ".bash", ".js", ".ts", ".rb"}, false},
	}
	for _, group := range groups {
		base := filepath.Join(dir, group.sub)
		if !fsx.Exists(base) {
			continue
		}
		var found []string
		add := func(p string, d fs.DirEntry) {
			if group.exts == nil && !fsx.IsFile(p) || group.exts != nil && !slices.Contains(group.exts, filepath.Ext(d.Name())) {
				return
			}
			if rel, err := filepath.Rel(dir, p); err == nil {
				found = append(found, filepath.ToSlash(rel))
			}
		}
		if group.recursive {
			filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
				if err == nil && p != base && (group.exts == nil || !d.IsDir()) {
					add(p, d)
				}
				return nil
			})
		} else if entries, err := os.ReadDir(base); err == nil {
			for _, entry := range entries {
				add(filepath.Join(base, entry.Name()), entry)
			}
		}
		if len(found) > 0 {
			out[group.sub] = found
		}
	}
	return out
}

// availableFiles returns non-SKILL.md source files grouped by support directory or "other".
func availableFiles(dir string) map[string][]string {
	sources := []string{".md", ".py", ".yaml", ".yml", ".json", ".tex", ".sh"}
	out := map[string][]string{}
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir || !fsx.IsFile(p) || d.Name() == "SKILL.md" {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		top, _, nested := strings.Cut(rel, "/")
		switch {
		case nested && slices.Contains(supportDirs, top):
			out[top] = append(out[top], rel)
		case slices.Contains(sources, filepath.Ext(p)):
			out["other"] = append(out["other"], rel)
		}
		return nil
	})
	return out
}

// serveFile reads and returns a supporting file inside dir after path-traversal checks.
func (s *Scope) serveFile(ctx context.Context, dir, file, label, hint string, listAvailable, readPrefix bool) Result {
	extra := Result{}
	if hint != "" {
		extra["hint"] = hint
	}
	if traversal(file) {
		return failure("Path traversal ('..') is not allowed.", extra)
	}
	target := filepath.Join(dir, filepath.FromSlash(file))
	if problem := outside(target, dir); problem != "" {
		return failure(problem, extra)
	}
	if !fsx.IsFile(target) {
		listing := Result{}
		if listAvailable {
			listing = Result{"available_files": availableFiles(dir), "hint": "Use one of the available file paths listed above"}
		}
		return failure(fmt.Sprintf("File '%s' not found in skill '%s'.", file, label), listing)
	}
	unread := func(err error) Result {
		if readPrefix {
			return failure(fmt.Sprintf("Failed to read '%s': %s", file, pathError(err)), nil)
		}
		return failure(pathError(err), nil)
	}
	// A binary file is described from its first bytes and its size rather than read whole and decoded, so the model never receives
	// mangled bytes and a large asset is never loaded into memory.
	size, binary, err := sniffFile(target)
	if err != nil {
		return unread(err)
	}
	if binary {
		return Result{"success": true, "name": label, "file": file, "is_binary": true,
			"content": fmt.Sprintf("[Binary file: %s, size: %d bytes]", filepath.Base(target), size)}
	}
	data, err := os.ReadFile(target)
	if err != nil {
		return unread(err)
	}
	content := decodeText(data)
	if !readPrefix {
		markRead(ctx, target)
	}
	ext := filepath.Ext(target)
	if ext == filepath.Base(target) {
		ext = ""
	}
	return Result{"success": true, "name": label, "file": file, "content": content, "file_type": ext}
}

// sniffSize is how many leading bytes of a skill file decide whether it is binary.
const sniffSize = 8 << 10

// sniffFile returns the size of the file at path and whether its leading bytes are binary: they hold a NUL byte, which text never
// does, or more than one invalid UTF-8 sequence in eight characters. Text with a few stray bytes stays text and is decoded with
// replacement characters.
func sniffFile(path string) (int64, bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return 0, false, err
	}
	sample := make([]byte, min(info.Size(), sniffSize))
	n, err := io.ReadFull(f, sample)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return 0, false, err
	}
	sample = sample[:n]
	if bytes.IndexByte(sample, 0) >= 0 {
		return info.Size(), true, nil
	}
	// A character cut off by the end of a partial sample is not invalid.
	if int64(n) < info.Size() {
		for cut := 1; cut < utf8.UTFMax && cut <= len(sample); cut++ {
			if tail := sample[len(sample)-cut:]; utf8.RuneStart(tail[0]) {
				if !utf8.FullRune(tail) {
					sample = sample[:len(sample)-cut]
				}
				break
			}
		}
	}
	if utf8.Valid(sample) {
		return info.Size(), false, nil
	}
	runes, invalid := 0, 0
	for at := 0; at < len(sample); runes++ {
		r, width := utf8.DecodeRune(sample[at:])
		if r == utf8.RuneError && width == 1 {
			invalid++
		}
		at += width
	}
	return info.Size(), invalid*8 > runes, nil
}

// viewPlugin handles namespaced plugin skill lookups, falling back to local category/skill lookups if unmatched.
func (s *Scope) viewPlugin(ctx context.Context, name, file string, preprocess bool) (Result, string) {
	namespace, bare, _ := strings.Cut(name, ":")
	if namespace == "plugin" && strings.Contains(bare, ":") {
		name = bare
		namespace, bare, _ = strings.Cut(name, ":")
	}
	if !namespaceName().MatchString(namespace) {
		return failure(fmt.Sprintf("Invalid namespace '%s' in '%s'. Namespaces must match [a-zA-Z0-9_-]+.", namespace, name), nil), ""
	}
	if p, ok := s.plugin(name); ok {
		if !fsx.Exists(p.Path) {
			return failure(fmt.Sprintf("Skill '%s' file no longer exists at %s. Try again after icebath restarts.", name, p.Path), nil), ""
		}
		return s.servePlugin(ctx, p, file, preprocess), ""
	}
	if siblings := s.namespace(namespace); len(siblings) > 0 {
		qualified := make([]string, len(siblings))
		for i, sibling := range siblings {
			qualified[i] = namespace + ":" + sibling
		}
		return failure(fmt.Sprintf("Skill '%s' not found in plugin '%s'.", bare, namespace), Result{
			"available_skills": qualified,
			"hint":             fmt.Sprintf("The '%s' plugin provides %s.", namespace, strs.Count(len(siblings), "skill")),
		}), ""
	}
	if bare != "" {
		return nil, namespace + "/" + bare
	}
	return nil, ""
}

// servePlugin returns a namespaced skill as a read-only view, listing the other skills in its namespace.
func (s *Scope) servePlugin(ctx context.Context, p Plugin, file string, preprocess bool) Result {
	qualified := p.Qualified()
	content, err := readText(p.Path)
	if err != nil {
		return failure(fmt.Sprintf("Failed to read skill '%s': %s", qualified, pathError(err)), nil)
	}
	fm, _ := Parse(content)
	if !s.Peek && s.off(qualified) {
		return failure(fmt.Sprintf("Skill '%s' is turned off. Ask the user to turn it on with /skills enable %s, adding --here when it is "+
			"off only in their app.", qualified, qualified), nil)
	}
	if !platformMatches(fm["platforms"]) {
		return failure(fmt.Sprintf("Skill '%s' is not supported on this platform.", qualified), Result{"readiness_status": Unsupported})
	}
	dir := filepath.Dir(p.Path)
	if file != "" {
		return s.serveFile(ctx, dir, file, qualified, "", false, true)
	}
	if injection(content) && s.registry.first("warned\x00"+p.Path) {
		log.Warn().Str("skill", qualified).Msg("skills: plugin skill contains patterns that may indicate prompt injection")
	}
	var siblings []string
	for _, sibling := range s.namespace(p.Namespace) {
		if sibling != p.Name {
			siblings = append(siblings, sibling)
		}
	}
	header := "[Bundle context: This skill is part of the '" + p.Namespace + "' plugin."
	if len(siblings) > 0 {
		header += "\nSibling skills: " + strings.Join(siblings, ", ") + ".\nUse qualified form to invoke siblings (e.g. " + p.Namespace + ":" + siblings[0] + ")."
	}
	header += "]\n\n"
	python, deps := "", ""
	if !s.Peek {
		python, deps = s.provide(ctx, fm, qualified)
	}
	rendered := content
	if preprocess {
		rendered = s.preprocess(ctx, content, dir, python)
	}
	var linked any
	if files := pluginFiles(dir); len(files) > 0 {
		linked = files
	}
	result := Result{
		"success":          true,
		"name":             qualified,
		"content":          header + rendered,
		"description":      text(fm["description"]),
		"linked_files":     linked,
		"readiness_status": Available,
		"skill_dir":        dir,
	}
	if python != "" {
		result["python"] = python
	}
	if deps != "" {
		result["deps_note"] = deps
	}
	return result
}

// pluginFiles returns sorted files inside support subdirectories of a plugin skill directory.
func pluginFiles(dir string) map[string][]string {
	out := map[string][]string{}
	for _, sub := range supportDirs {
		var files []string
		filepath.WalkDir(filepath.Join(dir, sub), func(p string, d fs.DirEntry, err error) error {
			if err == nil && fsx.IsFile(p) && outside(p, dir) == "" {
				if rel, err := filepath.Rel(dir, p); err == nil {
					files = append(files, filepath.ToSlash(rel))
				}
			}
			return nil
		})
		slices.Sort(files)
		if len(files) > 0 {
			out[sub] = files
		}
	}
	return out
}

var variableName = lazyRegexp(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Variable describes an environment variable required or used by a skill.
type Variable struct {
	Name   string `json:"name"`
	Prompt string `json:"prompt"`
	// Where to obtain the variable's value.
	Help string `json:"help,omitempty"`
	// Feature or action requiring this variable.
	For      string `json:"required_for,omitempty"`
	Optional bool   `json:"optional,omitempty"`
}

// clean returns v trimmed if it is a string, or empty otherwise.
func clean(v any) string {
	return strings.TrimSpace(str(v))
}

// firstSet returns the first truthy value in values, or nil.
func firstSet(values ...any) any {
	for _, v := range values {
		if config.Truthy(v) {
			return v
		}
	}
	return nil
}

// entries normalizes a single map or slice into a slice of items.
func entries(v any) []any {
	switch t := v.(type) {
	case map[string]any:
		return []any{t}
	case []any:
		return t
	}
	return nil
}

// Variables collects deduplicated environment variables declared across frontmatter schemas.
func Variables(fm Frontmatter) []Variable {
	setup := mapping(fm["setup"])
	setupHelp := clean(setup["help"])
	var raw []map[string]any
	for _, item := range entries(fm["required_environment_variables"]) {
		switch t := item.(type) {
		case string:
			raw = append(raw, map[string]any{"name": t})
		case map[string]any:
			raw = append(raw, t)
		}
	}
	for _, item := range entries(setup["collect_secrets"]) {
		if m := mapping(item); m != nil {
			entry := map[string]any{"name": m["env_var"], "prompt": m["prompt"]}
			if url := strings.TrimSpace(text(firstSet(m["provider_url"], m["url"]))); url != "" {
				entry["url"] = url
			}
			raw = append(raw, entry)
		}
	}
	if legacy := mapping(fm["prerequisites"])["env_vars"]; config.Truthy(legacy) {
		switch t := legacy.(type) {
		case map[string]any:
			for name := range t {
				raw = append(raw, map[string]any{"name": name})
			}
		default:
			for _, name := range list(t) {
				raw = append(raw, map[string]any{"name": name})
			}
		}
	}
	var out []Variable
	named := variableName()
	for _, entry := range raw {
		name := strings.TrimSpace(text(firstSet(entry["name"], entry["env_var"])))
		if name == "" || !named.MatchString(name) || slices.ContainsFunc(out, func(v Variable) bool { return v.Name == name }) {
			continue
		}
		v := Variable{Name: name, Prompt: asking(name), For: clean(entry["required_for"]), Optional: config.Truthy(entry["optional"])}
		if prompt := firstSet(entry["prompt"]); prompt != nil {
			v.Prompt = strings.TrimSpace(text(prompt))
		}
		help := firstSet(entry["help"], entry["provider_url"], entry["url"])
		if help == nil && setupHelp != "" {
			help = setupHelp
		}
		v.Help = clean(help)
		out = append(out, v)
	}
	return out
}

// asking returns the default prompt for an environment variable without a custom prompt.
func asking(name string) string {
	return "Enter value for " + name
}

// variableKey returns the profile config key storing an environment variable value.
func variableKey(name string) string {
	return skillsconfig.Variables + "." + strings.ToLower(name)
}

// envValue returns the variable value from the profile environment or stored skill config.
func envValue(cfg *config.Config, name string) string {
	if value := cfg.Getenv(name); value != "" {
		return value
	}
	return cfg.GetString(variableKey(name))
}

// VariableSettings builds secret config.Setting entries for all environment variables declared by skills.
func (s *Scope) VariableSettings() []config.Setting {
	var out []config.Setting
	for _, e := range s.declaring() {
		for _, v := range Variables(e.Frontmatter) {
			key := variableKey(v.Name)
			if slices.ContainsFunc(out, func(o config.Setting) bool { return o.Key == key }) {
				continue
			}
			about := strs.Sentence(v.Prompt)
			if v.Prompt == asking(v.Name) {
				about = "Required secret for a skill."
			}
			out = append(out, config.Setting{Key: key, Title: v.Name, About: about, Help: v.Help, Skill: e.Name, Default: "", Secret: true})
		}
	}
	return out
}

// needs tracks environment variables and credential files required by skills loaded in a session.
type needs struct {
	variables map[string]bool
	files     map[string]bool
}

// need records required environment variables and credential files for the current session.
func (s *Scope) need(variables, files []string) {
	if s.Session == "" || len(variables)+len(files) == 0 {
		return
	}
	st := s.registry.shared()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.needs == nil {
		st.needs = map[string]*needs{}
	}
	n := st.needs[s.Session]
	if n == nil {
		n = &needs{variables: map[string]bool{}, files: map[string]bool{}}
		st.needs[s.Session] = n
	}
	for _, name := range variables {
		n.variables[name] = true
	}
	for _, file := range files {
		n.files[file] = true
	}
}

// Needs returns environment variable values and credential file paths required by skills loaded in session.
func (r *Registry) Needs(cfg *config.Config, session string) (map[string]string, []string) {
	st := r.shared()
	st.mu.Lock()
	n := st.needs[session]
	var variables, files []string
	if n != nil {
		variables, files = sorted(n.variables), sorted(n.files)
	}
	st.mu.Unlock()
	values := map[string]string{}
	for _, name := range variables {
		if value := envValue(cfg, name); value != "" {
			values[name] = value
		}
	}
	return values, files
}

// Release clears tracked skill requirements when a session is closed or deleted.
func (r *Registry) Release(_ context.Context, session string) {
	st := r.shared()
	st.mu.Lock()
	defer st.mu.Unlock()
	delete(st.needs, session)
}

// readiness checks required environment variables and credential files, prompting via Ask if available.
func (s *Scope) readiness(ctx context.Context, fm Frontmatter, skill string) Result {
	required := Variables(fm)
	missing := func() []string {
		var out []string
		for _, v := range required {
			if !v.Optional && envValue(s.Config, v.Name) == "" {
				out = append(out, v.Name)
			}
		}
		return out
	}
	skipped, hint := false, ""
	if absent := missing(); len(absent) > 0 {
		skipped, hint = s.collect(ctx, skill, required, absent)
	}
	remaining := missing()
	var present []string
	for _, v := range required {
		if !slices.Contains(remaining, v.Name) {
			present = append(present, v.Name)
		}
	}
	var files, missingFiles []string
	for _, item := range entries(fm["required_credential_files"]) {
		rel := ""
		switch t := item.(type) {
		case map[string]any:
			rel = clean(firstSet(t["path"], t["name"]))
		case string:
			rel = strings.TrimSpace(t)
		}
		if rel == "" {
			continue
		}
		if filepath.IsAbs(rel) || traversal(rel) || !fsx.IsFile(filepath.Join(s.Home(), filepath.FromSlash(rel))) {
			missingFiles = append(missingFiles, rel)
			continue
		}
		files = append(files, rel)
	}
	s.need(present, files)
	needed := len(remaining) > 0 || len(missingFiles) > 0
	status := Available
	if needed {
		status = SetupNeeded
	}
	out := Result{
		"required_environment_variables":         required,
		"required_commands":                      []string{},
		"missing_required_environment_variables": strs.List(remaining),
		"missing_credential_files":               strs.List(missingFiles),
		"missing_required_commands":              []string{},
		"setup_needed":                           needed,
		"setup_skipped":                          skipped,
		"readiness_status":                       status,
	}
	// Always serialize empty variable lists as [] rather than null.
	if len(required) == 0 {
		out["required_environment_variables"] = []Variable{}
	}
	help := ""
	for _, v := range required {
		if v.Help != "" {
			help = v.Help
			break
		}
	}
	if help != "" {
		out["setup_help"] = help
	}
	if hint != "" && len(remaining) > 0 {
		out["setup_hint"] = hint
	}
	if refused := s.withheld(present); len(refused) > 0 {
		managed := " is an icebath-managed credential and is"
		if len(refused) > 1 {
			managed = " are icebath-managed credentials and are"
		}
		out["env_passthrough_refused"] = strings.Join(refused, ", ") + managed + " never passed to the terminal or code execution, so " +
			"commands in this skill that need them will not see them."
	}
	if needed {
		var items []string
		for _, name := range remaining {
			items = append(items, "env $"+name)
		}
		for _, file := range missingFiles {
			items = append(items, "file "+file)
		}
		note := "Setup needed before using this skill: missing " + strings.Join(items, ", ") + "."
		if help != "" {
			note += " " + help
		}
		if s.Remote != "" {
			note += " Commands run on " + s.Remote + ", so these must be there as well."
		}
		out["setup_note"] = note
	}
	return out
}

// collect asks for each absent required variable through Ask and stores every answer in the profile, returning whether any prompt
// went unanswered and, when nobody could be asked, a hint telling the person where to enter the values instead. Scopes without Ask,
// silent scopes, and background reviews never prompt.
func (s *Scope) collect(ctx context.Context, skill string, required []Variable, absent []string) (bool, string) {
	switch {
	case s.Ask == nil:
		return false, ""
	case s.Silent || Reviewing(ctx):
		return true, ""
	}
	skipped := false
	for _, v := range required {
		if !slices.Contains(absent, v.Name) {
			continue
		}
		if ctx.Err() != nil {
			return true, ""
		}
		value, err := s.Ask(ctx, skill, v)
		if errors.Is(err, ErrSecretUnheard) {
			keys := make([]string, len(absent))
			for i, name := range absent {
				keys[i] = variableKey(name)
			}
			return true, "Secure secret entry is not available here because no icebath client is connected to this profile to ask for it. " +
				"Set " + strs.And(keys) + ", or connect your icebath client to be asked, then load the skill again."
		}
		if err == nil && value != "" {
			s.started(ctx)
			if err = s.Config.Set(variableKey(v.Name), value); err != nil {
				log.Warn().Str("skill", skill).Str("variable", v.Name).Err(err).Msg("skills: failed to save a skill secret")
			}
		}
		if err != nil || value == "" {
			skipped = true
		}
	}
	return skipped, ""
}

// AskListening returns an Ask callback that prompts the profile's listening clients for skill secrets on behalf of session.
func (r *Registry) AskListening(cfg *config.Config, session string) func(ctx context.Context, skill string, variable Variable) (string, error) {
	return func(ctx context.Context, skill string, variable Variable) (string, error) {
		return r.AskSecret(ctx, cfg, session, skill, variable)
	}
}

// Withholder reports which environment variable names commands never receive because icebath manages them.
type Withholder interface {
	// Withheld returns the names in names that skill commands for cfg cannot see.
	Withheld(cfg *config.Config, names []string) []string
}

// withheld returns the available required variables that icebath keeps from skill commands, or nil without a Withholder.
func (s *Scope) withheld(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	withholder, ok := capability[Withholder](s.registry)
	if !ok {
		return nil
	}
	return withholder.Withheld(s.Config, names)
}
