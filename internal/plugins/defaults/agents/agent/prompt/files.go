package prompt

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Minimum/fallback character limit for loaded context files.
	contextFileChars = 20000
	// Maximum character limit for any context file regardless of context window size.
	contextFileCeiling = 500000
	// Fraction of the model context window allocated per context file (at 4 chars/token).
	contextFileShare  = 0.06
	charsPerToken     = 4
	truncateHeadShare = 0.7
	truncateTailShare = 0.2
	// Maximum number of omitted Markdown headings listed in the truncation marker.
	omittedHeadingsShown = 15
)

// InstructionFiles lists supported project instruction filenames grouped by precedence order (icebath, agents, claude, cursor).
var InstructionFiles = [][]string{{".icebath.md", "ICEBATH.md"}, {"AGENTS.override.md", "AGENTS.md", "agents.md"},
	{"CLAUDE.md", "claude.md", ".claude" + string(filepath.Separator) + "CLAUDE.md"}, {".cursorrules"}}

// Indices into InstructionFiles by instruction format.
const (
	icebathKind = iota
	agentsKind
	claudeKind
	cursorKind
)

// Glob pattern for Cursor rule files relative to a workspace directory.
const CursorRules = ".cursor" + string(filepath.Separator) + "rules" + string(filepath.Separator) + "*.mdc"

// Markers used in place of blocked or truncated context file content.
const (
	BlockedMark = "[BLOCKED: "
	CutMark     = "[...truncated "
)

// Label and fallback filename used when truncating a chain of AGENTS.md files.
const (
	chainName  = "AGENTS.md (directory chain)"
	agentsFile = "AGENTS.md"
)

// Reads path as UTF-8 with normalized LF line endings, returning false if missing, non-regular, invalid UTF-8, or exceeding the read timeout. Notifies the user on timeout so slow mounts cannot stall prompt assembly.
func read(ctx context.Context, env *prompt.Env, path string) (string, bool) {
	if !fsx.IsFile(path) {
		return "", false
	}
	type outcome struct {
		text string
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		data, err := os.ReadFile(path)
		if err == nil && !utf8.Valid(data) {
			err = fmt.Errorf("%s is not valid UTF-8", path)
		}
		data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
		done <- outcome{strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(data)), err}
	}()
	wait := env.Config.GetDuration(agentconfig.ContextFileReadTimeout)
	if wait <= 0 {
		wait = agentconfig.ContextFileWait
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case result := <-done:
		// Discard partial or non-UTF-8 reads so prompt loading matches the context source listing.
		if result.err != nil {
			return "", false
		}
		return result.text, true
	case <-timer.C:
		env.Notify(fmt.Sprintf("Project file %s took longer than %s to read and was skipped. Raise %s in /settings if it needs more time.", path,
			strs.Span(wait), agentconfig.ContextFileReadTimeout))
	case <-ctx.Done():
	}
	return "", false
}

// Computes the character limit for a context file from config or a fraction of env.ContextLength.
func limit(env *prompt.Env) int {
	if set := env.Config.GetInt(agentconfig.ContextFileMaxChars); set > 0 {
		return set
	}
	if env.ContextLength <= 0 {
		return contextFileChars
	}
	return max(contextFileChars, min(int(float64(env.ContextLength*charsPerToken)*contextFileShare), contextFileCeiling))
}

// Computes head and tail rune budgets when truncating to most characters.
func kept(most int) (int, int) {
	return int(float64(most) * truncateHeadShare), int(float64(most) * truncateTailShare)
}

// Truncates content to limit(env) and notifies the user if truncated.
func truncate(env *prompt.Env, content, name, path string) string {
	return cut(env, content, name, path, limit(env))
}

// Truncates content to at most most runes, inserting a marker listing omitted headings and the full path.
func cut(env *prompt.Env, content, name, path string, most int) string {
	runes := []rune(content)
	if len(runes) <= most {
		return content
	}
	env.Notify(fmt.Sprintf("Project file %s was truncated (%s exceeds the %s limit). Trim the file, raise %s in /settings, or use a model with "+
		"a larger context window.", name, strs.Counted(float64(len(runes)), "characters"), strs.Number(float64(most)),
		agentconfig.ContextFileMaxChars))
	head, tail := kept(most)
	sections := ""
	if omitted := omittedHeadings(runes, head, len(runes)-tail); len(omitted) > 0 {
		sections = " Omitted sections: " + strings.Join(omitted, "; ") + "."
	}
	return string(runes[:head]) + fmt.Sprintf("\n\n"+CutMark+"%s: kept %d+%d of %d chars. The middle is omitted.%s If you need the full "+
		"instructions, read the complete file with the read_file tool: %s]\n\n", name, head, tail, len(runes), sections, path) + string(runes[len(runes)-tail:])
}

// heading matches a Markdown heading line, compiled on first use.
var heading = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^#{1,6} \S`) })

// Extracts Markdown headings within [start, end) rune offsets, ignoring fenced code blocks.
func omittedHeadings(runes []rune, start, end int) []string {
	var headings []string
	offset, fenced, headed := 0, false, heading()
	for line := range strings.Lines(string(runes)) {
		stripped := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(stripped, "```") || strings.HasPrefix(stripped, "~~~"):
			fenced = !fenced
		case !fenced && start <= offset && offset < end && headed.MatchString(stripped):
			headings = append(headings, strings.TrimSpace(strings.TrimLeft(stripped, "#")))
		}
		offset += utf8.RuneCountInString(line)
	}
	if len(headings) > omittedHeadingsShown {
		return append(headings[:omittedHeadingsShown:omittedHeadingsShown], "...")
	}
	return headings
}

// Formats the placeholder notice for a context file blocked by prompt-injection detection.
func blockedText(name string, found []string) string {
	return fmt.Sprintf(BlockedMark+"%s contained potential prompt injection (%s). Content not loaded.]", name, strings.Join(found, ", "))
}

// Scans content for prompt-injection threats, replacing it with a block notice and notifying the user if flagged.
func scan(env *prompt.Env, content, name string) string {
	text, _ := screened(env, content, name)
	return text
}

// Scans content for prompt-injection threats and reports whether it was blocked.
func screened(env *prompt.Env, content, name string) (string, bool) {
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	found := env.Threats(content, prompt.Context)
	if len(found) == 0 {
		return content, false
	}
	env.Flag(prompt.Found{Source: prompt.SourceContext, From: "the project file " + name, Threats: found, Did: prompt.DidRemove,
		See: "Open " + name + " in your editor to read it."})
	return blockedText(name, found), true
}

// Formats a context file section, scanning for threats and truncating if needed.
func labelled(env *prompt.Env, content, label, name, path string) (string, prompt.SourceStatus) {
	scanned, blocked := screened(env, content, label)
	body := "## " + label + "\n\n" + scanned
	shown := truncate(env, body, name, path)
	switch {
	case blocked:
		return shown, prompt.SourceBlocked
	case shown != body:
		return shown, prompt.SourceTruncated
	}
	return shown, prompt.SourceLoaded
}

// Joins parts with separator, truncates to the limit, and updates statuses for any part that was cut.
func joined(env *prompt.Env, parts []string, separator, name, path string, statuses []prompt.SourceStatus, owners []int) string {
	whole := strings.Join(parts, separator)
	shown := truncate(env, whole, name, path)
	if shown == whole {
		return whole
	}
	head, tail := kept(limit(env))
	total := utf8.RuneCountInString(whole)
	start := 0
	for at, part := range parts {
		end := start + utf8.RuneCountInString(part)
		if end > head && start < total-tail && statuses[owners[at]] == prompt.SourceLoaded {
			statuses[owners[at]] = prompt.SourceTruncated
		}
		start = end + utf8.RuneCountInString(separator)
	}
	return shown
}

// Candidate context file discovered during directory traversal.
type candidate struct {
	kind                int
	label, path         string
	text                string
	refused, unreadable bool
}

// Loads project context instructions from the working directory unless IgnoreRules is enabled.
func (s sections) contextFiles(ctx context.Context, env *prompt.Env) string {
	if env.IgnoreRules {
		return ""
	}
	return ContextFiles(ctx, env, s.guards)
}

// ContextFiles loads project instructions from env.Cwd regardless of IgnoreRules, verifying symlinks resolve within the project and pass tool read guards.
// A hosted profile's folder is in its sandbox, so nothing is read from this machine for it.
func ContextFiles(ctx context.Context, env *prompt.Env, guards *tools.Registry) string {
	if env.Cwd == "" || hosted(env.Config) {
		return ""
	}
	s := sections{guards: guards}
	cwd := fsx.Resolved(env.Cwd)
	root := gitRoot(cwd)
	for kind := range InstructionFiles {
		if section, _ := render(env, cwd, kind, s.found(ctx, env, cwd, root, kind)); section != "" {
			return "# Project Context\n\nThe following project context files have been loaded and should be followed:\n\n" + section
		}
	}
	return ""
}

// hosted reports whether cfg's profile is hosted for a tenant. Its files live in its sandbox, so the prompt reads no project file, hint,
// or repository state from this machine for it.
func hosted(cfg *config.Config) bool {
	return cfg != nil && tools.HostedProfile(cfg)
}

// Renders the prompt section for one instruction kind and returns per-candidate statuses.
func render(env *prompt.Env, cwd string, kind int, found []candidate) (string, []prompt.SourceStatus) {
	statuses := make([]prompt.SourceStatus, len(found))
	var parts []string
	var owners []int
	for i, file := range found {
		if file.refused || file.text == "" {
			continue
		}
		switch kind {
		case icebathKind:
			section, status := labelled(env, frontmatterless(file.text), file.label, InstructionFiles[icebathKind][0], file.path)
			statuses[i] = status
			return section, statuses
		case claudeKind:
			section, status := labelled(env, file.text, file.label, InstructionFiles[claudeKind][0], file.path)
			statuses[i] = status
			return section, statuses
		case cursorKind:
			scanned, blocked := screened(env, file.text, file.label)
			statuses[i] = prompt.SourceLoaded
			if blocked {
				statuses[i] = prompt.SourceBlocked
			}
			parts, owners = append(parts, "## "+file.label+"\n\n"+scanned+"\n\n"), append(owners, i)
		default:
			// Deduplicate identical text (e.g. copies or symlinks) down the directory chain.
			if firstCopy(found, i) < i {
				continue
			}
			section, status := labelled(env, file.text, file.label, file.label, file.path)
			statuses[i] = status
			parts, owners = append(parts, section), append(owners, i)
		}
	}
	section := ""
	switch {
	case len(parts) == 0:
	case kind == cursorKind:
		section = joined(env, parts, "", InstructionFiles[cursorKind][0], filepath.Join(cwd, InstructionFiles[cursorKind][0]), statuses, owners)
	case len(parts) == 1:
		section = parts[0]
	default:
		// Enforce the single-file limit across the full directory chain.
		section = joined(env, parts, "\n\n", chainName, filepath.Join(cwd, agentsFile), statuses, owners)
	}
	// Propagate the first occurrence's status to deduplicated copies.
	for i, file := range found {
		if first := firstCopy(found, i); kind == agentsKind && file.text != "" && first < i {
			statuses[i] = statuses[first]
		}
	}
	return section, statuses
}

// Returns the index of the first candidate before i with identical text, or i if none.
func firstCopy(found []candidate, i int) int {
	for at := range i {
		if found[at].text == found[i].text {
			return at
		}
	}
	return i
}

// Discovers candidate instruction files of the given kind in cwd (or up to git root).
func (s sections) found(ctx context.Context, env *prompt.Env, cwd, root string, kind int) []candidate {
	anchor := cmp.Or(root, cwd)
	var out []candidate
	switch kind {
	case icebathKind:
		dirs := []string{cwd}
		if root != "" {
			dirs = ancestors(cwd)
		}
		for _, dir := range dirs {
			for _, name := range InstructionFiles[icebathKind] {
				path := filepath.Join(dir, name)
				if !fsx.IsFile(path) {
					continue
				}
				label, err := filepath.Rel(cwd, path)
				if err != nil || !filepath.IsLocal(label) {
					label = name
				}
				return []candidate{s.consider(ctx, env, kind, label, path, containment(anchor, dir))}
			}
			if dir == root {
				break
			}
		}
	case agentsKind:
		chain := []string{cwd}
		if root != "" && root != cwd {
			if rel, err := filepath.Rel(root, cwd); err == nil && filepath.IsLocal(rel) {
				chain = []string{root}
				for _, part := range strings.Split(rel, string(filepath.Separator)) {
					chain = append(chain, filepath.Join(chain[len(chain)-1], part))
				}
			}
		}
		for _, dir := range chain {
			from := len(out)
			for _, name := range InstructionFiles[agentsKind] {
				path := filepath.Join(dir, name)
				if !fsx.Exists(path) || again(out[from:], path) {
					continue
				}
				label := name
				if dir != cwd {
					if rel, err := filepath.Rel(cwd, path); err == nil {
						label = rel
					}
				}
				file := s.consider(ctx, env, kind, label, path, containment(anchor, dir))
				out = append(out, file)
				if file.text != "" {
					break
				}
			}
		}
	case claudeKind:
		for _, name := range InstructionFiles[claudeKind] {
			path := filepath.Join(cwd, name)
			if !fsx.Exists(path) || again(out, path) {
				continue
			}
			file := s.consider(ctx, env, kind, name, path, containment(anchor, cwd))
			out = append(out, file)
			if file.text != "" {
				break
			}
		}
	case cursorKind:
		name := InstructionFiles[cursorKind][0]
		paths := append([]string{filepath.Join(cwd, name)}, CursorRuleFiles(cwd)...)
		for i, path := range paths {
			if !fsx.Exists(path) {
				continue
			}
			label := name
			if i > 0 {
				label = filepath.ToSlash(filepath.Join(filepath.Dir(CursorRules), filepath.Base(path)))
			}
			out = append(out, s.consider(ctx, env, kind, label, path, containment(anchor, cwd)))
		}
	}
	return out
}

// Resolves and reads a candidate instruction file, skipping symlinks outside root or protected paths and notifying the user when skipped.
func (s sections) consider(ctx context.Context, env *prompt.Env, kind int, label, path, root string) candidate {
	file := candidate{kind: kind, label: label, path: path}
	target, ok := admitted(env.Config, s.guards, path, root)
	if !ok {
		file.refused = true
		log.Warn().Str("file", path).Str("root", root).Msg("Skipped project file resolving outside project root or to a protected path")
		env.Notify("Project file " + path + " was skipped because it resolves outside the project or to a protected file. Keep instructions inside the project for the agent to follow them.")
		return file
	}
	text, ok := read(ctx, env, target)
	file.text, file.unreadable = strings.TrimSpace(text), !ok
	return file
}

// Resolves symlinks for path and reports whether it stays within root and passes tool read guards.
func admitted(cfg *config.Config, guards *tools.Registry, path, root string) (string, bool) {
	target := fsx.Resolved(path)
	return target, fsx.Within(target, root) && guards.Unreadable(cfg, target) == ""
}

// Admitted resolves path relative to cwd and reports whether it stays within the project containment root and passes read guards.
func Admitted(cfg *config.Config, guards *tools.Registry, cwd, path string) (string, bool) {
	cwd = fsx.Resolved(cwd)
	return admitted(cfg, guards, path, containment(cmp.Or(gitRoot(cwd), cwd), cwd))
}

// Returns the containment root for a discovered file: anchor (git root or cwd), unless anchor contains the user's home directory, in which case containment is restricted to dir.
func containment(anchor, dir string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || fsx.Within(fsx.Resolved(home), anchor) {
		return dir
	}
	return anchor
}

// Reports whether path refers to the same file as an already discovered candidate (e.g. on case-insensitive filesystems).
func again(found []candidate, path string) bool {
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	for _, file := range found {
		if other, err := os.Stat(file.path); err == nil && os.SameFile(info, other) {
			return true
		}
	}
	return false
}

// CursorRuleFiles returns sorted .mdc files under .cursor/rules using ReadDir so special characters in folder paths are matched literally.
func CursorRuleFiles(folder string) []string {
	dir := filepath.Join(folder, filepath.Dir(CursorRules))
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, entry := range entries {
		if matched, _ := filepath.Match(filepath.Base(CursorRules), entry.Name()); matched {
			out = append(out, filepath.Join(dir, entry.Name()))
		}
	}
	return out
}

// Returns path followed by each parent directory up to the filesystem root.
func ancestors(path string) []string {
	chain := []string{path}
	for parent := filepath.Dir(path); parent != path; parent = filepath.Dir(path) {
		chain = append(chain, parent)
		path = parent
	}
	return chain
}

// Returns the nearest ancestor directory containing an accessible .git entry, or empty outside a repository.
func gitRoot(start string) string {
	for _, dir := range ancestors(fsx.Resolved(start)) {
		if fsx.Exists(filepath.Join(dir, ".git")) {
			return dir
		}
	}
	return ""
}

// Strips leading YAML front matter unless the block comprises the entire file.
func frontmatterless(content string) string {
	content = strings.TrimLeft(content, "\xef\xbb\xbf")
	if !strings.HasPrefix(content, "---") {
		return content
	}
	end := strings.Index(content[3:], "\n---")
	if end < 0 {
		return content
	}
	if body := strings.TrimLeft(content[3+end+4:], "\n"); body != "" {
		return body
	}
	return content
}
