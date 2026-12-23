package migrate

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// walk invokes each for every non-directory file under dir.
func walk(dir string, each func(path string)) {
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			each(path)
		}
		return nil
	})
}

// memory imports AGENTS.override.md, AGENTS.md, and memories markdown files as agent notes.
func (r *reading) memory() {
	for _, name := range []string{"AGENTS.override.md", "AGENTS.md"} {
		path := filepath.Join(r.root, name)
		text, err := migrate.ReadText(path)
		if err != nil {
			continue
		}
		if entries := migrate.Entries(text); len(entries) > 0 {
			r.add(migrate.Thing{Key: "memory/" + strings.ToLower(name), Title: name, From: fsx.Tilde(path), Option: optMemory,
				Value: migrate.Memory{Entries: entries}})
		}
	}
	files, _ := filepath.Glob(filepath.Join(r.root, "memories", "*.md"))
	slices.Sort(files)
	for _, path := range files {
		text, err := migrate.ReadText(path)
		if err != nil {
			continue
		}
		if entries := migrate.Entries(text); len(entries) > 0 {
			r.add(migrate.Thing{Key: "memory/memories/" + filepath.Base(path), Title: "Memory " + strings.TrimSuffix(filepath.Base(path), ".md"),
				From: fsx.Tilde(path), Option: optMemory, Value: migrate.Memory{Entries: entries}})
		}
	}
}

// prompts converts Codex prompt markdown files into skills.
func (r *reading) prompts() {
	files, _ := filepath.Glob(filepath.Join(r.root, "prompts", "*.md"))
	slices.Sort(files)
	for _, path := range files {
		text, err := migrate.ReadText(path)
		if err != nil {
			r.note("Could not read " + fsx.Tilde(path) + "; skipping.")
			continue
		}
		fields, body := migrate.Frontmatter(text)
		if strings.TrimSpace(body) == "" {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		slug := migrate.Slug(name, "prompt")
		description := strs.Filled(migrate.Text(fields["description"]), strs.Line(body))
		lead := "Run the instructions for Codex prompt /prompts:" + name +
			". Treat user input as $ARGUMENTS and positional words as $1 through $9."
		written := map[string]string{"SKILL.md": migrate.SkillText(slug, "Prompt "+name, description, "# Prompt "+name+"\n\n"+lead+"\n\n"+
			strings.TrimSpace(body))}
		r.add(migrate.Thing{Key: "skill/" + slug, Title: "Prompt " + name, From: fsx.Tilde(path), Option: optPrompts,
			Value: migrate.Skill{Name: slug, Description: description, Files: written, Category: category}, Digest: migrate.FilesDigest(written)})
	}
}

// skills imports user skill folders containing SKILL.md, skipping built-in Codex skills.
func (r *reading) skills() {
	for _, dir := range migrate.SkillFolders(filepath.Join(r.root, "skills"), true) {
		name := filepath.Base(dir)
		r.add(migrate.Thing{Key: "skill/" + migrate.Slug(name, "skill"), Title: "Skill " + name, From: fsx.Tilde(dir), Option: optSkills,
			Value: migrate.Skill{Name: name, Folder: dir, Category: category}, Digest: migrate.TreeDigest(dir, ".git", "node_modules", "__pycache__",
				".venv")})
	}
}

// Regexes matching Codex prefix_rule() calls and their decision and pattern fields, compiled on first use.
var (
	ruleCall     = lazyRegexp(`prefix_rule\s*\(`)
	ruleDecision = lazyRegexp(`decision\s*=\s*["']([a-z_]+)["']`)
	rulePattern  = lazyRegexp(`pattern\s*=\s*\[`)
)

// call extracts the argument text of a parenthesized call starting at open, ignoring quoted delimiters.
func call(text string, open int) string {
	depth, quote := 0, byte(0)
	for i := open; i < len(text); i++ {
		c := text[i]
		switch {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return text[open+1 : i]
			}
		}
	}
	return text[open+1:]
}

// words parses a prefix_rule pattern list into token choices at each argument position.
func words(text string) [][]string {
	var out [][]string
	var current []string
	depth, quote := 0, byte(0)
	var word strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case quote != 0:
			switch {
			case c == '\\' && i+1 < len(text):
				i++
				word.WriteByte(text[i])
			case c == quote:
				quote = 0
				if depth == 2 {
					current = append(current, word.String())
				} else {
					out = append(out, []string{word.String()})
				}
				word.Reset()
			default:
				word.WriteByte(c)
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '[':
			depth++
			if depth == 2 {
				current = nil
			}
		case c == ']':
			if depth == 2 && len(current) > 0 {
				out = append(out, current)
			}
			depth--
			if depth == 0 {
				return out
			}
		}
	}
	return out
}

// commands expands token choice lists into every matching command prefix string.
func commands(choices [][]string) []string {
	out := []string{""}
	for _, place := range choices {
		var next []string
		for _, start := range out {
			for _, word := range place {
				next = append(next, strings.TrimSpace(start+" "+word))
			}
		}
		out = next
	}
	return out
}

// rules imports allow and forbidden command prefix rules from Codex .rules files.
func (r *reading) rules() {
	files, _ := filepath.Glob(filepath.Join(r.root, "rules", "*.rules"))
	slices.Sort(files)
	var asked []string
	calls, decisions, patterns := ruleCall(), ruleDecision(), rulePattern()
	for _, path := range files {
		text, err := migrate.ReadText(path)
		if err != nil {
			r.note("Could not read " + fsx.Tilde(path) + "; skipping rules.")
			continue
		}
		for _, at := range calls.FindAllStringIndex(text, -1) {
			body := call(text, at[1]-1)
			decision := "allow"
			if match := decisions.FindStringSubmatch(body); match != nil {
				decision = match[1]
			}
			found := patterns.FindStringIndex(body)
			if found == nil {
				continue
			}
			for _, command := range commands(words(body[found[1]-1:])) {
				if command == "" {
					continue
				}
				switch decision {
				case "allow", "forbidden":
					deny := decision == "forbidden"
					for _, pattern := range []string{command, command + " *"} {
						key, title := "rule/allow/"+pattern, "Run "+pattern+" without asking"
						if deny {
							key, title = "rule/deny/"+pattern, "Never run "+pattern
						}
						r.add(migrate.Thing{Key: key, Title: title, From: fsx.Tilde(path) + ", prefix_rule", Option: optRules,
							Value: migrate.Rule{Pattern: pattern, Deny: deny}})
					}
				default:
					asked = append(asked, command)
				}
			}
		}
	}
	if len(asked) > 0 {
		r.note("Codex prompted before " + strings.Join(asked, ", ") + "; icebath prompts before all unapproved commands by default.")
	}
}
