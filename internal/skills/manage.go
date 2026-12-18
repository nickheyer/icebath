package skills

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	skillsconfig "github.com/nickheyer/icebath/v2/internal/skills/config"
	"github.com/nickheyer/icebath/v2/internal/tools/fuzzy"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// MaxContent is the maximum character length for SKILL.md or supporting files; MaxFile is the byte limit.
const (
	MaxContent = 100_000
	MaxFile    = 1 << 20
)

// maxOps caps how many operations can be submitted in a single skill_manage batch.
const maxOps = 20

// RiskWrite is the approval gate key used when skills.write_approval is enabled.
const RiskWrite = "writes skills"

const nameRule = "Use lowercase letters, numbers, hyphens, dots, and underscores."

var (
	validName    = lazyRegexp(`^[a-z0-9][a-z0-9._-]*$`)
	supportFirst = []string{"assets", "references", "scripts", "templates"}
)

const (
	needsOld  = "old_string is required for 'patch' and must be the EXACT text currently in the file. Read the target file first (read_file on the skill's SKILL.md, or the file named by file_path) and copy the snippet verbatim, then retry 'patch'. Do NOT fall back to action='write_file', which rewrites the entire file and destroys unrelated content."
	needsNew  = "new_string is required for 'patch'. Use an empty string to delete matched text."
	eitherOr  = "Pass EITHER content (full SKILL.md rewrite) OR old_string/new_string (targeted replacement), not both."
	lintHint  = "The write succeeded. These are advisory findings on authoring conventions, not blockers. Fix them with skill_manage(action='patch') to match icebath skill standards."
	createHow = "To add reference files, templates, or scripts, use skill_manage(action='write_file', name='%s', file_path='references/example.md', file_content='...')"
)

// Op represents a single skill_manage operation.
type Op struct {
	Action string `json:"action"`
	Name   string `json:"name"`
	// Full SKILL.md content for create or full-rewrite edits.
	Content *string `json:"content"`
	// Subdirectory category for a new skill.
	Category    any     `json:"category"`
	FilePath    *string `json:"file_path"`
	FileContent *string `json:"file_content"`
	OldString   *string `json:"old_string"`
	NewString   *string `json:"new_string"`
	ReplaceAll  bool    `json:"replace_all"`
	// Umbrella skill name that absorbed a skill deleted by the curator.
	AbsorbedInto *string `json:"absorbed_into"`
}

func set(p *string) bool { return p != nil && *p != "" }

func identifierError(value, label, invalid string) string {
	if utf8.RuneCountInString(value) > MaxName {
		return fmt.Sprintf("%s exceeds %d characters.", label, MaxName)
	}
	if !validName().MatchString(value) {
		return invalid
	}
	return ""
}

func nameError(name string) string {
	if name == "" {
		return "Skill name is required."
	}
	return identifierError(name, "Skill name", fmt.Sprintf("Invalid skill name '%s'. %s Must start with a letter or digit.", name, nameRule))
}

func categoryError(category any) string {
	if category == nil {
		return ""
	}
	s, ok := category.(string)
	if !ok {
		return "Category must be a string."
	}
	if s = strings.TrimSpace(s); s == "" {
		return ""
	}
	invalid := fmt.Sprintf("Invalid category '%s'. %s Categories must be a single directory name.", s, nameRule)
	if strings.ContainsAny(s, `/\`) {
		return invalid
	}
	return identifierError(s, "Category", invalid)
}

// frontmatterError validates SKILL.md frontmatter structure, required fields, description length, and body presence.
func frontmatterError(content string) string {
	if strings.TrimSpace(content) == "" {
		return "Content cannot be empty."
	}
	for strings.HasPrefix(content, "\uFEFF") {
		content = strings.TrimPrefix(content, "\uFEFF")
	}
	if !strings.HasPrefix(content, "---") {
		return "SKILL.md must start with YAML frontmatter (---). See existing skills for format."
	}
	end := frontmatterEnd().FindStringIndex(content[3:])
	if end == nil {
		return "SKILL.md frontmatter is not closed. Ensure you have a closing '---' line."
	}
	parsed, err := decodeYAML(content[3 : end[0]+3])
	if err != nil {
		return "YAML frontmatter parse error: " + err.Error()
	}
	fm, ok := parsed.(map[string]any)
	if !ok {
		return "Frontmatter must be a YAML mapping (key: value pairs)."
	}
	for _, field := range []string{"name", "description"} {
		if _, ok := fm[field]; !ok {
			return fmt.Sprintf("Frontmatter must include '%s' field.", field)
		}
	}
	if utf8.RuneCountInString(text(fm["description"])) > MaxDescription {
		return fmt.Sprintf("Description exceeds %d characters.", MaxDescription)
	}
	if strings.TrimSpace(content[end[1]+3:]) == "" {
		return "SKILL.md must have content after the frontmatter (instructions, procedures, etc.)."
	}
	return ""
}

// descriptionOf extracts the unquoted description from SKILL.md frontmatter.
func descriptionOf(content string) (string, bool) {
	fm, _ := Parse(content)
	v, ok := fm["description"]
	return strings.Trim(strings.TrimSpace(text(v)), `'"`), ok
}

// budgetError checks whether a modified description exceeds the index width limit.
func budgetError(content string, before *string, width int) string {
	description, _ := descriptionOf(content)
	n := utf8.RuneCountInString(description)
	if n <= width {
		return ""
	}
	if before != nil {
		if previous, ok := descriptionOf(*before); ok && previous == description {
			return ""
		}
	}
	return fmt.Sprintf("Description is %d chars. A skill description must fit the %d-char skill index (one sentence, trigger first, ends with a period, without repeating the category name). The index clips anything longer. Move detail into the skill body.", n, width)
}

func sizeError(content, label string) string {
	if n := utf8.RuneCountInString(content); n > MaxContent {
		return fmt.Sprintf("%s content is %s characters (limit: %s). Consider splitting into a smaller SKILL.md with supporting files in references/ or templates/.", label, strs.Thousands(n), strs.Thousands(MaxContent))
	}
	return ""
}

// preview returns the full description from SKILL.md frontmatter.
func preview(content string) string {
	if len(content) < 3 {
		return ""
	}
	end := frontmatterEnd().FindStringIndex(content[3:])
	if end == nil {
		return ""
	}
	parsed, err := decodeYAML(content[3 : end[0]+3])
	if fm, ok := parsed.(map[string]any); err == nil && ok {
		if v, ok := fm["description"]; ok {
			return text(v)
		}
	}
	return ""
}

// newDir returns the target directory for creating a new skill.
func (s *Scope) newDir(name, category string) string {
	base := s.CreateDir()
	if base == "" {
		base = s.Dir()
	}
	return filepath.Join(base, category, name)
}

// skillDirs returns all skill directories under root without following symlinks.
func skillDirs(root string) []string {
	var out []string
	filepath.WalkDir(root+string(filepath.Separator), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "SKILL.md" && !excludedPath(p) {
			out = append(out, filepath.Dir(p))
		}
		return nil
	})
	return out
}

// shortName reads the declared skill name from the first 4000 characters of SKILL.md.
func shortName(skillMD string) string {
	content, err := readText(skillMD)
	if err != nil {
		return ""
	}
	fm, _ := Parse(strs.Head(content, 4000))
	return str(fm["name"])
}

// Find resolves a skill directory by folder name, relative path, or unique declared name.
func (s *Scope) Find(name string) (string, bool) {
	local := ""
	if strings.ContainsAny(name, `/\`) {
		local = fsx.Resolved(s.Dir())
	}
	var declared []string
	for _, root := range s.Dirs() {
		if !fsx.Exists(root) {
			continue
		}
		for _, dir := range skillDirs(root) {
			if filepath.Base(dir) == name {
				return dir, true
			}
			if local != "" {
				if rel, err := filepath.Rel(local, fsx.Resolved(dir)); err == nil && filepath.IsLocal(rel) && filepath.ToSlash(rel) == name {
					return dir, true
				}
			}
			if skillMD := filepath.Join(dir, "SKILL.md"); shortName(skillMD) == name && !slices.ContainsFunc(declared, func(d string) bool {
				return fsx.Resolved(filepath.Join(d, "SKILL.md")) == fsx.Resolved(skillMD)
			}) {
				declared = append(declared, dir)
			}
		}
	}
	if len(declared) == 1 {
		return declared[0], true
	}
	return "", false
}

// notFound builds a missing-skill error message, noting matching skills in other profiles.
func (s *Scope) notFound(name, suffix string) string {
	message := fmt.Sprintf("Skill '%s' not found in active profile '%s'.", name, s.Config.Profile())
	var others [][2]string
	profiles, _ := os.ReadDir(filepath.Dir(s.Home()))
	for _, profile := range profiles {
		dir := filepath.Join(filepath.Dir(s.Home()), profile.Name(), "skills")
		if profile.Name() == s.Config.Profile() || !fsx.IsDir(dir) {
			continue
		}
		for _, skill := range skillDirs(dir) {
			if filepath.Base(skill) == name {
				others = append(others, [2]string{profile.Name(), skill})
				break
			}
		}
	}
	switch {
	case len(others) == 1:
		message += fmt.Sprintf(" A skill by that name exists in profile '%s' (%s). To edit it, switch profiles (`/profile %s`) or edit the file directly (file tools / terminal).", others[0][0], others[0][1], others[0][0])
	case len(others) > 1:
		var names []string
		for _, other := range others {
			names = append(names, "'"+other[0]+"'")
		}
		message += fmt.Sprintf(" Skills by that name exist in other profiles: %s. Switch profiles (`/profile <name>`) to edit there, or edit the files directly (file tools / terminal).", strings.Join(names, ", "))
	default:
		message += " Use skills_list() to see available skills."
	}
	return message + suffix
}

// parts splits a path into segments, preserving a leading separator.
func parts(p string) []string {
	var out []string
	if strings.HasPrefix(p, "/") || filepath.Separator == '\\' && strings.HasPrefix(p, `\`) {
		out = append(out, string(filepath.Separator))
	}
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == filepath.Separator }) {
		if part != "." {
			out = append(out, part)
		}
	}
	return out
}

// filePathError validates that file is a non-empty path inside SKILL.md or a support directory.
func filePathError(file string) string {
	if file == "" {
		return "file_path is required."
	}
	p := parts(file)
	if traversal(file) {
		return "Path traversal ('..') is not allowed."
	}
	if len(p) > 0 && p[len(p)-1] == "SKILL.md" && len(p) <= 2 {
		return ""
	}
	if len(p) == 0 || !slices.Contains(supportFirst, p[0]) {
		return fmt.Sprintf("File must be under one of: %s. Got: '%s'", strings.Join(supportFirst, ", "), file)
	}
	if len(p) < 2 {
		return fmt.Sprintf("Provide a file path, not just a directory. Example: '%s/myfile.md'", p[0])
	}
	return ""
}

// supporting resolves and validates a supporting file path inside dir.
func supporting(dir, file string) (string, Result) {
	target := filepath.Join(dir, filepath.FromSlash(file))
	if filepath.IsAbs(file) {
		target = file
	}
	problem := filePathError(file)
	if problem == "" {
		problem = outside(target, dir)
	}
	if problem != "" {
		return "", failure(problem, nil)
	}
	return target, nil
}

// locateForWrite resolves a skill directory for modification and enforces review delete guards.
func (s *Scope) locateForWrite(ctx context.Context, name, action, suffix string) (string, Result) {
	dir, ok := s.Find(name)
	if !ok {
		return "", failure(s.notFound(name, suffix), nil)
	}
	if action == "delete" {
		if refused := s.reviewDeleteGuard(ctx, name, dir); refused != nil {
			return "", refused
		}
	}
	return dir, nil
}

// lineFeeds normalizes CRLF and CR line endings to LF.
func lineFeeds(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
}

// readNormal reads a UTF-8 file with line endings normalized to LF.
func readNormal(path string) (string, error) {
	content, err := readStrict(path)
	return lineFeeds(content), err
}

// guardedWrite writes a skill file after running read, description budget, and baseline scan checks.
// Writes follow target symlinks and roll back the file or created directory if the post-write scan blocks.
func (s *Scope) guardedWrite(ctx context.Context, name, dir, target, action, label, content string) (Result, error) {
	var original []byte
	existed := fsx.Exists(target)
	if existed {
		if refused := s.readGuard(ctx, name, target, action, label); refused != nil {
			return refused, nil
		}
		data, err := os.ReadFile(target)
		if err != nil {
			return nil, err
		}
		original = data
	}
	if target == filepath.Join(dir, "SKILL.md") {
		var before *string
		if existed {
			text, err := strictText(original, target)
			if err != nil {
				return nil, err
			}
			text = lineFeeds(text)
			before = &text
		}
		if problem := budgetError(content, before, IndexWidth(s.Config)); problem != "" {
			return failure(problem, nil), nil
		}
		// A SKILL.md declaring a locked name outside its recorded folders is treated as a duplicate copy and cannot replace the locked skill.
		if declared := nameIn(content, filepath.Base(dir)); declared != name {
			if locked, err := s.IsLocked(declared); err == nil && locked {
				return failure(fmt.Sprintf("Refusing %s: %s", action, LockRefusal(declared)), Result{"_locked": true}), nil
			}
		}
	}
	scope, baseline, refusal := s.scanBaseline(ctx, dir, target)
	if refusal != "" {
		return failure(refusal, nil), nil
	}
	real, err := landing(target)
	if err != nil {
		return failure(fmt.Sprintf("Cannot write %s: %s", label, strs.Sentence(err.Error())), nil), nil
	}
	// Allow writing through an existing symlink outside the skill, such as a linked SKILL.md.
	if !fsx.Exists(real) {
		if problem := outside(real, dir); problem != "" {
			return failure(problem, nil), nil
		}
	}
	made := missingFolders(real)
	if err := fsx.Replace(real, []byte(content), 0o644); err != nil {
		return nil, err
	}
	blocked := s.scanWrite(ctx, dir, scope, baseline)
	if blocked == "" {
		return nil, nil
	}
	if existed {
		err = fsx.Replace(real, original, 0o644)
	} else {
		err = removeMade(real, made)
	}
	if err != nil {
		return nil, err
	}
	return failure(blocked, nil), nil
}

// missingFolders returns non-existent ancestor directories for p, deepest first.
func missingFolders(p string) []string {
	var out []string
	for dir := filepath.Dir(p); !fsx.Lexists(dir); dir = filepath.Dir(dir) {
		if parent := filepath.Dir(dir); parent == dir {
			break
		}
		out = append(out, dir)
	}
	return out
}

// removeMade deletes a newly created file and any empty parent directories created for it.
func removeMade(p string, folders []string) error {
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, folder := range folders {
		if os.Remove(folder) != nil {
			break
		}
	}
	return nil
}

// scanRequired reports whether agent writes require a security scan.
func (s *Scope) scanRequired(ctx context.Context) bool {
	return skillsconfig.Guarded(s.Config) || background(ctx)
}

// scanWrite runs the security scan on a skill write, returning a block message if disallowed or unscannable.
func (s *Scope) scanWrite(ctx context.Context, dir string, scope []string, baseline map[FindingKey]int) string {
	if !s.scanRequired(ctx) {
		return ""
	}
	verdict, err := s.registry.mustScan(ctx, s.Config, ScanRequest{Dir: dir, Source: agentCreated, Files: scope, Baseline: baseline,
		Skill: true})
	switch {
	case err != nil:
		return unscanned(dir, err)
	case verdict.Allowed:
		return ""
	}
	return fmt.Sprintf("Security scan blocked this skill (%s):\n%s", verdict.Reason, verdict.Report)
}

// unscanned logs and formats an error when a required security scan cannot finish.
func unscanned(dir string, err error) string {
	log.Warn().Str("skill", dir).AnErr("err", err).Msg("skills: security scan failed for skill write, blocking write")
	return "Security scan could not complete, so this skill was blocked: " + strs.Sentence(strs.Lower(pathError(err)))
}

// withPreview attaches a truncation notice if the skill description exceeds the index width.
func withPreview(result Result, content string, width int) Result {
	fm, _ := Parse(content)
	if utf8.RuneCountInString(fm.Description()) > width {
		result["system_prompt_preview"] = fmt.Sprintf("System prompt will show: \"%s\". Shorten the description to %d chars so the index shows all of it.", clip(fm.Description(), width), width)
	}
	return result
}

// withLint attaches new advisory lint warnings introduced by the write.
func withLint(result Result, skillMD string, before *string, width int) {
	findings, err := LintFile(skillMD, width)
	if err != nil {
		return
	}
	if before != nil {
		standing := map[string]bool{}
		for _, f := range lintText(*before, filepath.Dir(skillMD), width) {
			standing[f.Rule] = true
		}
		kept := findings[:0]
		for _, f := range findings {
			if !standing[f.Rule] {
				kept = append(kept, f)
			}
		}
		findings = kept
	}
	if len(findings) > 0 {
		result["lint_warnings"] = findings
		result["lint_hint"] = lintHint
	}
}

func (s *Scope) create(ctx context.Context, name, content string, category any) (Result, error) {
	for _, problem := range []string{nameError(name), categoryError(category), frontmatterError(content), sizeError(content, "SKILL.md")} {
		if problem != "" {
			return failure(problem, nil), nil
		}
	}
	if dir, ok := s.Find(name); ok {
		return failure(fmt.Sprintf("A skill named '%s' already exists at %s.", name, dir), nil), nil
	}
	cat, _ := category.(string)
	dir := s.newDir(name, strings.TrimSpace(cat))
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		if !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
		if entries, err := os.ReadDir(dir); redirect(dir) || !fsx.IsDir(dir) || err != nil || len(entries) > 0 {
			return failure(fmt.Sprintf("Cannot create skill '%s': %s already exists (not an empty directory, or unreadable). Choose another name, or move/remove that path and retry.", name, dir), nil), nil
		}
	}
	skillMD := filepath.Join(dir, "SKILL.md")
	refused, err := s.guardedWrite(ctx, name, dir, skillMD, "create", "SKILL.md", content)
	if err != nil || refused != nil {
		os.Remove(dir)
		return refused, err
	}
	shown := dir
	if rel, err := filepath.Rel(s.Dir(), dir); err == nil && filepath.IsLocal(rel) {
		shown = rel
	}
	result := Result{
		"success":  true,
		"message":  fmt.Sprintf("Skill '%s' created.", name),
		"path":     shown,
		"skill_md": skillMD,
		"_change":  map[string]any{"description": preview(content)},
		"hint":     fmt.Sprintf(createHow, name),
	}
	if config.Truthy(category) {
		result["category"] = category
	}
	width := IndexWidth(s.Config)
	withLint(withPreview(result, content, width), skillMD, nil, width)
	return result, nil
}

func (s *Scope) edit(ctx context.Context, name, content string) (Result, error) {
	for _, problem := range []string{frontmatterError(content), sizeError(content, "SKILL.md")} {
		if problem != "" {
			return failure(problem, nil), nil
		}
	}
	dir, refused := s.locateForWrite(ctx, name, "edit", "")
	if refused != nil {
		return refused, nil
	}
	refused, err := s.guardedWrite(ctx, name, dir, filepath.Join(dir, "SKILL.md"), "edit", "SKILL.md", content)
	if err != nil || refused != nil {
		return refused, err
	}
	return withPreview(Result{
		"success": true,
		"message": fmt.Sprintf("Skill '%s' updated (full rewrite).", name),
		"path":    dir,
		"_change": map[string]any{"description": preview(content)},
	}, content, IndexWidth(s.Config)), nil
}

func (s *Scope) patch(ctx context.Context, op Op) (Result, error) {
	if !set(op.OldString) {
		return failure(needsOld, nil), nil
	}
	if op.NewString == nil {
		return failure(needsNew, nil), nil
	}
	dir, refused := s.locateForWrite(ctx, op.Name, "patch", "")
	if refused != nil {
		return refused, nil
	}
	file := strs.Deref(op.FilePath)
	label, target := "SKILL.md", filepath.Join(dir, "SKILL.md")
	if file != "" {
		label = file
		if target, refused = supporting(dir, file); refused != nil {
			return refused, nil
		}
	}
	if !fsx.Exists(target) {
		rel, err := filepath.Rel(dir, target)
		if err != nil {
			rel = target
		}
		return failure("File not found: "+rel, nil), nil
	}
	if refused := s.readGuard(ctx, op.Name, target, "patch", label); refused != nil {
		return refused, nil
	}
	content, err := readNormal(target)
	if err != nil {
		return nil, err
	}
	edit, err := fuzzy.Replace(content, *op.OldString, *op.NewString, op.ReplaceAll)
	if err != nil {
		// Include a bounded preview in failed patch errors; use skill_view for the full file.
		return failure(err.Error()+fuzzy.NoMatchHint(err.Error(), 0, *op.OldString, content), Result{"file_preview": strs.Clip(content, 500)}), nil
	}
	if problem := sizeError(edit.Content, label); problem != "" {
		return failure(problem, nil), nil
	}
	if file == "" {
		if problem := frontmatterError(edit.Content); problem != "" {
			return failure("Patch would break SKILL.md structure: "+problem, nil), nil
		}
	}
	if refused, err := s.guardedWrite(ctx, op.Name, dir, target, "patch", label, edit.Content); err != nil || refused != nil {
		return refused, err
	}
	result := Result{
		"success": true,
		"message": fmt.Sprintf("Patched %s in skill '%s' (%s).", label, op.Name, strs.Count(edit.Count, "replacement")),
		// Truncate echoed old/new strings in _change to keep tool results compact.
		"_change": map[string]any{"old": strs.Fit(*op.OldString, 201, "..."), "new": strs.Fit(*op.NewString, 201, "...")},
	}
	if edit.Note != "" {
		result["note"] = edit.Note
	}
	if file == "" {
		withLint(result, target, &content, IndexWidth(s.Config))
	}
	return result, nil
}

// rootOf returns the skill root containing p, or the profile skills directory.
func (s *Scope) rootOf(p string) string {
	for _, root := range s.Dirs() {
		if fsx.Inside(p, root) {
			return root
		}
	}
	return s.Dir()
}

// deleteError rejects deletions of symlinks, unresolvable paths, roots, or paths outside skill roots.
func (s *Scope) deleteError(dir string) string {
	if redirect(dir) {
		return fmt.Sprintf("Refusing to delete '%s': the skill directory is a symlink/junction. Remove the link target manually if intended.", dir)
	}
	if _, err := fsx.Real(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Sprintf("Refusing to delete '%s': could not resolve path (%s).", dir, pathError(err))
	}
	resolved := fsx.Resolved(dir)
	for _, root := range s.Dirs() {
		if resolved == fsx.Resolved(root) {
			return fmt.Sprintf("Refusing to delete '%s': resolves to the skills root itself, which would remove every installed skill.", dir)
		}
		if fsx.Within(resolved, fsx.Resolved(root)) {
			return ""
		}
	}
	return fmt.Sprintf("Refusing to delete '%s': path does not resolve inside any known skills root.", dir)
}

// pinnedError rejects deletions of essential or user-pinned skills.
func (s *Scope) pinnedError(name string) string {
	if Essential(name) {
		return fmt.Sprintf("Skill '%s' is essential to icebath (the agent's own operating manual referenced by the system prompt) and cannot be deleted. Patches and edits are still allowed.", name)
	}
	if record, err := s.Record(name); err == nil && record.Pinned {
		return fmt.Sprintf("Skill '%s' is pinned and cannot be deleted by skill_manage. Ask the user to unpin it on the Curator screen (/curator unpin %s) if they want to delete it. Patches and edits are allowed on pinned skills, only deletion is blocked.", name, name)
	}
	return ""
}

func (s *Scope) delete(ctx context.Context, name string, absorbed *string) (Result, error) {
	dir, refused := s.locateForWrite(ctx, name, "delete", "")
	if refused == nil {
		refused = s.consolidationGuard(ctx, name, absorbed)
	}
	if refused != nil {
		return refused, nil
	}
	if problem := s.pinnedError(name); problem != "" {
		return failure(problem, nil), nil
	}
	into := strings.TrimSpace(strs.Deref(absorbed))
	if into != "" {
		if into == name {
			return failure(fmt.Sprintf("absorbed_into='%s' cannot equal the skill being deleted.", into), nil), nil
		}
		if _, ok := s.Find(into); !ok {
			return failure(fmt.Sprintf("absorbed_into='%s' does not exist. Create or patch the umbrella skill first, then retry the delete.", into), nil), nil
		}
	}
	root := s.rootOf(dir)
	if problem := s.deleteError(dir); problem != "" {
		return failure(problem, nil), nil
	}
	note := ""
	if into != "" {
		note = fmt.Sprintf(" Content absorbed into '%s'.", into)
	}
	// Background review deletions and replayed deletions archive the skill for recovery.
	if reviewing(ctx) != nil || replaying(ctx) {
		dest, err := s.Archive(ctx, name)
		if err != nil {
			return failure(fmt.Sprintf("failed to archive '%s': %s", name, err), nil), nil
		}
		return Result{"success": true, "message": fmt.Sprintf("Skill '%s' archived (archived to %s).%s", name, dest, note), "_archived": true}, nil
	}
	if err := fsx.RemoveTree(dir); err != nil {
		return nil, err
	}
	if parent := filepath.Dir(dir); parent != root {
		if entries, err := os.ReadDir(parent); err == nil && len(entries) == 0 {
			os.Remove(parent)
		}
	}
	return Result{"success": true, "message": fmt.Sprintf("Skill '%s' deleted.%s", name, note)}, nil
}

func (s *Scope) writeFile(ctx context.Context, name, file string, content *string) (Result, error) {
	if problem := filePathError(file); problem != "" {
		return failure(problem, nil), nil
	}
	if content == nil {
		return failure("file_content is required.", nil), nil
	}
	if n := len(*content); n > MaxFile {
		return failure(fmt.Sprintf("File content is %s bytes (limit: %s bytes / 1 MiB). Consider splitting into smaller files.", strs.Thousands(n), strs.Thousands(MaxFile)), nil), nil
	}
	if problem := sizeError(*content, file); problem != "" {
		return failure(problem, nil), nil
	}
	dir, refused := s.locateForWrite(ctx, name, "write_file", " Create it first with action='create'.")
	if refused != nil {
		return refused, nil
	}
	target, refused := supporting(dir, file)
	if refused != nil {
		return refused, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return nil, err
	}
	if refused, err := s.guardedWrite(ctx, name, dir, target, "write_file", file, *content); err != nil || refused != nil {
		return refused, err
	}
	result := Result{"success": true, "message": fmt.Sprintf("File '%s' written to skill '%s'.", file, name), "path": target}
	if skillMD := filepath.Join(dir, "SKILL.md"); strings.HasPrefix(file, "references/") && fsx.IsFile(skillMD) {
		withLint(result, skillMD, nil, IndexWidth(s.Config))
	}
	return result, nil
}

func (s *Scope) removeFile(ctx context.Context, name, file string) (Result, error) {
	if problem := filePathError(file); problem != "" {
		return failure(problem, nil), nil
	}
	dir, refused := s.locateForWrite(ctx, name, "remove_file", "")
	if refused != nil {
		return refused, nil
	}
	target, refused := supporting(dir, file)
	if refused != nil {
		return refused, nil
	}
	if !fsx.Exists(target) {
		var available []string
		for _, sub := range []string{"references", "templates", "scripts", "assets"} {
			for _, rel := range files(filepath.Join(dir, sub)) {
				available = append(available, sub+"/"+rel)
			}
		}
		extra := Result{"available_files": nil}
		if len(available) > 0 {
			extra["available_files"] = available
		}
		return failure(fmt.Sprintf("File '%s' not found in skill '%s'.", file, name), extra), nil
	}
	if refused := s.readGuard(ctx, name, target, "remove_file", file); refused != nil {
		return refused, nil
	}
	if err := os.Remove(target); err != nil {
		return nil, err
	}
	if parent := filepath.Dir(target); parent != dir {
		if entries, err := os.ReadDir(parent); err == nil && len(entries) == 0 {
			os.Remove(parent)
		}
	}
	return Result{"success": true, "message": fmt.Sprintf("File '%s' removed from skill '%s'.", file, name)}, nil
}

// skillLock returns the per-skill file lock path.
func (s *Scope) skillLock(name string) string {
	sum := sha256.Sum256([]byte(filepath.Base(name)))
	return filepath.Join(s.Dir(), locksFolder, hex.EncodeToString(sum[:])+".lock")
}

// holdSkills acquires per-skill locks in sorted path order to avoid deadlocks.
func (s *Scope) holdSkills(ctx context.Context, names []string) (context.Context, func(), error) {
	var paths []string
	for _, name := range names {
		if p := s.skillLock(name); !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	var releases []func()
	release := func() {
		for _, r := range slices.Backward(releases) {
			r()
		}
	}
	for _, p := range paths {
		next, r, err := hold(ctx, p)
		if err != nil {
			release()
			return ctx, nil, err
		}
		ctx = next
		releases = append(releases, r)
	}
	return ctx, release, nil
}

// apply dispatches a single skill_manage operation.
func (s *Scope) apply(ctx context.Context, op Op) (Result, error) {
	switch op.Action {
	case "create":
		return s.create(ctx, op.Name, strs.Deref(op.Content), op.Category)
	case "edit":
		return s.edit(ctx, op.Name, strs.Deref(op.Content))
	case "patch":
		if set(op.Content) && (set(op.OldString) || op.NewString != nil) {
			return failure(eitherOr, nil), nil
		}
		if set(op.Content) {
			return s.edit(ctx, op.Name, *op.Content)
		}
		return s.patch(ctx, op)
	case "delete":
		return s.delete(ctx, op.Name, op.AbsorbedInto)
	case "write_file":
		return s.writeFile(ctx, op.Name, strs.Deref(op.FilePath), op.FileContent)
	case "remove_file":
		return s.removeFile(ctx, op.Name, strs.Deref(op.FilePath))
	}
	return failure(fmt.Sprintf("Unknown action '%s'. Use: create, edit, patch, delete, write_file, remove_file", op.Action), nil), nil
}

// recorded logs the change to the ledger, clears caches, and updates usage metrics.
func (s *Scope) recorded(ctx context.Context, op Op, result Result, before []Item) {
	evidence := map[string]any{}
	archived, _ := result["_archived"].(bool)
	if op.Action == "delete" {
		evidence["absorbed_into"] = op.AbsorbedInto
		evidence["archived"] = archived
	}
	if s.Session != "" {
		evidence["session_id"] = s.Session
	}
	if set(op.FilePath) {
		evidence["file_path"] = *op.FilePath
	}
	after, _ := s.Find(op.Name)
	s.log(ctx, op.Action, op.Name, change{before: before, captured: true, after: after, evidence: evidence})
	s.registry.Forget()
	switch op.Action {
	case "create":
		s.Created(ctx, op.Name, reviewing(ctx) != nil)
	case "patch", "edit", "write_file", "remove_file":
		s.patched(ctx, op.Name, op.Action)
	case "delete":
		if !archived {
			s.drop(ctx, op.Name)
		}
	}
}

// summarized formats a one-line approval summary for a single operation or batch.
func summarized(ops []Op) string {
	if len(ops) == 1 {
		return gist(ops[0])
	}
	var names []string
	actions := make([]string, len(ops))
	for i, op := range ops {
		actions[i] = op.Action
		if !slices.Contains(names, op.Name) {
			names = append(names, op.Name)
		}
	}
	return fmt.Sprintf("batch(%d ops: %s) on %s", len(ops), strings.Join(actions, ", "), strings.Join(sortedList(names), ", "))
}

// gist formats a concise summary line for a single skill_manage operation.
func gist(op Op) string {
	content := strs.Deref(op.Content)
	switch {
	case (op.Action == "create" || op.Action == "edit" || op.Action == "patch") && content != "":
		fm, _ := Parse(content)
		description := strs.Line(fm.Description())
		n := utf8.RuneCountInString(content)
		size := fmt.Sprintf("%d chars", n)
		if n >= 1024 {
			size = fmt.Sprintf("%d KB", n/1024+1)
		}
		verb := "rewrite"
		if op.Action == "create" {
			verb = "create"
		}
		if description != "" {
			description = ": " + description
		}
		return fmt.Sprintf("%s skill '%s'%s (%s)", verb, op.Name, description, size)
	case op.Action == "patch":
		added, removed := 0, 0
		if set(op.OldString) {
			removed = strings.Count(*op.OldString, "\n") + 1
		}
		if set(op.NewString) {
			added = strings.Count(*op.NewString, "\n") + 1
		}
		target := strs.Deref(op.FilePath)
		if target == "" {
			target = "SKILL.md"
		}
		return fmt.Sprintf("patch skill '%s' %s (+%d/-%d lines)", op.Name, target, added, removed)
	case op.Action == "write_file":
		return fmt.Sprintf("write %s in skill '%s'", strs.Deref(op.FilePath), op.Name)
	case op.Action == "remove_file":
		return fmt.Sprintf("remove %s from skill '%s'", strs.Deref(op.FilePath), op.Name)
	case op.Action == "delete":
		return fmt.Sprintf("delete skill '%s'", op.Name)
	}
	return fmt.Sprintf("%s skill '%s'", op.Action, op.Name)
}

// requirement is a mandatory string argument that an action takes, with the error message shown when it is missing.
type requirement struct {
	arg     string
	null    bool
	message string
}

// requirements returns the mandatory string arguments of action.
func requirements(action string) []requirement {
	switch action {
	case "create":
		return []requirement{{"content", false, "content is required for 'create'. Provide the full SKILL.md text (frontmatter + body)."}}
	case "edit":
		return []requirement{{"content", false, "content is required for a full rewrite. Provide the full updated SKILL.md text."}}
	case "write_file":
		return []requirement{{"file_path", false, "file_path is required for 'write_file'. Example: 'references/api-guide.md'"},
			{"file_content", true, "file_content is required for 'write_file'."}}
	case "remove_file":
		return []requirement{{"file_path", false, "file_path is required for 'remove_file'."}}
	}
	return nil
}

// slots maps content field names to the actions that use them.
var slots = [][2]string{{"content", "create (and a full-rewrite patch)"}, {"new_string", "a targeted patch (with old_string)"}, {"file_content", "write_file"}}

// slotted holds the content slots an action accepts and the corrective guidance naming them.
type slotted struct {
	slots       []string
	destination string
}

// readsOf returns the content slots action accepts with their corrective guidance, and reports whether action takes content.
func readsOf(action string) (slotted, bool) {
	switch action {
	case "create", "edit":
		return slotted{[]string{"content"}, "'content'"}, true
	case "patch":
		return slotted{[]string{"content", "new_string"}, "old_string/new_string (targeted) or 'content' (full rewrite, last resort)"}, true
	case "write_file":
		return slotted{[]string{"file_content"}, "'file_content'"}, true
	}
	return slotted{}, false
}

// arg returns the named string argument pointer from op.
func (op Op) arg(name string) *string {
	switch name {
	case "content":
		return op.Content
	case "file_path":
		return op.FilePath
	case "file_content":
		return op.FileContent
	case "old_string":
		return op.OldString
	case "new_string":
		return op.NewString
	}
	return nil
}

// misplaced builds a hint when text is provided in a field unused by op.Action.
func misplaced(op Op) string {
	read, ok := readsOf(op.Action)
	if !ok {
		return ""
	}
	var carried []string
	for _, slot := range slots {
		if !slices.Contains(read.slots, slot[0]) && op.arg(slot[0]) != nil {
			carried = append(carried, fmt.Sprintf("'%s' (that key is for %s)", slot[0], slot[1]))
		}
	}
	if len(carried) == 0 {
		return ""
	}
	return fmt.Sprintf(" Note: this op includes %s. Move that text to %s.", strings.Join(carried, " and "), read.destination)
}

// shapeError validates required and mutually exclusive arguments for op.
func shapeError(op Op) string {
	for _, req := range requirements(op.Action) {
		v := op.arg(req.arg)
		if req.null && v == nil || !req.null && !set(v) {
			return req.message + misplaced(op)
		}
	}
	if op.Action == "patch" {
		content, old := set(op.Content), set(op.OldString)
		switch {
		case content && (old || op.NewString != nil):
			return eitherOr
		case !old && !content:
			return needsOld + misplaced(op)
		case !content && op.NewString == nil:
			return needsNew
		}
	}
	return ""
}

// toolError builds an unsuccessful Result for argument validation errors.
func toolError(message string) Result {
	return Result{"success": false, "error": message}
}

// one executes a single operation through preflight, approval, validation, locking, and recording.
func (s *Scope) one(ctx context.Context, op Op, approved bool) (Result, error) {
	if refused := s.preflight(ctx, op.Action, op.Name); refused != nil {
		return refused, nil
	}
	if !approved {
		if refused := s.approve(ctx, gist(op), []Op{op}); refused != nil {
			return refused, nil
		}
	}
	if problem := shapeError(op); problem != "" {
		return toolError(problem), nil
	}
	checked := op.Name
	if op.Action != "create" && op.Name != "" {
		checked = filepath.Base(op.Name)
	}
	if problem := nameError(checked); problem != "" {
		return failure(problem, nil), nil
	}
	locked, release, err := s.holdSkills(ctx, []string{op.Name})
	if err != nil {
		return nil, err
	}
	defer release()
	dir, _ := s.Find(op.Name)
	before := s.capture(dir, op.Name)
	s.started(ctx)
	result, err := s.apply(locked, op)
	if err != nil {
		return nil, err
	}
	if result.OK() {
		s.recorded(locked, op, result, before)
	}
	return result, nil
}

// Manage executes a single skill_manage operation.
func (s *Scope) Manage(ctx context.Context, op Op) (Result, error) {
	return s.one(ctx, op, false)
}

// Batch executes multiple skill_manage operations atomically.
func (s *Scope) Batch(ctx context.Context, ops []Op) (Result, error) {
	return s.batchOf(ctx, ops, false)
}

// batchOf executes skill_manage operations atomically, skipping approval if already approved.
func (s *Scope) batchOf(ctx context.Context, ops []Op, approved bool) (Result, error) {
	if len(ops) == 0 {
		return toolError("operations must be a non-empty array."), nil
	}
	if len(ops) > maxOps {
		return toolError(fmt.Sprintf("operations is capped at %d ops per call.", maxOps)), nil
	}
	if i := slices.IndexFunc(ops, func(op Op) bool { return op.Action == "delete" }); i >= 0 {
		if len(ops) != 1 {
			return toolError("delete must be the SOLE op in its call because it can't be rolled back together with other ops."), nil
		}
		if ops[0].Name == "" {
			return toolError("operations[0] (delete) needs a 'name'."), nil
		}
		return s.one(ctx, Op{Action: "delete", Name: ops[0].Name, AbsorbedInto: ops[0].AbsorbedInto}, approved)
	}
	if refused := s.validate(ctx, ops); refused != nil {
		return refused, nil
	}
	var names []string
	for _, op := range ops {
		if !slices.Contains(names, op.Name) {
			names = append(names, op.Name)
		}
	}
	summary := summarized(ops)
	if !approved {
		if refused := s.approve(ctx, summary, ops); refused != nil {
			return refused, nil
		}
	}
	locked, release, err := s.holdSkills(ctx, names)
	if err != nil {
		return nil, err
	}
	defer release()
	// A batch is one operation, so it starts once, here, and none of its writes starts again.
	s.started(ctx)
	return s.batch(context.WithValue(locked, startedKey{}, true), ops, names)
}

// batchActions lists actions allowed inside an atomic batch (delete must run alone).
var batchActions = []string{"create", "patch", "remove_file", "write_file"}

// validate checks batch operations for argument errors, ordering constraints, and conflicting overwrites.
func (s *Scope) validate(ctx context.Context, ops []Op) Result {
	fail := func(i int, message string) Result { return toolError(fmt.Sprintf("operations[%d]%s", i, message)) }
	var seen []string
	for i, op := range ops {
		switch {
		case op.Action == "":
			return fail(i, " needs an 'action'.")
		case !slices.Contains(batchActions, op.Action):
			return fail(i, fmt.Sprintf(": unknown action '%s'. Batchable: %s. A delete goes alone in its call.", op.Action, strings.Join(batchActions, ", ")))
		case op.Name == "":
			return fail(i, " needs a 'name' (the skill it targets).")
		}
		if problem := shapeError(op); problem != "" {
			return fail(i, fmt.Sprintf(" (%s on '%s'): %s", op.Action, op.Name, problem))
		}
		if op.Action == "create" {
			if problem := categoryError(op.Category); problem != "" {
				return fail(i, fmt.Sprintf(" (%s on '%s'): %s", op.Action, op.Name, problem))
			}
			if slices.Contains(seen, op.Name) {
				return fail(i, fmt.Sprintf(": create for '%s' must precede that skill's other ops.", op.Name))
			}
		}
		seen = append(seen, op.Name)
		if refused := s.preflight(ctx, op.Action, op.Name); refused != nil {
			return refused
		}
	}
	touched := map[[2]string]bool{}
	for i, op := range ops {
		rewrite := op.Action == "patch" && set(op.Content)
		target := "SKILL.md"
		if file := strings.TrimSpace(strs.Deref(op.FilePath)); op.Action != "create" && !rewrite && file != "" {
			target = path.Clean(strings.TrimLeft(file, "/"))
		}
		key := [2]string{op.Name, target}
		if (op.Action == "create" || op.Action == "write_file" || op.Action == "remove_file" || rewrite) && touched[key] {
			return fail(i, fmt.Sprintf(": %s on '%s' of skill '%s': an earlier op in this batch already touched that file, and this op would silently discard its work. One destructive op (write_file, remove_file or a full rewrite) per file per batch. Put it first, or fold the change in. Patch chains are fine.", op.Action, target, op.Name))
		}
		touched[key] = true
	}
	return nil
}

// snapshot stores a pre-batch backup of a skill directory.
type snapshot struct {
	name string
	// Existing skill directory, or empty if created by the batch.
	dir string
	// Path to the backup copy, or empty if the skill did not exist.
	copy string
	// True if the target directory for a create already existed empty.
	existed bool
}

// batch executes validated operations and restores all touched skills if any operation fails.
func (s *Scope) batch(ctx context.Context, ops []Op, names []string) (Result, error) {
	root, err := os.MkdirTemp("", "skill_batch_")
	if err != nil {
		return nil, err
	}
	creates := map[string]string{}
	for _, op := range ops {
		if op.Action == "create" {
			category, _ := op.Category.(string)
			creates[op.Name] = s.newDir(op.Name, strings.TrimSpace(category))
		}
	}
	var snapshots []snapshot
	for _, name := range names {
		dir, found := s.Find(name)
		snap := snapshot{name: name, dir: dir}
		if found && fsx.IsDir(dir) {
			snap.copy = filepath.Join(root, name)
			// The snapshot only serves this batch, which removes it when done, so it is never flushed to the disk.
			if err := mirror(dir, snap.copy, nil); err != nil {
				os.RemoveAll(root)
				return toolError(fmt.Sprintf("Could not snapshot '%s' for atomic batch: %s", name, pathError(err))), nil
			}
		}
		target, creating := creates[name]
		snap.existed = !found && creating && fsx.IsDir(target)
		snapshots = append(snapshots, snap)
	}
	keep := false
	defer func() {
		if !keep {
			os.RemoveAll(root)
		}
	}()
	type applied struct {
		op     Op
		result Result
	}
	var done []applied
	for i, op := range ops {
		result, err := s.one(ctx, op, true)
		if err != nil {
			return nil, err
		}
		if !result.OK() {
			note, failed := s.rollback(snapshots, func(name string) []string {
				var out []string
				for _, a := range done {
					if a.op.Name == name && a.op.Action == "write_file" && set(a.op.FilePath) {
						out = append(out, path.Clean(strings.TrimLeft(*a.op.FilePath, "/")))
					}
				}
				return out
			})
			if failed {
				keep = true
			}
			out := Result{
				"success":                  false,
				"error":                    fmt.Sprintf("operations[%d] (%s on '%s') failed: %s The batch was aborted, %s.", i, op.Action, op.Name, strs.Full(cmp.Or(result.Text("error"), "unknown error")), note),
				"failed_index":             i,
				"completed_before_failure": i,
			}
			for key, value := range result {
				if _, taken := out[key]; !taken && value != nil {
					out[key] = value
				}
			}
			return out, nil
		}
		done = append(done, applied{op, result})
	}
	rows := make([]Result, len(done))
	for i, a := range done {
		row := Result{"name": a.op.Name, "action": a.op.Action, "file_path": a.op.FilePath, "success": true}
		for _, key := range []string{"lint_warnings", "lint_hint"} {
			if v, ok := a.result[key]; ok && v != nil {
				row[key] = v
			}
		}
		rows[i] = row
	}
	return Result{"success": true, "operations_applied": len(done), "results": rows}, nil
}

// rollback restores all snapshots after a failed batch, returning status text and failure flag.
func (s *Scope) rollback(snapshots []snapshot, written func(name string) []string) (string, bool) {
	var notes []string
	for _, snap := range snapshots {
		after, _ := s.Find(snap.name)
		if err := restoreSnapshot(snap, after, written(snap.name)); err != nil {
			note := fmt.Sprintf("ROLLBACK FAILED for '%s' (%s)", snap.name, pathError(err))
			if snap.copy != "" {
				note += fmt.Sprintf(" (snapshot preserved at '%s')", snap.copy)
			}
			notes = append(notes, note)
		}
	}
	s.registry.Forget()
	if len(notes) == 0 {
		return "all touched skills rolled back", false
	}
	return strings.Join(notes, "; "), true
}

// restoreSnapshot restores a single skill from its pre-batch snapshot.
func restoreSnapshot(snap snapshot, after string, written []string) error {
	present := after != "" && fsx.IsDir(after)
	if snap.copy == "" {
		if !present {
			return nil
		}
		if !snap.existed {
			return os.RemoveAll(after)
		}
		for _, rel := range append([]string{"SKILL.md"}, written...) {
			target := filepath.Join(after, filepath.FromSlash(rel))
			os.Remove(target)
			for parent := filepath.Dir(target); parent != after && fsx.Within(parent, after); parent = filepath.Dir(parent) {
				os.Remove(parent)
			}
		}
		os.Remove(after)
		return nil
	}
	// The restored skill is on the disk before the batch removes its snapshot, so a crash never loses both.
	b := fsx.NewBatch(snap.dir)
	if !present {
		if err := mirror(snap.copy, snap.dir, b); err != nil {
			return err
		}
		return b.Commit(context.Background())
	}
	aside := after + ".rollback-broken"
	os.RemoveAll(aside)
	if err := os.Rename(after, aside); err != nil {
		return err
	}
	err := mirror(snap.copy, snap.dir, b)
	if err == nil {
		err = b.Commit(context.Background())
	}
	if err != nil {
		os.RemoveAll(snap.dir)
		os.Rename(aside, snap.dir)
		return err
	}
	return os.RemoveAll(aside)
}

// ConfigVar describes a skill configuration variable declared in frontmatter.
type ConfigVar struct {
	Key         string `json:"key"`
	Description string `json:"description"`
	Default     any    `json:"default,omitempty"`
	Prompt      string `json:"prompt"`
	// Split mode name from config.SplitNames for string-encoded lists (defaults to words).
	Split string `json:"split,omitempty"`
	// Name of the skill that declared this variable.
	Skill string `json:"skill,omitempty"`
}

// configVars parses deduplicated ConfigVar definitions from frontmatter.
func configVars(fm Frontmatter) []ConfigVar {
	var out []ConfigVar
	for _, item := range entries(fm.Meta()["config"]) {
		m := mapping(item)
		key, description := clean(m["key"]), clean(m["description"])
		if key == "" || description == "" || slices.ContainsFunc(out, func(v ConfigVar) bool { return v.Key == key }) {
			continue
		}
		v := ConfigVar{Key: key, Description: description, Default: m["default"], Prompt: description, Split: clean(m["split"])}
		if prompt := clean(m["prompt"]); prompt != "" {
			v.Prompt = prompt
		}
		out = append(out, v)
	}
	return out
}

// declaredConfig collects unique ConfigVars declared by enabled, platform-compatible profile skills.
func (s *Scope) declaredConfig() []ConfigVar {
	var out []ConfigVar
	for _, e := range s.declaring() {
		for _, v := range configVars(e.Frontmatter) {
			if !slices.ContainsFunc(out, func(o ConfigVar) bool { return o.Key == v.Key }) {
				v.Skill = e.Name
				out = append(out, v)
			}
		}
	}
	return out
}

// declaring returns non-project, enabled, platform-compatible skill entries.
func (s *Scope) declaring() []Entry {
	disabled := s.Disabled()
	return slices.DeleteFunc(s.catalog(true, true), func(e Entry) bool {
		return e.Tier == TierProject || disabled[e.Name] || !platformMatches(e.Frontmatter["platforms"])
	})
}

// configKey returns the config key for a skill config variable.
func configKey(key string) string {
	return skillsconfig.Values + "." + strings.ToLower(key)
}

var homeVariable = lazyRegexp(`\$(?:\{HOME\}|HOME)`)

// resolved resolves current values for vars from profile config or defaults, expanding ~ and $HOME.
func (s *Scope) resolved(vars []ConfigVar) map[string]any {
	out := map[string]any{}
	for _, v := range vars {
		value := s.Config.Get(configKey(v.Key))
		if text, isText := value.(string); value == nil || isText && strings.TrimSpace(text) == "" {
			value = v.Default
			if value == nil {
				value = ""
			}
		}
		if text, isText := value.(string); isText && strings.ContainsAny(text, "~$") {
			value = s.expandHome(text)
		}
		out[v.Key] = value
	}
	return out
}

// expandHome expands ~ and $HOME using the skill command environment, then expands other variables.
func (s *Scope) expandHome(value string) string {
	if home := s.environment()["HOME"]; home != "" {
		value = fsx.Expand(value, home)
		var b strings.Builder
		last := 0
		for _, m := range homeVariable().FindAllStringIndex(value, -1) {
			if m[1] < len(value) && value[m[1]] != '/' && value[m[1]] != '\\' {
				continue
			}
			b.WriteString(value[last:m[0]])
			b.WriteString(home)
			last = m[1]
		}
		value = b.String() + value[last:]
	}
	return fsx.ExpandHome(s.expandVars(value))
}

// ConfigSettings builds config.Setting definitions for all declared skill config variables.
func (s *Scope) ConfigSettings() []config.Setting {
	var out []config.Setting
	for _, v := range s.declaredConfig() {
		var fallback any = ""
		if v.Default != nil {
			fallback = v.Default
		}
		// Convert homogeneous scalar list defaults to []string so config reads them consistently.
		if items, isList := fallback.([]any); isList {
			if texts, ok := textItems(items); ok {
				fallback = texts
			}
		}
		help := ""
		if v.Description != v.Prompt {
			help = v.Description
		}
		split, _ := config.SplitNamed(v.Split)
		out = append(out, config.Setting{Key: configKey(v.Key), Title: v.Key, About: strs.Sentence(v.Prompt), Help: help, Skill: v.Skill,
			Default: fallback, Split: split})
	}
	return out
}

// textItems converts a slice of scalars to strings, returning false if any element is non-scalar.
func textItems(items []any) ([]string, bool) {
	out := make([]string, 0, len(items))
	for _, item := range items {
		switch item.(type) {
		case string, int, int64, float64, bool:
			out = append(out, fmt.Sprint(item))
		default:
			return nil, false
		}
	}
	return out, true
}
