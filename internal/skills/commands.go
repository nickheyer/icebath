package skills

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	skillsconfig "github.com/lotekrelay/icebath/v2/internal/skills/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Message markers used to construct and parse skill invocation prompts.
const (
	invokedPrefix     = "[IMPORTANT: The user has invoked the "
	invokedMarker     = "The full skill content is loaded below.]"
	instructionPrefix = "The user has provided the following instruction alongside the skill invocation: "
	runtimePrefix     = "\n\n[Runtime note:"
	bundleMarker      = " skill bundle,"
	bundleInstruction = "\nUser instruction: "
	bundleFirstBlock  = "\n\n[Loaded as part of the "
	autoLoadPrefix    = `[IMPORTANT: The "`
	skillDirNote      = "Resolve any relative paths in this skill (e.g. `scripts/foo.js`, `templates/config.yaml`) against that directory, then run them with the terminal tool using the absolute path."
	skillDirNoteEnd   = "then run them with the terminal tool using the absolute path."
	supportingEnd     = "/scripts/foo.js`)."
	setupSkipped      = "Required environment setup was skipped. Continue loading the skill and explain any reduced functionality if it matters."
)

// maxStacked caps how many slash commands can be stacked on one line.
const maxStacked = 5

var (
	slugInvalid   = lazyRegexp(`[^\p{L}\p{N}_-]`)
	slugHyphens   = lazyRegexp(`-{2,}`)
	invokedName   = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^` + regexp.QuoteMeta(invokedPrefix) + `"([^"]*)"`) })
	autoLoadName  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^` + regexp.QuoteMeta(autoLoadPrefix) + `([^"]*)"`) })
	trailingBlock = [][2]string{{"[Skill config (", "\n]"}, {"[Skill setup note: ", "]\n\n"}, {"[This skill has supporting files", supportingEnd}}
)

// Slug converts a skill name to a lowercase hyphenated slash command key.
func Slug(name string) string {
	slug := strings.ReplaceAll(strings.ReplaceAll(strings.ToLower(name), " ", "-"), "_", "-")
	slug = slugInvalid().ReplaceAllString(slug, "")
	return strings.Trim(slugHyphens().ReplaceAllString(slug, "-"), "-")
}

// Command represents a slash command that loads a skill or bundle.
type Command struct {
	// Slash command key without the leading slash.
	Key  string
	Name string
	// Summary shown in command listings.
	Description string
	// Target skill identifier or path; empty for bundles.
	Identifier string
	// Member skill names when loading a bundle (nil when loading a single skill).
	Skills []string
}

// Taken reports whether a slash command name is reserved by built-in icebath commands.
type Taken func(name string) bool

// TakenIn returns a Taken predicate for the given profile config.
type TakenIn func(cfg *config.Config) Taken

// Commands returns slash commands for all unique loadable skills and compatible plugin skills, excluding reserved names.
func (s *Scope) Commands(taken Taken) map[string]Command {
	commands := map[string]Command{}
	disabled := s.Disabled()
	seen := map[string]bool{}
	for _, e := range s.catalog(false, false) {
		if e.Status != Unique {
			continue
		}
		// Re-read only if size or mtime changed; skip non-UTF-8 files.
		file, ok := readSkill(e.Path)
		if !ok || !file.strict {
			continue
		}
		fm := file.fm
		if !s.compatible(fm) {
			continue
		}
		name := filepath.Base(e.Dir())
		if v, ok := fm["name"]; ok {
			if name, ok = v.(string); !ok {
				continue
			}
		}
		if seen[name] || disabled[name] {
			continue
		}
		seen[name] = true
		description := fm["description"]
		if !config.Truthy(description) {
			description = file.first
		}
		slug := Slug(name)
		if slug == "" {
			continue
		}
		if taken != nil && taken(slug) {
			if s.registry.first("collides\x00" + slug) {
				log.Warn().Str("skill", name).Str("command", "/"+slug).
					Msg("skills: skill slash command collides with built-in command, skipping")
			}
			continue
		}
		if prior, ok := commands[slug]; ok {
			if s.registry.first("claimed\x00" + slug + "\x00" + name) {
				log.Warn().Str("skill", name).Str("command", "/"+slug).Str("kept", prior.Name).
					Msg("skills: duplicate skill slash command, keeping first")
			}
			continue
		}
		about := strings.TrimSpace(text(description))
		if about == "" {
			about = "Invoke the " + name + " skill"
		}
		commands[slug] = Command{Key: slug, Name: name, Description: about, Identifier: e.Dir()}
	}
	for _, p := range s.Plugins() {
		qualified := p.Qualified()
		key := strings.ToLower(qualified)
		if disabled[qualified] || disabled[p.Name] || !s.compatible(p.Frontmatter) {
			continue
		}
		if _, claimed := commands[key]; claimed || taken != nil && taken(key) {
			continue
		}
		about := cmp.Or(p.Description, "Invoke the "+qualified+" plugin skill")
		commands[key] = Command{Key: key, Name: qualified, Description: about, Identifier: qualified}
	}
	return commands
}

// resolveKey finds a command key in table, falling back from underscores to hyphens.
func resolveKey[V any](command string, table map[string]V) (string, bool) {
	if command == "" {
		return "", false
	}
	key := strings.ToLower(command)
	if _, ok := table[key]; ok {
		return key, true
	}
	key = strings.ToLower(strings.ReplaceAll(command, "_", "-"))
	_, ok := table[key]
	return key, ok
}

// loaded pairs a viewed skill result with its directory and display name.
type loaded struct {
	view Result
	dir  string
	name string
}

// lookupName normalizes an identifier, converting paths inside known skill roots to relative paths.
func (s *Scope) lookupName(identifier string) string {
	raw := strings.TrimSpace(identifier)
	p := fsx.ExpandHome(s.expandVars(raw))
	if !filepath.IsAbs(p) {
		return strings.TrimLeft(raw, "/")
	}
	for _, root := range append(append([]string{s.Dir()}, s.ProjectDirs()...), s.External()...) {
		if rel, err := filepath.Rel(root, p); err == nil && filepath.IsLocal(rel) {
			return rel
		}
	}
	if rel, err := filepath.Rel(fsx.Resolved(s.Dir()), fsx.Resolved(p)); err == nil && filepath.IsLocal(rel) {
		return rel
	}
	return raw
}

// load views a skill by identifier, returning false if it cannot be loaded.
func (s *Scope) load(ctx context.Context, identifier string) (loaded, bool) {
	if strings.TrimSpace(identifier) == "" {
		return loaded{}, false
	}
	name := s.lookupName(identifier)
	view := s.View(ctx, name, "", false)
	if !view.OK() {
		return loaded{}, false
	}
	dir := view.Text("skill_dir")
	if dir == "" && view.Text("path") != "" {
		dir = filepath.Join(s.Dir(), filepath.Dir(filepath.FromSlash(view.Text("path"))))
	}
	return loaded{view: view, dir: dir, name: cmp.Or(view.Text("name"), name)}, true
}

// missingLabel formats an identifier for missing-skill reporting, listing disambiguation options if ambiguous.
func (s *Scope) missingLabel(ctx context.Context, identifier string) string {
	view := s.View(ctx, s.lookupName(identifier), "", false)
	if names, ok := view["load_names"].([]string); ok && len(names) > 0 {
		return fmt.Sprintf("%s%s: use one of %s", AmbiguousPrefix, identifier, strings.Join(names, ", "))
	}
	return identifier
}

// Missing formats a human-readable list of ambiguous and unknown skill names.
func Missing(missing []string) string {
	var clauses, unknown []string
	for _, m := range missing {
		rest, ambiguous := strings.CutPrefix(m, AmbiguousPrefix)
		if !ambiguous {
			unknown = append(unknown, m)
			continue
		}
		if name, names, ok := strings.Cut(rest, ": use one of "); ok {
			clauses = append(clauses, "the skill name "+name+" could be "+strings.Join(strings.Split(names, ", "), " or "))
		} else {
			clauses = append(clauses, "the skill name "+rest+" matches more than one skill")
		}
	}
	switch len(unknown) {
	case 0:
	case 1:
		clauses = append(clauses, "there is no skill named "+unknown[0])
	default:
		clauses = append(clauses, "there are no skills named "+strs.And(unknown))
	}
	return strings.Join(clauses, ", and ")
}

// supportingFiles returns relative paths of supporting files for a loaded skill.
func supportingFiles(view Result, dir string) []string {
	var out []string
	if linked, ok := view["linked_files"].(map[string][]string); ok {
		keys := slices.Sorted(maps.Keys(linked))
		slices.SortStableFunc(keys, func(a, b string) int {
			return cmp.Compare(supportIndex(a), supportIndex(b))
		})
		for _, key := range keys {
			for _, f := range linked[key] {
				out = append(out, filepath.ToSlash(filepath.Clean(f)))
			}
		}
	}
	if len(out) > 0 || dir == "" {
		return out
	}
	for _, sub := range supportDirs {
		for _, rel := range files(filepath.Join(dir, sub)) {
			if p := filepath.Join(dir, sub, filepath.FromSlash(rel)); !redirect(p) {
				out = append(out, sub+"/"+rel)
			}
		}
	}
	return out
}

// supportIndex returns the sort order for a support directory name.
func supportIndex(name string) int {
	if i := slices.Index(supportDirs, name); i >= 0 {
		return i
	}
	return len(supportDirs)
}

// message formats the complete prompt block for a loaded skill, including environment notes, config values, and supporting files.
func (s *Scope) message(ctx context.Context, l loaded, note, instruction, runtime string) string {
	python := l.view.Text("python")
	content := s.preprocess(ctx, l.view.Text("content"), l.dir, python)
	parts := []string{note, "", strings.TrimSpace(content)}
	if l.dir != "" {
		parts = append(parts, "", fmt.Sprintf("[Skill directory: %s]", l.dir), skillDirNote)
	}
	if python != "" {
		parts = append(parts, fmt.Sprintf("[Skill Python, which runs its scripts: %s]", python))
	}
	fm, _ := Parse(cmp.Or(l.view.Text("raw_content"), l.view.Text("content")))
	if vars := configVars(fm); len(vars) > 0 {
		resolved := s.resolved(vars)
		parts = append(parts, "", fmt.Sprintf("[Skill config (from %s/config.yaml):", filepath.Clean(s.Home())))
		for _, v := range vars {
			shown := "(not set)"
			if value := resolved[v.Key]; config.Truthy(value) {
				shown = fmt.Sprint(value)
			}
			parts = append(parts, fmt.Sprintf("  %s = %s", v.Key, shown))
		}
		parts = append(parts, "]")
	}
	if note := setupNote(l.view); note != "" {
		parts = append(parts, "", fmt.Sprintf("[Skill setup note: %s]", note))
	}
	if note := l.view.Text("deps_note"); note != "" {
		parts = append(parts, "", fmt.Sprintf("[Skill dependency note: %s]", note))
	}
	if files := supportingFiles(l.view, l.dir); len(files) > 0 && l.dir != "" {
		target := cmp.Or(l.view.Text("name"), filepath.Base(l.dir))
		if rel, err := filepath.Rel(filepath.Clean(s.Dir()), filepath.Clean(l.dir)); err == nil && filepath.IsLocal(rel) {
			target = rel
		}
		parts = append(parts, "", "[This skill has supporting files (paths relative to the skill directory above):]")
		for _, f := range files {
			parts = append(parts, "- "+f)
		}
		parts = append(parts, fmt.Sprintf("\nLoad any of these with skill_view(name=\"%s\", file_path=\"<path>\"), or run scripts directly by absolute path (e.g. `node %s%s", target, l.dir, supportingEnd))
	}
	if instruction != "" {
		parts = append(parts, "", instructionPrefix+instruction)
	}
	if runtime != "" {
		parts = append(parts, "", fmt.Sprintf("[Runtime note: %s]", runtime))
	}
	return strings.Join(parts, "\n")
}

// setupNote returns any required setup or skipped-setup note from a skill view.
func setupNote(view Result) string {
	if skipped, _ := view["setup_skipped"].(bool); skipped {
		return setupSkipped
	}
	if needed, _ := view["setup_needed"].(bool); needed {
		return view.Text("setup_note")
	}
	return ""
}

// block records skill usage and builds its formatted prompt message.
func (s *Scope) block(ctx context.Context, l loaded, note, instruction, runtime string) string {
	s.Used(ctx, l.name)
	return s.message(ctx, l, note, instruction, runtime)
}

// blockOptions configures batch skill loading.
type blockOptions struct {
	label    func(id string) string
	disabled map[string]bool
	// Treat disabled skills as missing instead of disabled.
	disabledMissing bool
	// Skills already loaded, counted toward Loaded without emitting duplicate blocks.
	already map[string]bool
}

// blocks loads each unique identifier once and returns loaded names, missing/disabled lists, and formatted blocks.
func (s *Scope) blocks(ctx context.Context, ids []string, load func(id string) (loaded, bool), note func(name string) string, opts blockOptions) ([]string, []string, []string, []string) {
	var names, missing, disabled, out []string
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		l, ok := load(id)
		if !ok {
			label := id
			if opts.label != nil {
				label = opts.label(id)
			}
			missing = append(missing, label)
			continue
		}
		bare := l.name
		if _, after, ok := strings.Cut(l.name, ":"); ok {
			bare = after
		}
		if opts.disabled[l.name] || opts.disabled[id] || strings.Contains(l.name, ":") && opts.disabled[bare] {
			switch {
			case opts.disabledMissing:
				missing = append(missing, id)
			default:
				disabled = append(disabled, cmp.Or(l.name, id))
			}
			continue
		}
		names = append(names, l.name)
		if !opts.already[l.name] {
			out = append(out, s.block(ctx, l, note(l.name), "", ""))
		}
	}
	return names, missing, disabled, out
}

// scaffold builds the header message for a multi-skill bundle or stacked invocation.
func scaffold(subject string, names, lead, missing, disabled []string, extra, instruction string) string {
	out := []string{fmt.Sprintf("[IMPORTANT: The user has invoked the %s, loading %d skills together. Treat every skill below as active guidance for this turn.]", subject, len(names)), ""}
	out = append(out, lead...)
	out = append(out, "Skills loaded: "+strings.Join(names, ", "))
	if len(missing) > 0 {
		out = append(out, "Skills missing (skipped): "+strings.Join(missing, ", "))
	}
	if len(disabled) > 0 {
		out = append(out, "Skills disabled for this platform (skipped): "+strings.Join(disabled, ", "))
	}
	if extra != "" {
		out = append(out, "", "Bundle instruction: "+extra)
	}
	if instruction != "" {
		out = append(out, "", "User instruction: "+instruction)
	}
	return strings.Join(out, "\n")
}

// Invocation holds the formatted prompt message and skill lists from a slash command.
type Invocation struct {
	Message string
	Loaded  []string
	Missing []string
}

// Invoke expands a typed slash command into a skill invocation, stacked skill group, or bundle, and returns false if none matches.
func (s *Scope) Invoke(ctx context.Context, line string, taken Taken) (Invocation, bool, error) {
	command, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
	name, ok := strings.CutPrefix(command, "/")
	if !ok || name == "" {
		return Invocation{}, false, nil
	}
	rest = strings.TrimSpace(rest)
	commands := s.Commands(taken)
	key, ok := resolveKey(name, commands)
	if !ok {
		return s.invokeBundle(ctx, name, rest)
	}
	keys := []string{key}
	remaining := rest
	for len(keys) < maxStacked {
		stripped := strings.TrimLeftFunc(remaining, unicode.IsSpace)
		next, tail, _ := strings.Cut(stripped, " ")
		word, isCommand := strings.CutPrefix(next, "/")
		if !isCommand {
			break
		}
		key, ok := resolveKey(word, commands)
		if !ok || slices.Contains(keys, key) {
			break
		}
		keys = append(keys, key)
		remaining = tail
	}
	if len(keys) > 1 {
		instruction := strings.TrimSpace(remaining)
		names, missing, _, blocks := s.blocks(ctx, keys, func(key string) (loaded, bool) {
			return s.load(ctx, commands[key].Identifier)
		}, func(name string) string {
			return fmt.Sprintf("[Loaded as part of the stacked skill invocation \"%s\".]", name)
		}, blockOptions{})
		if len(blocks) > 0 {
			var slashed []string
			for _, k := range keys {
				slashed = append(slashed, "/"+k)
			}
			header := scaffold(fmt.Sprintf("\"%s\" stacked skill bundle", strings.Join(slashed, " ")), names, nil, missing, nil, "", instruction)
			return Invocation{Message: strings.Join(append([]string{header}, blocks...), "\n\n"), Loaded: names, Missing: missing}, true, nil
		}
	}
	l, ok := s.load(ctx, commands[key].Identifier)
	if !ok {
		return Invocation{}, false, fmt.Errorf("Failed to load skill for /%s.", key)
	}
	note := fmt.Sprintf("[IMPORTANT: The user has invoked the \"%s\" skill, indicating they want you to follow its instructions. The full skill content is loaded below.]", l.name)
	return Invocation{Message: s.block(ctx, l, note, rest, ""), Loaded: []string{l.name}}, true, nil
}

// Preload formats system prompt blocks for the skills a session preloads, returning the combined text, loaded names, and missing
// identifiers.
func (s *Scope) Preload(ctx context.Context, identifiers []string, already map[string]bool) (string, []string, []string) {
	ids := make([]string, len(identifiers))
	for i, id := range identifiers {
		ids[i] = strings.TrimSpace(id)
	}
	names, missing, _, parts := s.blocks(ctx, ids, func(id string) (loaded, bool) { return s.load(ctx, id) }, func(name string) string {
		return fmt.Sprintf("[IMPORTANT: The user started this session with the \"%s\" skill preloaded. Treat its instructions as active guidance for the duration of this session unless the user overrides them.]", name)
	}, blockOptions{label: func(id string) string { return s.missingLabel(ctx, id) }, disabled: s.Disabled(), disabledMissing: true, already: already})
	return strings.Join(parts, "\n\n"), names, missing
}

// autoLoad returns deduplicated skill names from skills.auto_load.
func (s *Scope) autoLoad() []string {
	var out []string
	for _, name := range s.Config.GetStringSlice(skillsconfig.AutoLoad) {
		if name = strings.TrimSpace(name); name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

// AutoLoaded formats system prompt blocks for skills configured in skills.auto_load.
func (s *Scope) AutoLoaded(ctx context.Context) (string, []string, []string) {
	auto := s.autoLoad()
	if len(auto) == 0 {
		return "", nil, nil
	}
	names, missing, _, parts := s.blocks(ctx, auto, func(id string) (loaded, bool) { return s.load(ctx, id) }, func(name string) string {
		return fmt.Sprintf("[IMPORTANT: The \"%s\" skill is auto-loaded via config (skills.auto_load). Treat its instructions as active guidance for the duration of this session unless the user overrides them.]", name)
	}, blockOptions{disabled: s.Disabled(), disabledMissing: true})
	return strings.Join(parts, "\n\n"), names, missing
}

// Describe formats a skill-loading message back into its original slash command and instruction for session titles and transcripts.
func Describe(content, separator string) (string, bool) {
	if strings.HasPrefix(content, autoLoadPrefix) {
		return describeAutoLoaded(content)
	}
	if !strings.HasPrefix(content, invokedPrefix) {
		return "", false
	}
	name := ""
	if m := invokedName().FindStringSubmatch(content); m != nil {
		name = strings.TrimSpace(m[1])
	}
	label := name
	if !strings.HasPrefix(name, "/") {
		label = "/" + name
	}
	if instruction, ok := Instruction(content); ok && instruction != "" {
		if instruction = strs.Line(instruction); instruction != "" {
			if name != "" {
				return label + separator + instruction, true
			}
			return instruction, true
		}
	}
	if name != "" {
		return label, true
	}
	return "", false
}

// Instruction extracts the user instruction from a skill invocation message, or returns content unchanged for plain messages.
func Instruction(content string) (string, bool) {
	if !strings.HasPrefix(content, invokedPrefix) {
		return content, true
	}
	if strings.Contains(content, bundleMarker) {
		return between(content, bundleInstruction, bundleFirstBlock, false)
	}
	if strings.Contains(content, invokedMarker) {
		return between(content, instructionPrefix, runtimePrefix, true)
	}
	return "", false
}

// between extracts the trimmed substring between marker and stop.
func between(content, marker, stop string, last bool) (string, bool) {
	at := strings.Index(content, marker)
	if last {
		at = strings.LastIndex(content, marker)
	}
	if at < 0 {
		return "", false
	}
	span, _, _ := strings.Cut(content[at+len(marker):], stop)
	span = strings.TrimSpace(span)
	return span, span != ""
}

// describeAutoLoaded extracts the user message following the last auto-loaded skill block.
func describeAutoLoaded(content string) (string, bool) {
	name := ""
	if m := autoLoadName().FindStringSubmatch(content); m != nil {
		name = m[1]
	}
	bare := func() (string, bool) {
		if name != "" {
			return "/" + name, true
		}
		return "", false
	}
	end := strings.LastIndex(content, skillDirNoteEnd)
	if end < 0 {
		return bare()
	}
	tail := strings.TrimLeftFunc(content[end+len(skillDirNoteEnd):], unicode.IsSpace)
	for {
		closing := ""
		for _, pair := range trailingBlock {
			if strings.HasPrefix(tail, pair[0]) {
				closing = pair[1]
				break
			}
		}
		if closing == "" {
			break
		}
		if cut := strings.Index(tail, closing); cut >= 0 {
			tail = strings.TrimLeftFunc(tail[cut+len(closing):], unicode.IsSpace)
		} else {
			tail = ""
		}
	}
	if joined := strs.Line(tail); joined != "" {
		return joined, true
	}
	return bare()
}

// Learn builds the prompt sent by /learn for the given request or the default workflow.
func Learn(request string, width int) string {
	request = strings.TrimSpace(request)
	if request == "" {
		request = learnDefault
	}
	return "[/learn] The user wants you to learn a reusable skill from the request below, and save it.\n\nTHE REQUEST:\n" + request + "\n\n" + learnBody(width)
}

// Slash returns all skill and bundle slash commands, letting skills take precedence over bundles.
func (s *Scope) Slash(taken Taken) (map[string]Command, error) {
	commands := s.Commands(taken)
	bundles, err := s.Bundles()
	if err != nil {
		return nil, err
	}
	for slug, bundle := range bundles {
		if _, claimed := commands[slug]; !claimed && (taken == nil || !taken(slug)) {
			commands[slug] = Command{Key: slug, Name: bundle.Name, Description: bundle.Description, Skills: bundle.Skills}
		}
	}
	return commands, nil
}

// Reloaded summarizes slash command additions and removals after a skill reload.
type Reloaded struct {
	Added, Removed []Command
	// Total number of active skill and bundle slash commands.
	Total int
}

// Reload clears skill caches and returns the slash command diff.
func (s *Scope) Reload(taken Taken) (Reloaded, error) {
	before, err := s.Slash(taken)
	if err != nil {
		return Reloaded{}, err
	}
	s.registry.Forget()
	after, err := s.Slash(taken)
	if err != nil {
		return Reloaded{}, err
	}
	out := Reloaded{Total: len(after)}
	for _, key := range slices.Sorted(maps.Keys(after)) {
		if _, had := before[key]; !had {
			out.Added = append(out.Added, after[key])
		}
	}
	for _, key := range slices.Sorted(maps.Keys(before)) {
		if _, has := after[key]; !has {
			out.Removed = append(out.Removed, before[key])
		}
	}
	return out, nil
}
