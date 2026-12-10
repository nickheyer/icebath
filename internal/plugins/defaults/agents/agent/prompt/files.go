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
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Characters of a context file kept when the model's window is not known, and the least kept when it is
	contextFileChars = 20000
	// Most characters kept whatever the window
	contextFileCeiling = 500000
	// Share of the model's window one context file may take, at four characters a token
	contextFileShare  = 0.06
	charsPerToken     = 4
	truncateHeadShare = 0.7
	truncateTailShare = 0.2
	// Headings of a cut middle named in its marker, the rest summed up as "..."
	omittedHeadingsShown = 15
)

// Instruction files a folder may hold, by kind, in the order the prompt takes them: at the working folder the first kind with text is its
// project context, and a folder the agent's work first enters is hinted with its first file with text. The cursor rules kind takes the
// .mdc files of .cursor/rules after its file too
var InstructionFiles = [][]string{{".icebath.md", "ICEBATH.md"}, {"AGENTS.override.md", "AGENTS.md", "agents.md"},
	{"CLAUDE.md", "claude.md", filepath.Join(".claude", "CLAUDE.md")}, {".cursorrules"}}

// Kinds of instruction file, by their place in InstructionFiles
const (
	icebathKind = iota
	agentsKind
	claudeKind
	cursorKind
)

// Rules of the cursor rules kind besides its file, as a pattern of paths below a folder
var CursorRules = filepath.Join(".cursor", "rules", "*.mdc")

// Marks a context file starts with in place of its text when it looked like instructions slipped in by someone else, and the middle cut
// out of one too long starts with
const (
	BlockedMark = "[BLOCKED: "
	CutMark     = "[...truncated "
)

// Name the AGENTS.md files of a directory chain are cut under together, and the file its marker names to read
const (
	chainName  = "AGENTS.md (directory chain)"
	agentsFile = "AGENTS.md"
)

// Text of the file as UTF-8 with its line ends made \n, and false when it is missing, no regular file, unreadable, or slower to read than
// the context file wait. A slow file is told to the user so a stuck mount cannot stall the prompt. A pipe or a device is never read, as
// its read may never end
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
		// A read that failed part way or found no UTF-8 gives nothing, so what the prompt takes is what the list of context files calls read
		if result.err != nil {
			return "", false
		}
		return result.text, true
	case <-timer.C:
		env.Notify(fmt.Sprintf("⚠ The project file %s took longer than %s to read, so it was left out. Raise Project file wait with "+
			"/settings project file wait if it needs more time.", path, strs.Span(wait)))
	case <-ctx.Done():
	}
	return "", false
}

// Characters a context file keeps: the context file limit when it is set, otherwise a share of the model's window within the floor and
// ceiling
func limit(env *prompt.Env) int {
	if set := env.Config.GetInt(agentconfig.ContextFileMaxChars); set > 0 {
		return set
	}
	if env.ContextLength <= 0 {
		return contextFileChars
	}
	return max(contextFileChars, min(int(float64(env.ContextLength*charsPerToken)*contextFileShare), contextFileCeiling))
}

// Characters of the head and of the tail a text cut to the most characters keeps
func kept(most int) (int, int) {
	return int(float64(most) * truncateHeadShare), int(float64(most) * truncateTailShare)
}

// The content within the limit: its head and tail around a marker naming the headings of the middle left out and the file to read for
// all of it. A cut is told to the user
func truncate(env *prompt.Env, content, name, path string) string {
	return cut(env, content, name, path, limit(env))
}

// The content within the characters given, as truncate cuts it
func cut(env *prompt.Env, content, name, path string, most int) string {
	runes := []rune(content)
	if len(runes) <= most {
		return content
	}
	env.Notify(fmt.Sprintf("⚠ The project file %s was cut, because its %s are more than the limit of %s. Trim the file, raise Project file "+
		"limit with /settings project file limit, or use a model with a bigger context window.", name, strs.Counted(float64(len(runes)), "characters"),
		strs.Number(float64(most))))
	head, tail := kept(most)
	sections := ""
	if omitted := omittedHeadings(runes, head, len(runes)-tail); len(omitted) > 0 {
		sections = " Omitted sections: " + strings.Join(omitted, "; ") + "."
	}
	return string(runes[:head]) + fmt.Sprintf("\n\n"+CutMark+"%s: kept %d+%d of %d chars. The middle is omitted.%s If you need the full "+
		"instructions, read the complete file with the read_file tool: %s]\n\n", name, head, tail, len(runes), sections, path) + string(runes[len(runes)-tail:])
}

var heading = regexp.MustCompile(`^#{1,6} \S`)

// Markdown headings that start between the two character offsets, outside fenced code
func omittedHeadings(runes []rune, start, end int) []string {
	var headings []string
	offset, fenced := 0, false
	for line := range strings.Lines(string(runes)) {
		stripped := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(stripped, "```") || strings.HasPrefix(stripped, "~~~"):
			fenced = !fenced
		case !fenced && start <= offset && offset < end && heading.MatchString(stripped):
			headings = append(headings, strings.TrimSpace(strings.TrimLeft(stripped, "#")))
		}
		offset += utf8.RuneCountInString(line)
	}
	if len(headings) > omittedHeadingsShown {
		return append(headings[:omittedHeadingsShown:omittedHeadingsShown], "...")
	}
	return headings
}

// What a file the scanner found an injection in is loaded as in place of its text
func blockedText(name string, found []string) string {
	return fmt.Sprintf(BlockedMark+"%s contained potential prompt injection (%s). Content not loaded.]", name, strings.Join(found, ", "))
}

// The content, or in its place a notice that it was not loaded when it looks like an injection. A blocked file is told to the user
func scan(env *prompt.Env, content, name string) string {
	text, _ := screened(env, content, name)
	return text
}

// The content as scan gives it, and whether it was blocked
func screened(env *prompt.Env, content, name string) (string, bool) {
	content = strings.TrimPrefix(content, "\xef\xbb\xbf")
	found := prompt.Threats(content, prompt.Context)
	if len(found) == 0 {
		return content, false
	}
	env.Flag(prompt.Found{Source: prompt.SourceContext, From: "the project file " + name, Threats: found, Did: prompt.DidRemove,
		See: "Open " + name + " in your editor to read it."})
	return blockedText(name, found), true
}

// A context file under its label, scanned and cut to the limit, with what became of it: blocked when it looked like an injection, cut when
// the limit left part of it out, otherwise loaded whole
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

// The parts joined by the separator and cut to the limit as one, a part the cut leaves any of out marked cut among the statuses, which
// owners gives the place of each part in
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

// A context file the prompt considered: its kind, its label and path as found, and its trimmed text. Refused is a file left unread because
// it resolves outside its project or a guard of the tools refuses reading it, unreadable one whose read failed or ran out of time
type candidate struct {
	kind                int
	label, path         string
	text                string
	refused, unreadable bool
}

// Project instructions of the working directory: the first kind found of .icebath.md, AGENTS.md, CLAUDE.md and the cursor rules
func (s sections) contextFiles(ctx context.Context, env *prompt.Env) string {
	if env.IgnoreRules {
		return ""
	}
	return ContextFiles(ctx, env, s.guards)
}

// Project instructions of the env's folder whatever it says of rules, as a subagent's prompt carries those of the workspace it works in.
// A file is read only once its target, its links followed, lies in its project and no guard of the tools refuses reading it
func ContextFiles(ctx context.Context, env *prompt.Env, guards *tools.Registry) string {
	if env.Cwd == "" {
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

// The section the prompt carries of one kind's files, with the status of each file that holds text, in their order: a status is left
// empty for a file refused, empty or unreadable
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
			// The same text again down the chain, a copy or a link, is kept once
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
		// Each file was cut to the limit, and the chain is cut to it again so a deep tree cannot multiply it
		section = joined(env, parts, "\n\n", chainName, filepath.Join(cwd, agentsFile), statuses, owners)
	}
	// A copy of the chain kept once fares as its first copy
	for i, file := range found {
		if first := firstCopy(found, i); kind == agentsKind && file.text != "" && first < i {
			statuses[i] = statuses[first]
		}
	}
	return section, statuses
}

// Place of the first file before the one at i with the same text, i itself when there is none
func firstCopy(found []candidate, i int) int {
	for at := range i {
		if found[at].text == found[i].text {
			return at
		}
	}
	return i
}

// The context files of one kind the prompt considers in the working directory, in order, each read unless refused: the nearest
// .icebath.md or ICEBATH.md up to the repository's root; AGENTS.override.md, AGENTS.md or agents.md of each directory from that root down,
// an empty, unreadable or refused one giving way to the next name; the first CLAUDE.md with text; .cursorrules and the .mdc files of
// .cursor/rules. Root is the repository's root of the working directory, empty outside one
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

// The file as the prompt takes it: refused unread when its target, its links followed, lies outside the root or a guard of the tools
// refuses reading it, as a file tool's read is refused, otherwise the trimmed text of that target, read rather than the link so a link
// changed after the check cannot lead the read elsewhere. A refusal is told to the user
func (s sections) consider(ctx context.Context, env *prompt.Env, kind int, label, path, root string) candidate {
	file := candidate{kind: kind, label: label, path: path}
	target, ok := admitted(env.Config, s.guards, path, root)
	if !ok {
		file.refused = true
		log.Warn().Str("file", path).Str("root", root).Msg("Left out a project file that resolves outside its project or to a protected file")
		env.Notify("⚠ The project file " + path + " was left out, because it leads outside the project or to a file the tools may not " +
			"read. Keep the instructions in a file inside the project if the agent should follow them.")
		return file
	}
	text, ok := read(ctx, env, target)
	file.text, file.unreadable = strings.TrimSpace(text), !ok
	return file
}

// The target of a file, its links followed, and whether a context file may be read there: the target lies in the root and no guard of
// the tools refuses reading it
func admitted(cfg *config.Config, guards *tools.Registry, path, root string) (string, bool) {
	target := fsx.Resolved(path)
	return target, fsx.Within(target, root) && guards.Unreadable(cfg, target) == ""
}

// The target of a context file in the working directory, its links followed, and whether it may be read as the prompt reads one: the
// target lies in the directory's project and no guard of the tools refuses reading it
func Admitted(cfg *config.Config, guards *tools.Registry, cwd, path string) (string, bool) {
	cwd = fsx.Resolved(cwd)
	return admitted(cfg, guards, path, containment(cmp.Or(gitRoot(cwd), cwd), cwd))
}

// Folder a context file found in the directory must lie in, its links followed: the anchor, the repository's root or else the working
// directory, unless the user's home lies in it. Such a folder holds every file below the home, a download among them, so a file there must
// lie in its own directory, as it must where there is no home to tell by
func containment(anchor, dir string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || fsx.Within(fsx.Resolved(home), anchor) {
		return dir
	}
	return anchor
}

// Whether the path is a file found already, under a second name as a system that ignores case gives one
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

// The .mdc files of the folder's .cursor/rules, sorted by name. The folder is listed rather than matched as a pattern, so a path holding a
// character a pattern reads still finds them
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

// The directory and each one above it up to the root
func ancestors(path string) []string {
	chain := []string{path}
	for parent := filepath.Dir(path); parent != path; parent = filepath.Dir(path) {
		chain = append(chain, parent)
		path = parent
	}
	return chain
}

// Nearest directory at or above start that holds .git, empty outside a repository. A .git that cannot be looked at counts as none, so a
// folder the user may not read on the way up does not end the search
func gitRoot(start string) string {
	for _, dir := range ancestors(fsx.Resolved(start)) {
		if fsx.Exists(filepath.Join(dir, ".git")) {
			return dir
		}
	}
	return ""
}

// Markdown without a leading YAML front matter block, unless that block is all there is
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
