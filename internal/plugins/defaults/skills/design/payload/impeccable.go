package payload

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/dlclark/regexp2/v2"
)

// Folder of Paul Bakaus's Impeccable among the projects: its skill as the upstream build reads it, and the build for Claude Code whose manifest
// gives its version
const (
	ImpeccableSkill    = "impeccable/skill"
	impeccableManifest = "impeccable/plugin/.claude-plugin/plugin.json"
)

// Folder below host the rendered skill is served from, and the skill's folder in it
const (
	ImpeccableHost   = "impeccable"
	impeccableFolder = "skills/impeccable"
)

// Values of the tokens Impeccable's build fills for icebath, as its PROVIDER_PLACEHOLDERS give them
var tokens = map[string]string{
	"model":           "the model",
	"config_file":     "AGENTS.md",
	"ask_instruction": "Ask the user directly to clarify what you cannot infer.",
	"command_prefix":  "/",
}

// Tags of the blocks of Markdown that hold the text of one harness alone
var providerTags = map[string]bool{"agents": true, "antigravity": true, "claude": true, "claude-code": true, "codex": true, "cursor": true,
	"devin": true, "dsh": true, "gemini": true, "github": true, "grok": true, "icebath": true, "kiro": true, "opencode": true, "pi": true,
	"omp": true, "qoder": true, "rovo-dev": true, "trae": true, "trae-cn": true, "vibe": true, "veto": true}

// Commands the list of available commands never suggests
var unsuggested = map[string]bool{"impeccable": true, "teach-impeccable": true, "frontend-design": true}

// Words of /impeccable listed when the skill names no commands of its own
var subCommands = []string{"adapt", "animate", "audit", "bolder", "clarify", "colorize", "critique", "delight", "distill", "document",
	"harden", "layout", "onboard", "optimize", "overdrive", "polish", "quieter", "shape", "typeset"}

// Group of each command, as SKILL_CATEGORIES gives it, and the order the hint lists the groups in
var (
	categories = map[string]string{"impeccable": "create", "shape": "create", "critique": "evaluate", "audit": "evaluate",
		"typeset": "refine", "layout": "refine", "colorize": "refine", "animate": "refine", "delight": "refine", "bolder": "refine",
		"quieter": "refine", "overdrive": "refine", "distill": "simplify", "clarify": "simplify", "adapt": "simplify", "polish": "harden",
		"optimize": "harden", "harden": "harden", "onboard": "harden", "init": "system", "document": "system", "extract": "system",
		"live": "system", "generate": "system"}
	categoryOrder = []string{"create", "evaluate", "refine", "simplify", "harden", "system"}
)

// Words /impeccable takes in place of others, as the routing rules of the skill name them
var Aliases = map[string]string{"teach": "init"}

// What opens each role of Impeccable's agents, run inline since the skill renders them for a harness with no subagents of its own
const degradedPreamble = "<!-- Generated from skill/agents/ at build time. Do not edit; edit the agent definition. -->\n" +
	"This harness has no subagent capability, so you are running this role inline. Step fully out of the work you just finished, adopt " +
	"only this file's instructions for the pass, and disclose the substitution in one line of your closing message to the user, outside " +
	"the output contract. Where the text below addresses a parent agent, you are both parties: produce the full output contract first, " +
	"then act on it yourself."

var (
	providerBlock = regexp2.MustCompile(`(^|\r?\n)[ \t]*<([a-z][a-z0-9-]*)>[ \t]*\r?\n([\s\S]*?)\r?\n[ \t]*</\2>[ \t]*(?=\r?\n|\z)`)
	blankRun      = regexp.MustCompile(`(?:\r?\n){3,}`)
	ruleMarker    = regexp.MustCompile(`[ \t]*<!--\s*rule:[a-z0-9-]+\s*-->`)
	frontBlock    = regexp.MustCompile(`^---\r?\n([\s\S]*?)\r?\n---\r?\n([\s\S]*)$`)
	quotedValue   = regexp.MustCompile(`^(".*"|'.*')$`)
	lineBreak     = regexp.MustCompile(`\r?\n`)
	leadingSpace  = regexp.MustCompile(`^\s+`)
	yamlEdgeSpace = regexp.MustCompile(`^\s|\s$`)
	yamlIndicator = regexp.MustCompile("^[\\[\\]{},&*!|>'\"%@`#]")
	yamlDash      = regexp.MustCompile(`^[?:-](\s|$)`)
	yamlColon     = regexp.MustCompile(`: |\s#|:$`)
	yamlKeyword   = regexp.MustCompile(`(?i)^(true|false|null|yes|no|on|off|~)$`)
	yamlNumber    = regexp.MustCompile(`^-?\d+(\.\d+)?([eE][+-]?\d+)?$`)
)

// Text with the blocks of the harnesses named kept without their tags, the blocks of every other known harness dropped and runs of
// blank lines squeezed to one. As it is when it holds no known block
func compileBlocks(content string, active ...string) string {
	keep := map[string]bool{}
	for _, tag := range active {
		keep[tag] = true
	}
	compiled := false
	out, err := providerBlock.ReplaceFunc(content, func(m regexp2.Match) string {
		groups := m.Groups()
		prefix, tag, body := groups[1].String(), groups[2].String(), groups[3].String()
		if !providerTags[tag] {
			return m.String()
		}
		compiled = true
		if keep[tag] {
			return prefix + body
		}
		return prefix
	}, -1, -1)
	if err != nil || !compiled {
		return content
	}
	return blankRun.ReplaceAllString(out, "\n\n")
}

// Text without the comments that mark the ids of its rules, with the spaces before them
func stripRules(content string) string {
	return ruleMarker.ReplaceAllString(content, "")
}

// Text with icebath's tokens filled and the list of available commands written: the commands named, those never suggested left out,
// otherwise every word of /impeccable
func placeholders(content string, commands []string) string {
	prefix := tokens["command_prefix"]
	var list []string
	for _, name := range commands {
		if !unsuggested[name] {
			list = append(list, prefix+name)
		}
	}
	if len(list) == 0 {
		for _, name := range subCommands {
			list = append(list, prefix+"impeccable "+name)
		}
	}
	return strings.NewReplacer("{{model}}", tokens["model"], "{{config_file}}", tokens["config_file"],
		"{{ask_instruction}}", tokens["ask_instruction"], "{{command_prefix}}", prefix, "{{available_commands}}", strings.Join(list, ", ")).
		Replace(content)
}

// A script with the declarations its build marks for the harness written for icebath
func scriptMarkers(content string) string {
	content = strings.Replace(content, "export const IMPECCABLE_COMMAND_PREFIX = '/'; // @impeccable-provider-command-prefix",
		`export const IMPECCABLE_COMMAND_PREFIX = "/";`, 1)
	return strings.Replace(content, "export const IMPECCABLE_PROVIDER_ID = 'source'; // @impeccable-provider-id",
		`export const IMPECCABLE_PROVIDER_ID = "icebath";`, 1)
}

// One entry of frontmatter as Impeccable's build reads it: a string, a bool, a list or entries of its own, in order
type pair struct {
	key   string
	value any
}

// Frontmatter and the body after it, trimmed, read by the rules of Impeccable's build: the whole text and no entries when it has none
func frontmatter(content string) ([]pair, string) {
	m := frontBlock.FindStringSubmatch(content)
	if m == nil {
		return nil, content
	}
	var pairs []pair
	set := func(key string, value any) {
		for i := range pairs {
			if pairs[i].key == key {
				pairs[i].value = value
				return
			}
		}
		pairs = append(pairs, pair{key, value})
	}
	var listKey string
	var list []any
	inList := false
	for _, line := range lineBreak.Split(m[1], -1) {
		if strings.TrimSpace(line) == "" {
			continue
		}
		leading := len(line) - len(strings.TrimLeft(line, " \t\r\n\f\v"))
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "- ") && leading >= 2 {
			if inList {
				if strings.HasPrefix(trimmed, "- name:") {
					list = append(list, []pair{{"name", strings.TrimSpace(trimmed[7:])}})
				} else {
					list = append(list, trimmed[2:])
				}
				set(listKey, list)
			}
			continue
		}
		if leading >= 4 && inList && len(list) > 0 {
			if i := strings.Index(trimmed, ":"); i > 0 {
				if entries, ok := list[len(list)-1].([]pair); ok {
					entries = append(entries, pair{strings.TrimSpace(trimmed[:i]), boolean(strings.TrimSpace(trimmed[i+1:]))})
					list[len(list)-1] = entries
					set(listKey, list)
				}
			}
			continue
		}
		if leading != 0 {
			continue
		}
		i := strings.Index(trimmed, ":")
		if i <= 0 {
			continue
		}
		key, value := strings.TrimSpace(trimmed[:i]), strings.TrimSpace(trimmed[i+1:])
		if value == "" {
			listKey, list, inList = key, []any{}, true
			set(key, list)
			continue
		}
		quoted := quotedValue.MatchString(value)
		unquoted := value
		if quoted {
			unquoted = value[1 : len(value)-1]
		}
		if key == "user-invocable" || key == "user-invokable" || !quoted {
			set(key, boolean(unquoted))
		} else {
			set(key, unquoted)
		}
		inList = false
	}
	return pairs, strings.TrimSpace(m[2])
}

// The value as a bool when it is written as one
func boolean(value string) any {
	switch value {
	case "true":
		return true
	case "false":
		return false
	}
	return value
}

func lookup(pairs []pair, key string) any {
	for _, p := range pairs {
		if p.key == key {
			return p.value
		}
	}
	return nil
}

func lookupText(pairs []pair, key string) string {
	text, _ := lookup(pairs, key).(string)
	return text
}

// Whether a scalar of YAML must be quoted to read back as the same string
func needsQuotes(value string) bool {
	return value == "" || yamlEdgeSpace.MatchString(value) || yamlIndicator.MatchString(value) || yamlDash.MatchString(value) ||
		yamlColon.MatchString(value) || yamlKeyword.MatchString(value) || yamlNumber.MatchString(value)
}

func scalar(value any) string {
	text, ok := value.(string)
	if !ok {
		return jsString(value)
	}
	if needsQuotes(text) {
		return `"` + strings.ReplaceAll(strings.ReplaceAll(text, `\`, `\\`), `"`, `\"`) + `"`
	}
	return text
}

// String() of ECMAScript of a value of frontmatter, which the build writes a value that is not a string with
func jsString(value any) string {
	switch v := value.(type) {
	case nil:
		return "undefined"
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			if item != nil {
				parts[i] = jsString(item)
			}
		}
		return strings.Join(parts, ",")
	}
	return "[object Object]"
}

// Block of YAML frontmatter laid out as Impeccable's build writes it
func yamlFrontmatter(pairs []pair) string {
	lines := []string{"---"}
	for _, p := range pairs {
		switch v := p.value.(type) {
		case []any:
			lines = append(lines, p.key+":")
			for _, item := range v {
				entries, ok := item.([]pair)
				if !ok {
					lines = append(lines, "  - "+scalar(item))
					continue
				}
				lines = append(lines, "  - name: "+scalar(lookup(entries, "name")))
				if d := lookup(entries, "description"); d != nil && d != "" {
					lines = append(lines, "    description: "+scalar(d))
				}
				if r := lookup(entries, "required"); r != nil {
					lines = append(lines, fmt.Sprintf("    required: %v", r))
				}
			}
		case []pair:
			lines = append(lines, p.key+":")
			lines = yamlEntries(lines, v, 2)
		case bool:
			lines = append(lines, fmt.Sprintf("%s: %v", p.key, v))
		default:
			lines = append(lines, p.key+": "+scalar(v))
		}
	}
	return strings.Join(append(lines, "---"), "\n")
}

func yamlEntries(lines []string, pairs []pair, indent int) []string {
	space := strings.Repeat(" ", indent)
	for _, p := range pairs {
		switch v := p.value.(type) {
		case []any:
			lines = append(lines, space+p.key+":")
			for _, item := range v {
				if entries, ok := item.([]pair); ok {
					lines = append(lines, space+"  -")
					lines = yamlEntries(lines, entries, indent+4)
				} else {
					lines = append(lines, space+"  - "+scalar(item))
				}
			}
		case []pair:
			lines = append(lines, space+p.key+":")
			lines = yamlEntries(lines, v, indent+2)
		case bool:
			lines = append(lines, fmt.Sprintf("%s%s: %v", space, p.key, v))
		default:
			lines = append(lines, space+p.key+": "+scalar(v))
		}
	}
	return lines
}

// The version, licence and home of Impeccable, as the manifest of its build for Claude Code gives the version and home and its skill the
// licence
func Impeccable() (Manifest, error) {
	m, err := manifest(impeccableManifest)
	if err != nil {
		return m, err
	}
	if src, err := File(ImpeccableSkill + "/SKILL.src.md"); err == nil {
		fm, _ := frontmatter(string(src))
		m.License = lookupText(fm, "license")
	}
	return m, nil
}

// Names of the commands of Impeccable, in the order its command metadata lists them
func Commands() ([]string, error) {
	data, err := File(ImpeccableSkill + "/scripts/command-metadata.json")
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	var names []string
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, err
		}
		name, ok := token.(string)
		if !ok {
			return nil, fmt.Errorf("Impeccable's command metadata names a command with %v.", token)
		}
		names = append(names, name)
		var skip json.RawMessage
		if err := decoder.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return names, nil
}

// Commands of Impeccable grouped as the hint of its argument lists them: each group's joined by bars, the groups by middle dots
func CommandHint() (string, error) {
	names, err := Commands()
	if err != nil {
		return "", err
	}
	var groups []string
	for _, category := range categoryOrder {
		var in []string
		for _, name := range names {
			if categories[name] == category {
				in = append(in, name)
			}
		}
		if len(in) > 0 {
			groups = append(groups, strings.Join(in, "|"))
		}
	}
	return strings.Join(groups, " · "), nil
}

// What Impeccable's skill says of itself and of what /impeccable takes after it, as its source gives them
func Usage() (description, argument string, err error) {
	said, err := usage()
	return said[0], said[1], err
}

var usage = sync.OnceValues(func() ([2]string, error) {
	src, err := File(ImpeccableSkill + "/SKILL.src.md")
	if err != nil {
		return [2]string{}, err
	}
	hint, err := CommandHint()
	if err != nil {
		return [2]string{}, err
	}
	fm, _ := frontmatter(string(src))
	return [2]string{lookupText(fm, "description"), strings.Replace(lookupText(fm, "argument-hint"), "{{command_hint}}", hint, 1)}, nil
})

// The request with a leading word that stands for another written as that one, the rest kept
func Route(request string) string {
	trimmed := strings.TrimLeft(request, " \t\n")
	word := trimmed
	if i := strings.IndexAny(trimmed, " \t\n"); i >= 0 {
		word = trimmed[:i]
	}
	target, ok := Aliases[word]
	if !ok {
		return request
	}
	return target + trimmed[len(word):]
}

// Name of the launcher of Impeccable's engine on this computer
func Launcher() string {
	if runtime.GOOS == "windows" {
		return "impeccable.cmd"
	}
	return "impeccable"
}

// Folder of the scripts of the rendered skill in the tree, the launcher and the pins of its engine among them
func (t *Tree) ImpeccableScripts() string {
	return t.Host(ImpeccableHost + "/" + impeccableFolder + "/scripts")
}

// Impeccable's skill built for icebath, by path below its folder: SKILL.md from its source with icebath's blocks kept, the tokens filled,
// the rule markers gone and its frontmatter written again. Its references rendered alike. Its agents as roles run inline under
// reference/degraded. Its scripts with their markers set, the Windows ones with CRLF line ends. scriptsPath written for the scripts' folder
func renderImpeccable(scriptsPath string) (map[string]file, error) {
	src, err := File(ImpeccableSkill + "/SKILL.src.md")
	if err != nil {
		return nil, err
	}
	manifest, err := Impeccable()
	if err != nil {
		return nil, err
	}
	fm, body := frontmatter(string(src))
	name := lookupText(fm, "name")
	if name == "" {
		name = "impeccable"
	}
	var commands []string
	if invocable := lookup(fm, "user-invocable"); invocable == true || invocable == "true" {
		commands = []string{name}
	}
	out := []pair{{"name", name}, {"description", lookupText(fm, "description")}}
	if manifest.Version != "" {
		out = append(out, pair{"version", manifest.Version})
	}
	for _, key := range []string{"license", "compatibility", "metadata"} {
		if v := lookup(fm, key); v != nil && v != "" && v != false {
			out = append(out, pair{key, v})
		}
	}
	render := func(text string, names []string) string {
		return stripRules(placeholders(compileBlocks(text, "icebath"), names))
	}
	scripts := strings.NewReplacer("{{scripts_path}}", scriptsPath)
	files := map[string]file{}
	files["SKILL.md"] = file{data: []byte(scripts.Replace(yamlFrontmatter(out) + "\n\n" + scripts.Replace(render(body, commands)))), mode: 0o644}
	for _, rel := range Under(ImpeccableSkill + "/reference") {
		if path.Ext(rel) != ".md" || path.Dir(rel) != ImpeccableSkill+"/reference" {
			continue
		}
		data, err := File(rel)
		if err != nil {
			return nil, err
		}
		files["reference/"+path.Base(rel)] = file{data: []byte(scripts.Replace(render(string(data), nil))), mode: 0o644}
	}
	for _, rel := range Under(ImpeccableSkill + "/agents") {
		if path.Ext(rel) != ".md" {
			continue
		}
		data, err := File(rel)
		if err != nil {
			return nil, err
		}
		agentFM, agentBody := frontmatter(string(data))
		agent := lookupText(agentFM, "name")
		if agent == "" {
			agent = strings.TrimSuffix(path.Base(rel), ".md")
		}
		rendered := scripts.Replace(strings.ReplaceAll(render(agentBody, nil), "{{reference_path}}", ".."))
		files["reference/degraded/"+strings.TrimPrefix(agent, "impeccable-")+".md"] = file{
			data: []byte(degradedPreamble + "\n\n" + leadingSpace.ReplaceAllString(rendered, "")), mode: 0o644}
	}
	root := ImpeccableSkill + "/scripts/"
	for _, rel := range Under(ImpeccableSkill + "/scripts") {
		name := strings.TrimPrefix(rel, root)
		if strings.HasPrefix(name, "bin/") || path.Base(name) == "config.json" {
			continue
		}
		data, err := File(rel)
		if err != nil {
			return nil, err
		}
		info, err := fs.Stat(Files, rel)
		if err != nil {
			return nil, err
		}
		text := string(data)
		if lower := strings.ToLower(name); strings.HasSuffix(lower, ".cmd") || strings.HasSuffix(lower, ".bat") {
			text = lineBreak.ReplaceAllString(text, "\r\n")
		}
		files["scripts/"+name] = file{data: []byte(scriptMarkers(text)), mode: info.Mode().Perm()}
	}
	return files, nil
}

// The rendered skill under host/impeccable/skills/impeccable, its scripts named by their place in the tree, with the Apache License the
// skill is under and the notice of what it is, since Impeccable's files carry no copy of the licence
func impeccableLayout(t *Tree, files map[string]file) error {
	rendered, err := renderImpeccable(t.ImpeccableScripts())
	if err != nil {
		return err
	}
	dest := "host/" + ImpeccableHost + "/" + impeccableFolder + "/"
	for name, f := range rendered {
		files[dest+name] = f
	}
	license, err := File(EGM + "/LICENSE")
	if err != nil {
		return err
	}
	files[dest+"LICENSE"] = file{data: license, mode: 0o644}
	files[dest+"NOTICE"] = file{data: []byte(impeccableNotice), mode: 0o644}
	return nil
}

// Notice of Impeccable and what it bundles, laid beside the licence
const impeccableNotice = "Impeccable\n" +
	"Copyright Paul Bakaus. https://impeccable.style, https://github.com/pbakaus/impeccable\n" +
	"\n" +
	"The skill, its references and its scripts are under the Apache License, Version 2.0, as the license field of the\n" +
	"skill's frontmatter gives it; a copy is in LICENSE beside this file. icebath renders the skill for itself from the\n" +
	"source the project ships, as the project's own build renders it for each harness.\n" +
	"\n" +
	"reference/ios.md and reference/android.md are derived from ehmo's platform-design-skills, under the MIT License,\n" +
	"rewritten in Impeccable's voice, as Impeccable's NOTICE.md says.\n" +
	"\n" +
	"scripts/modern-screenshot.umd.js is modern-screenshot, https://github.com/qq15725/modern-screenshot,\n" +
	"Copyright (c) 2021-present wxm, under the MIT License.\n"
