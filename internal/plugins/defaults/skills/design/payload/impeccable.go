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

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Embedded paths for the Impeccable skill source and plugin manifest.
const (
	ImpeccableSkill    = "impeccable/skill"
	impeccableManifest = "impeccable/plugin/.claude-plugin/plugin.json"
)

// Host subfolder and skill path for the rendered Impeccable skill.
const (
	ImpeccableHost   = "impeccable"
	impeccableFolder = "skills/impeccable"
)

// Placeholder values substituted into Impeccable templates for icebath: {{model}}, {{config_file}}, {{ask_instruction}} and
// {{command_prefix}}.
const (
	modelToken          = "the model"
	configFileToken     = "AGENTS.md"
	askInstructionToken = "Ask the user directly to clarify what you cannot infer."
	commandPrefixToken  = "/"
)

// providerTags reports whether tag is a known harness tag stripped or kept during template compilation.
func providerTags(tag string) bool {
	switch tag {
	case "agents", "antigravity", "claude", "claude-code", "codex", "cursor", "devin", "dsh", "gemini", "github", "grok", "icebath",
		"kiro", "opencode", "pi", "omp", "qoder", "rovo-dev", "trae", "trae-cn", "vibe", "veto":
		return true
	}
	return false
}

// unsuggested reports whether a command is excluded from {{available_commands}}.
func unsuggested(name string) bool {
	return name == "impeccable" || name == "teach-impeccable" || name == "frontend-design"
}

// Fallback subcommands listed when no skill commands are defined.
var subCommands = []string{"adapt", "animate", "audit", "bolder", "clarify", "colorize", "critique", "delight", "distill", "document",
	"harden", "layout", "onboard", "optimize", "overdrive", "polish", "quieter", "shape", "typeset"}

// Command categories and display order for argument hints. categories is built on first use.
var (
	categories = sync.OnceValue(func() map[string]string {
		return map[string]string{"impeccable": "create", "shape": "create", "critique": "evaluate", "audit": "evaluate",
			"typeset": "refine", "layout": "refine", "colorize": "refine", "animate": "refine", "delight": "refine", "bolder": "refine",
			"quieter": "refine", "overdrive": "refine", "distill": "simplify", "clarify": "simplify", "adapt": "simplify", "polish": "harden",
			"optimize": "harden", "harden": "harden", "onboard": "harden", "init": "system", "document": "system", "extract": "system",
			"live": "system", "generate": "system"}
	})
	categoryOrder = []string{"create", "evaluate", "refine", "simplify", "harden", "system"}
)

// Aliases maps /impeccable shorthand verbs to canonical subcommands, built on first use.
var Aliases = sync.OnceValue(func() map[string]string { return map[string]string{"teach": "init"} })

// degradedPreamble opens inline agent role files when running without subagents.
const degradedPreamble = "<!-- Generated from skill/agents/ at build time. Do not edit; edit the agent definition. -->\n" +
	"This harness has no subagent capability, so you are running this role inline. Step fully out of the work you just finished, adopt " +
	"only this file's instructions for the pass, and disclose the substitution in one line of your closing message to the user, outside " +
	"the output contract. Where the text below addresses a parent agent, you are both parties: produce the full output contract first, " +
	"then act on it yourself."

// Template patterns, compiled on first use.
var (
	providerBlock = sync.OnceValue(func() *regexp2.Regexp {
		return regexp2.MustCompile(`(^|\r?\n)[ \t]*<([a-z][a-z0-9-]*)>[ \t]*\r?\n([\s\S]*?)\r?\n[ \t]*</\2>[ \t]*(?=\r?\n|\z)`)
	})
	blankRun      = lazyRegexp(`(?:\r?\n){3,}`)
	ruleMarker    = lazyRegexp(`[ \t]*<!--\s*rule:[a-z0-9-]+\s*-->`)
	frontBlock    = lazyRegexp(`^---\r?\n([\s\S]*?)\r?\n---\r?\n([\s\S]*)$`)
	quotedValue   = lazyRegexp(`^(".*"|'.*')$`)
	lineBreak     = lazyRegexp(`\r?\n`)
	leadingSpace  = lazyRegexp(`^\s+`)
	yamlEdgeSpace = lazyRegexp(`^\s|\s$`)
	yamlIndicator = lazyRegexp("^[\\[\\]{},&*!|>'\"%@`#]")
	yamlDash      = lazyRegexp(`^[?:-](\s|$)`)
	yamlColon     = lazyRegexp(`: |\s#|:$`)
	yamlKeyword   = lazyRegexp(`(?i)^(true|false|null|yes|no|on|off|~)$`)
	yamlNumber    = lazyRegexp(`^-?\d+(\.\d+)?([eE][+-]?\d+)?$`)
)

// compileBlocks keeps blocks for active harness tags and drops blocks for other known harnesses.
func compileBlocks(content string, active ...string) string {
	keep := map[string]bool{}
	for _, tag := range active {
		keep[tag] = true
	}
	compiled := false
	out, err := providerBlock().ReplaceFunc(content, func(m regexp2.Match) string {
		groups := m.Groups()
		prefix, tag, body := groups[1].String(), groups[2].String(), groups[3].String()
		if !providerTags(tag) {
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
	return blankRun().ReplaceAllString(out, "\n\n")
}

// stripRules removes rule-id HTML comments.
func stripRules(content string) string {
	return ruleMarker().ReplaceAllString(content, "")
}

// placeholders replaces template tokens and {{available_commands}}.
func placeholders(content string, commands []string) string {
	prefix := commandPrefixToken
	var list []string
	for _, name := range commands {
		if !unsuggested(name) {
			list = append(list, prefix+name)
		}
	}
	if len(list) == 0 {
		for _, name := range subCommands {
			list = append(list, prefix+"impeccable "+name)
		}
	}
	return strings.NewReplacer("{{model}}", modelToken, "{{config_file}}", configFileToken,
		"{{ask_instruction}}", askInstructionToken, "{{command_prefix}}", prefix, "{{available_commands}}", strings.Join(list, ", ")).
		Replace(content)
}

// scriptMarkers updates script provider constants for icebath.
func scriptMarkers(content string) string {
	content = strings.Replace(content, "export const IMPECCABLE_COMMAND_PREFIX = '/'; // @impeccable-provider-command-prefix",
		`export const IMPECCABLE_COMMAND_PREFIX = "/";`, 1)
	return strings.Replace(content, "export const IMPECCABLE_PROVIDER_ID = 'source'; // @impeccable-provider-id",
		`export const IMPECCABLE_PROVIDER_ID = "icebath";`, 1)
}

// pair represents an ordered YAML frontmatter entry.
type pair struct {
	key   string
	value any
}

// frontmatter parses YAML frontmatter and trims the remaining Markdown body.
func frontmatter(content string) ([]pair, string) {
	m := frontBlock().FindStringSubmatch(content)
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
	for _, line := range lineBreak().Split(m[1], -1) {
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
		quoted := quotedValue().MatchString(value)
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

// boolean converts "true" and "false" strings to bool.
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

// needsQuotes reports whether a YAML scalar requires quoting.
func needsQuotes(value string) bool {
	return value == "" || yamlEdgeSpace().MatchString(value) || yamlIndicator().MatchString(value) || yamlDash().MatchString(value) ||
		yamlColon().MatchString(value) || yamlKeyword().MatchString(value) || yamlNumber().MatchString(value)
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

// jsString formats non-string frontmatter values using ECMAScript String() semantics.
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

// yamlFrontmatter serializes ordered frontmatter entries as YAML.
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

// Impeccable returns the Impeccable manifest with license metadata from SKILL.src.md, both read through read.
func Impeccable(read func(rel string) ([]byte, error)) (Manifest, error) {
	m, err := manifest(read, impeccableManifest)
	if err != nil {
		return m, err
	}
	if src, err := read(ImpeccableSkill + "/SKILL.src.md"); err == nil {
		fm, _ := frontmatter(string(src))
		m.License = lookupText(fm, "license")
	}
	return m, nil
}

// commandNames returns Impeccable command names in metadata order, reading the metadata through read.
func commandNames(read func(rel string) ([]byte, error)) ([]string, error) {
	data, err := read(ImpeccableSkill + "/scripts/command-metadata.json")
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
			return nil, fmt.Errorf("invalid Impeccable command metadata key: %v", token)
		}
		names = append(names, name)
		var skip json.RawMessage
		if err := decoder.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return names, nil
}

// commandHint formats Impeccable commands grouped by category, reading the command metadata through read.
func commandHint(read func(rel string) ([]byte, error)) (string, error) {
	names, err := commandNames(read)
	if err != nil {
		return "", err
	}
	var groups []string
	named := categories()
	for _, category := range categoryOrder {
		var in []string
		for _, name := range names {
			if named[name] == category {
				in = append(in, name)
			}
		}
		if len(in) > 0 {
			groups = append(groups, strings.Join(in, "|"))
		}
	}
	return strings.Join(groups, " · "), nil
}

// usageOf returns the skill description and /impeccable argument hint from SKILL.src.md and the command metadata, read through read.
func usageOf(read func(rel string) ([]byte, error)) ([2]string, error) {
	src, err := read(ImpeccableSkill + "/SKILL.src.md")
	if err != nil {
		return [2]string{}, err
	}
	hint, err := commandHint(read)
	if err != nil {
		return [2]string{}, err
	}
	fm, _ := frontmatter(string(src))
	return [2]string{lookupText(fm, "description"), strings.Replace(lookupText(fm, "argument-hint"), "{{command_hint}}", hint, 1)}, nil
}

// Route rewrites a leading alias in request to its canonical subcommand.
func Route(request string) string {
	trimmed := strings.TrimLeft(request, " \t\n")
	word := trimmed
	if i := strings.IndexAny(trimmed, " \t\n"); i >= 0 {
		word = trimmed[:i]
	}
	target, ok := Aliases()[word]
	if !ok {
		return request
	}
	return target + trimmed[len(word):]
}

// Launcher returns the OS-specific Impeccable launcher filename.
func Launcher() string {
	if runtime.GOOS == "windows" {
		return "impeccable.cmd"
	}
	return "impeccable"
}

// ImpeccableScripts returns the scripts folder in the materialized tree.
func (t *Tree) ImpeccableScripts() string {
	return t.Host(ImpeccableHost + "/" + impeccableFolder + "/scripts")
}

// renderImpeccable renders Impeccable's SKILL.md, references, inline agent roles, and scripts for icebath.
func renderImpeccable(scriptsPath string) (map[string]file, error) {
	src, err := File(ImpeccableSkill + "/SKILL.src.md")
	if err != nil {
		return nil, err
	}
	manifest, err := Impeccable(File)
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
			data: []byte(degradedPreamble + "\n\n" + leadingSpace().ReplaceAllString(rendered, "")), mode: 0o644}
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
		info, err := fs.Stat(Files(), rel)
		if err != nil {
			return nil, err
		}
		text := string(data)
		if lower := strings.ToLower(name); strings.HasSuffix(lower, ".cmd") || strings.HasSuffix(lower, ".bat") {
			text = lineBreak().ReplaceAllString(text, "\r\n")
		}
		files["scripts/"+name] = file{data: []byte(scriptMarkers(text)), mode: info.Mode().Perm()}
	}
	return files, nil
}

// impeccableLayout writes the rendered Impeccable files, LICENSE, and NOTICE under host/impeccable.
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

// License and attribution notice bundled with the rendered Impeccable skill.
const impeccableNotice = "Impeccable\n" +
	"Copyright Paul Bakaus. https://impeccable.style, https://github.com/pbakaus/impeccable\n" +
	"\n" +
	"The skill, its references, and its scripts are licensed under the Apache License, Version 2.0, as specified in the skill's\n" +
	"frontmatter; a copy is in LICENSE beside this file. icebath renders the skill from the upstream source using the same template\n" +
	"rules as the upstream build.\n" +
	"\n" +
	"reference/ios.md and reference/android.md are derived from ehmo's platform-design-skills under the MIT License,\n" +
	"rewritten in Impeccable's voice, as stated in Impeccable's NOTICE.md.\n" +
	"\n" +
	"scripts/modern-screenshot.umd.js is modern-screenshot, https://github.com/qq15725/modern-screenshot,\n" +
	"Copyright (c) 2021-present wxm, under the MIT License.\n"
