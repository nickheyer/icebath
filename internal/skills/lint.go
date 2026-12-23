package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Lint describes an advisory authoring issue found in a skill.
type Lint struct {
	// Severity is "error" or "warning".
	Severity string `json:"severity"`
	Rule     string `json:"rule"`
	Message  string `json:"message"`
}

// shellTools maps shell utilities to preferred built-in agent tools.
var shellTools = [][2]string{
	{"grep", "search_files"}, {"rg", "search_files"}, {"cat", "read_file"}, {"head", "read_file"}, {"tail", "read_file"},
	{"sed", "patch"}, {"awk", "patch"}, {"find", "search_files (target='files')"}, {"ls", "search_files (target='files')"},
}

var (
	marketingWords  = []string{"powerful", "comprehensive", "seamless", "advanced", "cutting-edge", "state-of-the-art", "revolutionary", "robust"}
	posixPrimitives = []string{"fcntl", "termios", "os.setsid", "signal.SIGKILL", "osascript", "/proc/", "apt-get", "systemctl"}
	forbiddenFiles  = []string{"README.md", "CHANGELOG.md", "install.sh", ".env", ".env.example", ".gitignore"}
)

const (
	incidentMin      = 4
	incidentPerKChar = 0.5
	maxReferences    = 60
	bodyBudget       = 24_000
	wordClass        = `\p{L}\p{N}_`
)

var (
	codeBlock = lazyRegexp("(?s)```.*?```")
	lintName  = lazyRegexp(`^[a-z0-9][a-z0-9_-]*$`)
	incident  = sync.OnceValue(func() *regexp2.Regexp {
		return regexp2.MustCompile(`(?<![`+wordClass+`/])#\p{Nd}{3,6}(?![`+wordClass+`])|(?<![`+wordClass+`])(?:PR|issue)[`+spaceClass+
			`]*#?\p{Nd}{3,6}(?![`+wordClass+`])`, regexp2.None)
	})
	supportLink = lazyRegexp(`(references|templates|assets)/[` + wordClass + `./-]+`)
	whenToUse   = lazyRegexp(`(?m)^#+[` + spaceClass + `]+When to [Uu]se`)
)

func wordRune(r rune) bool { return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r) }

// wholeWord reports whether word appears in text bounded by non-word characters.
func wholeWord(text, word string) bool {
	first, _ := utf8.DecodeRuneInString(word)
	last, _ := utf8.DecodeLastRuneInString(word)
	for start := 0; start <= len(text); {
		i := strings.Index(text[start:], word)
		if i < 0 {
			return false
		}
		at, end := start+i, start+i+len(word)
		before, _ := utf8.DecodeLastRuneInString(text[:at])
		after, _ := utf8.DecodeRuneInString(text[end:])
		if (at == 0 || wordRune(before) != wordRune(first)) && (end == len(text) || wordRune(after) != wordRune(last)) {
			return true
		}
		_, size := utf8.DecodeRuneInString(text[at:])
		start = at + size
	}
	return false
}

// quoted formats values in typographic quotes joined with "and".
func quoted(values []string) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = "“" + v + "”"
	}
	return strs.And(parts)
}

func lintFrontmatter(fm Frontmatter, dir string, width int) []Lint {
	var out []Lint
	name := strings.TrimSpace(fm.Name(""))
	if name != "" && !lintName().MatchString(name) {
		out = append(out, Lint{"error", "name-format", fmt.Sprintf("The name %s can only contain lowercase letters, digits, hyphens and underscores.", name)})
	}
	if dir != "" && name != "" && name != filepath.Base(dir) {
		out = append(out, Lint{"error", "name-dir-mismatch", fmt.Sprintf("The name %s does not match its directory name %s. They must match.", name, filepath.Base(dir))})
	}
	description := strings.Trim(strings.TrimSpace(text(fm["description"])), `'"`)
	if n := utf8.RuneCountInString(description); n > width {
		out = append(out, Lint{"warning", "description-length", fmt.Sprintf("The description is %s, while the skill index shows only %s characters. Keep it to one sentence.", strs.Count(n, "character"), strs.Number(float64(width)))})
	}
	var hits []string
	for _, word := range marketingWords {
		if wholeWord(strings.ToLower(description), word) {
			hits = append(hits, word)
		}
	}
	if len(hits) > 0 {
		out = append(out, Lint{"warning", "description-marketing", fmt.Sprintf("The description uses promotional language (%s). Describe what the skill does instead.", quoted(hits))})
	}
	for _, key := range []string{"version", "author", "license"} {
		if _, ok := fm[key]; !ok {
			out = append(out, Lint{"warning", "missing-metadata", fmt.Sprintf("Frontmatter is missing %s.", key)})
		}
	}
	var meta map[string]any
	if top := mapping(fm["metadata"]); top != nil {
		for _, key := range metadataKeys {
			if m := mapping(top[key]); m != nil {
				meta = m
				break
			}
		}
	}
	if meta == nil {
		out = append(out, Lint{"warning", "missing-metadata", "Frontmatter is missing metadata.icebath with tags and related_skills."})
	} else if _, ok := meta["tags"]; !ok {
		out = append(out, Lint{"warning", "missing-metadata", "Frontmatter is missing metadata.icebath.tags."})
	}
	author := text(fm["author"])
	switch strings.ToLower(strings.TrimSpace(author)) {
	case "icebath", "agent", "icebath agent":
		// Lowercase "icebath" matches the skill-authoring standard used by shipped skills.
		if author != "icebath" {
			out = append(out, Lint{"warning", "author-caps", fmt.Sprintf("Author %q should be lowercase icebath or an author's real name.", author)})
		}
	}
	if platforms := fm["platforms"]; config.Truthy(platforms) {
		items, ok := platforms.([]any)
		if !ok {
			items = []any{platforms}
		}
		var bad []string
		for _, p := range items {
			switch strings.ToLower(text(p)) {
			case "linux", "macos", "windows", "darwin":
			default:
				bad = append(bad, text(p))
			}
		}
		if len(bad) > 0 {
			out = append(out, Lint{"warning", "platforms-value", fmt.Sprintf("Unsupported platform values %s. Use only darwin, linux, macos, or windows.", quoted(bad))})
		}
	}
	return out
}

func lintBody(body, dir string) []Lint {
	var out []Lint
	if n := utf8.RuneCountInString(body); n > bodyBudget {
		out = append(out, Lint{"warning", "oversized-body", fmt.Sprintf("The SKILL.md body is %s (about %s), which stays in context for the entire session. Keep always-loaded rules around 200 lines and move per-topic detail into linked files under references/.", strs.Count(n, "character"), strs.Count(n/4, "token"))})
	}
	prose := codeBlock().ReplaceAllString(body, "")
	for _, pair := range shellTools {
		if strings.Contains(prose, "`"+pair[0]+"`") {
			out = append(out, Lint{"warning", "shell-utility-reference", fmt.Sprintf("Text mentions %s; reference the %s tool instead.", pair[0], pair[1])})
		}
	}
	if !whenToUse().MatchString(body) {
		out = append(out, Lint{"warning", "missing-section", "Missing ## When to Use section near the top of the skill."})
	}
	refs, cited := 0, incident()
	for m, _ := cited.FindStringMatch(prose); m != nil; m, _ = cited.FindNextMatch(m) {
		refs++
	}
	if length := max(1, utf8.RuneCountInString(prose)); refs >= incidentMin && float64(refs)/float64(length)*1000 >= incidentPerKChar {
		out = append(out, Lint{"warning", "incident-log-shape", fmt.Sprintf("Text cites %s. State the general rule and rationale directly without issue backstory.", strs.Count(refs, "pull request or issue number"))})
	}
	if dir == "" {
		return out
	}
	seen := map[string]bool{}
	for _, rel := range supportLink().FindAllString(body, -1) {
		if seen[rel] || strings.Contains(rel, "*") || strings.HasSuffix(rel, "/") {
			continue
		}
		seen[rel] = true
		if !fsx.Exists(filepath.Join(dir, filepath.FromSlash(rel))) {
			out = append(out, Lint{"warning", "dangling-reference", fmt.Sprintf("Body links to %s, which does not exist in the skill directory.", rel)})
		}
	}
	return out
}

// walked returns all non-root paths under root in walk order.
func walked(root string) []string {
	var out []string
	filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
		if err == nil && p != root {
			out = append(out, p)
		}
		return nil
	})
	return out
}

func lintFiles(fm Frontmatter, dir string) []Lint {
	var out []Lint
	var offenders []string
	if scripts := filepath.Join(dir, "scripts"); !config.Truthy(fm["platforms"]) && fsx.IsDir(scripts) {
		for _, script := range walked(scripts) {
			ext := filepath.Ext(script)
			if !fsx.IsFile(script) || ext != ".py" && ext != ".sh" && ext != ".bash" {
				continue
			}
			data, err := os.ReadFile(script)
			if err != nil {
				continue
			}
			content := strings.TrimPrefix(strings.ToValidUTF8(string(data), ""), "\uFEFF")
			var hit []string
			for _, primitive := range posixPrimitives {
				if strings.Contains(content, primitive) {
					hit = append(hit, primitive)
				}
			}
			if len(hit) > 0 {
				offenders = append(offenders, filepath.Base(script)+" uses "+quoted(hit))
			}
		}
	}
	if len(offenders) > 0 {
		out = append(out, Lint{"warning", "platforms-gating", fmt.Sprintf("Scripts use Linux/macOS-only primitives without a platforms field: %s. Make them portable or add platforms: [linux, macos].", strings.Join(offenders, ", "))})
	}
	for _, name := range forbiddenFiles {
		if fsx.Exists(filepath.Join(dir, name)) {
			out = append(out, Lint{"warning", "forbidden-file", fmt.Sprintf("Skill includes %s; remove build tool or config files.", name)})
		}
	}
	if refs := filepath.Join(dir, "references"); fsx.IsDir(refs) {
		n := 0
		for _, p := range walked(refs) {
			base := filepath.Base(p)
			if runtime.GOOS == "windows" {
				base = strings.ToLower(base)
			}
			underscored := false
			for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == filepath.Separator }) {
				underscored = underscored || strings.HasPrefix(part, "_")
			}
			if strings.HasSuffix(base, ".md") && !underscored {
				n++
			}
		}
		if n > maxReferences {
			out = append(out, Lint{"warning", "references-sprawl", fmt.Sprintf("The references directory has %s, resembling a session log rather than topic references. Consolidate into topic rules and drop incident logs.", strs.Count(n, "file"))})
		}
	}
	return out
}

// lintText runs all applicable lint checks on SKILL.md content and its directory if provided.
func lintText(content, dir string, width int) []Lint {
	fm, body := Parse(content)
	out := append(lintFrontmatter(fm, dir, width), lintBody(body, dir)...)
	if dir != "" {
		out = append(out, lintFiles(fm, dir)...)
	}
	return out
}

// LintFile reads and lints a SKILL.md file and its directory.
func LintFile(skillMD string, width int) ([]Lint, error) {
	data, err := os.ReadFile(skillMD)
	if err != nil {
		return nil, err
	}
	return lintText(strings.TrimPrefix(strings.ToValidUTF8(string(data), ""), "\uFEFF"), filepath.Dir(skillMD), width), nil
}
