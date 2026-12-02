package migrate

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Hands each file below a folder, at any depth, to a function
func walk(dir string, each func(path string)) {
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			each(path)
		}
		return nil
	})
}

// Its instructions of every session, the file that overrides them first, and its memories, as the agent's notes
func (r *reading) memory() {
	for _, name := range []string{"AGENTS.override.md", "AGENTS.md"} {
		path := filepath.Join(r.root, name)
		text, err := migrate.ReadText(path)
		if err != nil {
			continue
		}
		if entries := migrate.Entries(text); len(entries) > 0 {
			r.add(migrate.Thing{Key: "memory/" + strings.ToLower(name), Title: "Its " + name, From: fsx.Tilde(path), Option: optMemory,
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

// Your prompts, each a skill that does as the prompt did
func (r *reading) prompts() {
	files, _ := filepath.Glob(filepath.Join(r.root, "prompts", "*.md"))
	slices.Sort(files)
	for _, path := range files {
		text, err := migrate.ReadText(path)
		if err != nil {
			r.note("icebath could not read " + fsx.Tilde(path) + ", so it stays out.")
			continue
		}
		fields, body := migrate.Frontmatter(text)
		if strings.TrimSpace(body) == "" {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
		slug := migrate.Slug(name, "prompt")
		description := strs.Filled(migrate.Text(fields["description"]), strs.Line(body))
		lead := "Do as the prompt /prompts:" + name + " of Codex did. What the person asked with it stands for $ARGUMENTS below, and its " +
			"words one by one for $1 to $9."
		written := map[string]string{"SKILL.md": migrate.SkillText(slug, "Prompt "+name, description, "# Prompt "+name+"\n\n"+lead+"\n\n"+
			strings.TrimSpace(body))}
		r.add(migrate.Thing{Key: "skill/" + slug, Title: "Prompt " + name, From: fsx.Tilde(path), Option: optPrompts,
			Value: migrate.Skill{Name: slug, Description: description, Files: written, Category: category}, Digest: migrate.FilesDigest(written)})
	}
}

// Your skills, each a folder holding SKILL.md, the skills Codex brings itself left
func (r *reading) skills() {
	for _, dir := range migrate.SkillFolders(filepath.Join(r.root, "skills"), true) {
		name := filepath.Base(dir)
		r.add(migrate.Thing{Key: "skill/" + migrate.Slug(name, "skill"), Title: "Skill " + name, From: fsx.Tilde(dir), Option: optSkills,
			Value: migrate.Skill{Name: name, Folder: dir, Category: category}, Digest: migrate.TreeDigest(dir, ".git", "node_modules", "__pycache__",
				".venv")})
	}
}

// A call of prefix_rule in a rules file of Codex, and the words it is given
var (
	ruleCall     = regexp.MustCompile(`prefix_rule\s*\(`)
	ruleDecision = regexp.MustCompile(`decision\s*=\s*["']([a-z_]+)["']`)
	rulePattern  = regexp.MustCompile(`pattern\s*=\s*\[`)
)

// The text of a call from its opening parenthesis to the one that closes it, strings read whole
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

// Reads the pattern of a rule, each a word or a list of words any of which stands there, as a list of the choices at each place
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

// Every command a pattern's choices make, each the choices of one place after another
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

// Commands its rules allow without asking and those they forbid, each with any arguments after it; those it asks before said
func (r *reading) rules() {
	files, _ := filepath.Glob(filepath.Join(r.root, "rules", "*.rules"))
	slices.Sort(files)
	var asked []string
	for _, path := range files {
		text, err := migrate.ReadText(path)
		if err != nil {
			r.note("icebath could not read " + fsx.Tilde(path) + ", so its rules stay out.")
			continue
		}
		for _, at := range ruleCall.FindAllStringIndex(text, -1) {
			body := call(text, at[1]-1)
			decision := "allow"
			if match := ruleDecision.FindStringSubmatch(body); match != nil {
				decision = match[1]
			}
			found := rulePattern.FindStringIndex(body)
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
		r.note("Codex asked before " + strings.Join(asked, ", ") + "; icebath asks before every command it is not told to run, so they ask " +
			"here too.")
	}
}
