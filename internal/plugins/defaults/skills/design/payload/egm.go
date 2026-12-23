package payload

import (
	"bytes"
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/skills"
)

// EGM is the embedded folder name for Google's Elephant-Goldfish Model.
const EGM = "elephant-goldfish-model"

// Persona represents an EGM reviewer or orchestrator agent.
type Persona struct {
	Name        string
	Description string
	// Relative path under the EGM folder.
	File string
}

// EGMSkills returns sorted folder names for EGM skills containing SKILL.md.
func EGMSkills() []string {
	var out []string
	for _, rel := range Under(EGM + "/skills") {
		parts := strings.Split(strings.TrimPrefix(rel, EGM+"/skills/"), "/")
		if len(parts) == 2 && parts[1] == "SKILL.md" {
			out = append(out, parts[0])
		}
	}
	return out
}

// Personas returns sorted EGM personas parsed from agents/, failing on missing or duplicate names.
func Personas() ([]Persona, error) {
	var out []Persona
	seen := map[string]string{}
	for _, rel := range Under(EGM + "/agents") {
		if path.Ext(rel) != ".md" {
			continue
		}
		data, err := File(rel)
		if err != nil {
			return nil, err
		}
		fm, _ := skills.Parse(string(data))
		name := strings.TrimSpace(fm.Name(""))
		file := strings.TrimPrefix(rel, EGM+"/")
		if name == "" {
			return nil, fmt.Errorf("EGM persona %s is missing a name.", file)
		}
		if prior, twice := seen[name]; twice {
			return nil, fmt.Errorf("EGM personas %s and %s share the name %s.", prior, file, name)
		}
		seen[name] = file
		out = append(out, Persona{Name: name, Description: fm.Description(), File: file})
	}
	slices.SortFunc(out, func(a, b Persona) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Host subfolder and icebath guide path for EGM.
const (
	EGMHost  = "egm"
	egmGuide = "docs/icebath.md"
)

// Placeholder replaced with the plugin root path.
var pluginRoot = []byte("${CLAUDE_PLUGIN_ROOT}")

// Regex matching Markdown links, compiled on first use.
var link = lazyRegexp(`\[([^\]]+)\]\(([^\)]+)\)`)

// Harness guide reference and subagent delegation list replaced for icebath.
const (
	harnessLine = "In Claude Code or Cowork, read `${CLAUDE_PLUGIN_ROOT}/docs/claude.md` first."
	subagents   = "Codex: `spawn_agent`)"
)

// egmLayout writes the served EGM layout: individual skill and persona folders with adjacent agents/ and resources/, fixed relative
// links, resolved plugin root placeholders, icebath's guide reference, and delegate_task.
func egmLayout(t *Tree, files map[string]file) error {
	origin := map[string]string{}
	copyTree := func(prefix, dest string) {
		for _, rel := range Under(prefix) {
			name := path.Join(dest, strings.TrimPrefix(rel, prefix+"/"))
			files[name] = files["payload/"+rel]
			origin[name] = rel
		}
	}
	beside := func(dest string) {
		copyTree(EGM+"/agents", dest+"/agents")
		copyTree(EGM+"/resources", dest+"/resources")
	}
	host := "host/" + EGMHost
	copyTree(EGM, host)
	for _, dir := range EGMSkills() {
		beside(host + "/skills/" + dir)
	}
	personas, err := Personas()
	if err != nil {
		return err
	}
	for _, p := range personas {
		dest := host + "/personas/" + p.Name
		files[dest+"/SKILL.md"] = files["payload/"+EGM+"/"+p.File]
		origin[dest+"/SKILL.md"] = EGM + "/" + p.File
		beside(dest)
	}
	root := []byte(t.Payload(EGM))
	guide := t.Host(EGMHost + "/" + egmGuide)
	for name, rel := range origin {
		f := files[name]
		data := f.data
		if strings.HasSuffix(name, ".md") {
			data = relink(files, name, rel, data)
		}
		if promptBody(name) {
			data = bytes.ReplaceAll(data, pluginRoot, root)
		}
		if strings.HasPrefix(name, host+"/skills/") && strings.HasSuffix(name, "/SKILL.md") && strings.Count(name, "/") == 4 {
			harness := bytes.ReplaceAll([]byte(harnessLine), pluginRoot, root)
			data = bytes.Replace(data, harness, append(append(harness, "\nIn icebath, read `"...), []byte(filepath.ToSlash(guide)+"` first.")...), 1)
			data = bytes.ReplaceAll(data, []byte(subagents), []byte("Codex: `spawn_agent`; icebath: `delegate_task`)"))
		}
		if !bytes.Equal(data, f.data) {
			data = append(bytes.TrimRight(data, "\n"), []byte("\n\n"+changed+"\n")...)
		}
		files[name] = file{data: data, mode: f.mode}
	}
	files[host+"/"+egmGuide] = file{data: []byte(guideText(t)), mode: 0o644}
	return nil
}

// Notice appended to modified EGM files for Apache License compliance.
const changed = "<!-- Modified by icebath: fixed broken relative links in copied files, expanded the plugin root path, and added icebath's " +
	"guide and delegate_task. -->"

// relink rewrites relative links that do not resolve in the copied location to point to the original source file.
func relink(files map[string]file, name, rel string, data []byte) []byte {
	links := link()
	return links.ReplaceAllFunc(data, func(m []byte) []byte {
		sub := links.FindSubmatch(m)
		target, fragment, hasFragment := strings.Cut(strings.TrimSpace(string(sub[2])), "#")
		if target == "" || strings.Contains(target, ":") || path.IsAbs(target) || strings.ContainsAny(target, "{<") ||
			has(files, path.Join(path.Dir(name), target)) {
			return m
		}
		source := "payload/" + path.Join(path.Dir(rel), target)
		if !has(files, source) {
			return m
		}
		to, err := filepath.Rel(path.Dir(name), source)
		if err != nil {
			return m
		}
		to = filepath.ToSlash(to)
		if strings.HasSuffix(target, "/") {
			to += "/"
		}
		if hasFragment {
			to += "#" + fragment
		}
		return []byte("[" + string(sub[1]) + "](" + to + ")")
	})
}

// has reports whether slash path p exists as a file or folder prefix in files.
func has(files map[string]file, p string) bool {
	p = strings.TrimSuffix(p, "/")
	if _, ok := files[p]; ok {
		return true
	}
	for name := range files {
		if strings.HasPrefix(name, p+"/") {
			return true
		}
	}
	return false
}

// promptBody reports whether name is a skill or agent Markdown file where ${CLAUDE_PLUGIN_ROOT} is expanded.
func promptBody(name string) bool {
	host := "host/" + EGMHost
	if !strings.HasPrefix(name, host+"/skills/") && !strings.HasPrefix(name, host+"/personas/") {
		return false
	}
	return strings.HasSuffix(name, "/SKILL.md") || strings.Contains(name, "/agents/") && strings.HasSuffix(name, ".md")
}

// guideText renders the icebath integration guide for EGM.
func guideText(t *Tree) string {
	root := filepath.ToSlash(t.Payload(EGM))
	host := filepath.ToSlash(t.Host(EGMHost))
	return "# icebath integration\n\n" +
		"icebath bundles EGM and serves its skills from " + host + " as `egm:<name>`.\n" +
		"Start a run with `/egm:egm-brainstorm`, `/egm:egm-draft`, `/egm:egm-review` or\n" +
		"`/egm:egm-drift-report`. The skills set `disable-model-invocation: true`, so\n" +
		"icebath omits them from the skills index and loads them only via slash\n" +
		"command. To run another EGM skill during a review (for example\n" +
		"`egm-review-loop` or `egm-resolve` in Stages 7 and 9), read its `SKILL.md` and\n" +
		"follow it in the same thread. Keep drafting and orchestration in the main\n" +
		"context.\n\n" +
		"## Goldfish reviewers\n\n" +
		"Spawn every Goldfish with the `delegate_task` tool. Each task of a call starts a\n" +
		"subagent in a fresh context: it has no conversation history, only the `goal`\n" +
		"and `context` of its task. icebath does not register named subagent types, so for\n" +
		"each reviewer:\n\n" +
		"- put the prompt the skill gives, verbatim, in `goal`;\n" +
		"- open `context` with the persona file's absolute path and the line\n" +
		"  \"Read this persona file first and follow only its instructions.\", then\n" +
		"  give the target's absolute path, the absolute path for each standard or\n" +
		"  resource the persona reads, and any Goldfish context the user supplied.\n" +
		"  Never copy your own deliberation into it.\n\n" +
		"The personas are the files in " + root + "/agents, identified by the frontmatter\n" +
		"`name` in each file (for example `egm-zoom-out` is `zoom_out.md`).\n\n" +
		"Put the reviewers of one stage in one `delegate_task` call, one task each, so\n" +
		"they run in parallel, and wait for every result before the next stage. Keep\n" +
		"review stages 5, 6, 7, 8, and 9 sequential, and complete required remediation\n" +
		"before dispatching the next stage. Uninterrupted mode skips human checkpoints,\n" +
		"not these stage dependencies.\n\n" +
		"A subagent may start child subagents only while the delegation settings\n" +
		"allow it: Orchestrate on and a Depth of 2 or more. Then `egm-synthesizer` may\n" +
		"dispatch the reviewers of a stage. Otherwise dispatch them directly from the\n" +
		"main context, as the skills describe for harnesses that cannot nest\n" +
		"subagents. Either way the main context collects the findings and writes the\n" +
		"report.\n\n" +
		"Subagents run with the session's tools and approvals. This is context\n" +
		"isolation, not file system isolation: tell each reviewer that it only reads,\n" +
		"and writes only the requested report or brief. Reviewers cannot\n" +
		"be trusted to open URLs: save a page the review needs as a file in the\n" +
		"workspace and pass its path instead.\n\n" +
		"## Files\n\n" +
		"The plugin root of the skills is " + root + ". Its `agents/`, `resources/` and\n" +
		"`docs/` store the personas, the document standards and the guides. Each skill\n" +
		"folder under " + host + "/skills also contains a copy of `agents/` and\n" +
		"`resources/`. Use the invoked skill's folder for its `references/`. These\n" +
		"files belong to icebath and are written again when it updates: never edit\n" +
		"them, and never write reviews or drafts there.\n\n" +
		"Write briefs, drafts, and reports to the working folder of the session. If\n" +
		"the user's prompt or the project's `AGENTS.md` has a line\n" +
		"`EGM artifact directory: <path>`, write them to that folder instead. Resolve a\n" +
		"relative path against the working folder. If a path from an instructions file\n" +
		"resolves outside the working folder, after following symbolic links, ask the\n" +
		"user to confirm it before creating the folder or writing there. If they\n" +
		"decline or no one can confirm, use the working folder and explain why. Create\n" +
		"the folder if it does not exist.\n"
}
