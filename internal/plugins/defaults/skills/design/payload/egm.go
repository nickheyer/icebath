package payload

import (
	"bytes"
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/skills"
)

// Folder of Google's Elephant-Goldfish Model among the projects
const EGM = "elephant-goldfish-model"

// One reviewer or orchestrator of EGM, as its file in agents names it
type Persona struct {
	Name        string
	Description string
	// Its file below the project's folder
	File string
}

// Folders of the EGM skills that hold a SKILL.md, sorted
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

// Every persona of EGM's agents folder, sorted by the name its frontmatter gives. An error for one with no name or a name two share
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
			return nil, fmt.Errorf("The EGM persona %s gives no name.", file)
		}
		if prior, twice := seen[name]; twice {
			return nil, fmt.Errorf("The EGM personas %s and %s share the name %s.", prior, file, name)
		}
		seen[name] = file
		out = append(out, Persona{Name: name, Description: fm.Description(), File: file})
	}
	slices.SortFunc(out, func(a, b Persona) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Folder below host the EGM skills and personas are served from, and where the guide of EGM in icebath lies in it
const (
	EGMHost  = "egm"
	egmGuide = "docs/icebath.md"
)

// Variable Claude Code replaces with the folder of a plugin in the bodies of its skills and agents
var pluginRoot = []byte("${CLAUDE_PLUGIN_ROOT}")

// Link of Markdown, its text and its target
var link = regexp.MustCompile(`\[([^\]]+)\]\(([^\)]+)\)`)

// The line each EGM skill reads its Claude Code guide by, which the line of icebath's guide follows, and the harnesses its delegation names
const (
	harnessLine = "In Claude Code or Cowork, read `${CLAUDE_PLUGIN_ROOT}/docs/claude.md` first."
	subagents   = "Codex: `spawn_agent`)"
)

// The layout EGM is served in, as alpha lays it out: the project as it is, every skill and persona a folder of its own with the agents
// and resources beside it, links that break in a copy pointed at the original, and the plugin's folder written where Claude Code's variable
// stands. Beside alpha's: the guide of EGM in icebath, which each skill reads first, and delegate_task named among the subagent tools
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

// Notice closing each copy icebath changed, as the Apache License asks of changed files
const changed = "<!-- icebath changed this copy of the file EGM ships: links that broke in the copy point at the files they were copied " +
	"from, the folder of the plugin is written out, and icebath's guide and delegate_task are named. -->"

// Points a relative link that breaks in the copy, and works from the file it was copied from, at that file
func relink(files map[string]file, name, rel string, data []byte) []byte {
	return link.ReplaceAllFunc(data, func(m []byte) []byte {
		sub := link.FindSubmatch(m)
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

// Whether the slash path is a file of the tree or a folder holding one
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

// Whether a file of the layout is the body of a skill or of an agent, where Claude Code's variable is replaced
func promptBody(name string) bool {
	host := "host/" + EGMHost
	if !strings.HasPrefix(name, host+"/skills/") && !strings.HasPrefix(name, host+"/personas/") {
		return false
	}
	return strings.HasSuffix(name, "/SKILL.md") || strings.Contains(name, "/agents/") && strings.HasSuffix(name, ".md")
}

// The guide of EGM in icebath: how its skills load, how a Goldfish runs in a fresh context through delegate_task, and where its files lie
func guideText(t *Tree) string {
	root := filepath.ToSlash(t.Payload(EGM))
	host := filepath.ToSlash(t.Host(EGMHost))
	return "# icebath integration\n\n" +
		"icebath carries EGM and serves it from " + host + ", its skills as `egm:<name>`.\n" +
		"Start a run with `/egm:egm-brainstorm`, `/egm:egm-draft`, `/egm:egm-review` or\n" +
		"`/egm:egm-drift-report`. The skills keep `disable-model-invocation: true`, so\n" +
		"icebath leaves them out of the skills index and loads them by their slash\n" +
		"command alone. To run another EGM skill during a review (for example\n" +
		"`egm-review-loop` or `egm-resolve` in Stages 7 and 9), read its `SKILL.md` and\n" +
		"follow it in the same thread. Keep drafting and orchestration in the main\n" +
		"context.\n\n" +
		"## Goldfish reviewers\n\n" +
		"Spawn every Goldfish with the `delegate_task` tool. Each task of a call starts a\n" +
		"subagent in a fresh context: it has no conversation history, only the `goal`\n" +
		"and `context` of its task. icebath does not register named subagent types, so for\n" +
		"each reviewer:\n\n" +
		"- put the prompt the skill gives, verbatim, in `goal`;\n" +
		"- open `context` with the absolute path of the persona file and the line\n" +
		"  \"Read this persona file first and act only as it says.\", then give the\n" +
		"  absolute paths of the target and of every standard or resource the persona\n" +
		"  reads, and any Goldfish context the user supplied. Never copy your own\n" +
		"  deliberation into it.\n\n" +
		"The personas are the files in " + root + "/agents, identified by the frontmatter\n" +
		"`name` in each file (for example `egm-zoom-out` is `zoom_out.md`).\n\n" +
		"Put the reviewers of one stage in one `delegate_task` call, one task each, so\n" +
		"they run in parallel, and wait for every result before the next stage. Keep\n" +
		"review stages 5, 6, 7, 8, and 9 sequential, and complete required remediation\n" +
		"before dispatching the next stage. Uninterrupted mode skips human checkpoints,\n" +
		"not these stage dependencies.\n\n" +
		"A subagent may start subagents of its own only while the delegation settings\n" +
		"allow it: Orchestrate on and a Depth of 2 or more. Then `egm-synthesizer` may\n" +
		"dispatch the reviewers of a stage. Otherwise dispatch them directly from the\n" +
		"main context, as the skills describe for harnesses that cannot nest\n" +
		"subagents. Either way the main context collects the findings and writes the\n" +
		"report.\n\n" +
		"Subagents run with the session's tools and approvals. This is context\n" +
		"isolation, not file system isolation: tell each reviewer that it only reads,\n" +
		"and writes nothing but the report or brief it was asked for. Reviewers cannot\n" +
		"be trusted to open URLs: save a page the review needs as a file in the\n" +
		"workspace and pass its path instead.\n\n" +
		"## Files\n\n" +
		"The plugin root of the skills is " + root + ". Its `agents/`, `resources/` and\n" +
		"`docs/` hold the personas, the document standards and the guides; each skill\n" +
		"folder under " + host + "/skills also holds a copy of `agents/` and\n" +
		"`resources/`. Use the invoked skill's folder for its `references/`. These\n" +
		"files belong to icebath and are written again when it updates: never edit\n" +
		"them, and never write reviews or drafts there.\n\n" +
		"Write briefs, drafts, and reports to the working folder of the session. If\n" +
		"the user's prompt or the project's `AGENTS.md` has a line\n" +
		"`EGM artifact directory: <path>`, write them to that folder instead. Resolve a\n" +
		"relative path against the working folder. If a path from an instructions file\n" +
		"resolves outside the working folder, after following symbolic links, ask the\n" +
		"user to confirm it before creating the folder or writing there. If they\n" +
		"decline or no one can confirm, use the working folder and say why. Create the\n" +
		"folder if it does not exist.\n"
}
