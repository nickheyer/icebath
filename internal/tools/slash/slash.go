package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	toolsserver "github.com/lotekrelay/icebath/v2/internal/tools/server"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Slash command name and the subcommands /tools takes.
const (
	command = "tools"
	list    = "list"
	search  = "search"
	enable  = "enable"
	disable = "disable"
	place   = "place"
	base    = "base"
	reset   = "reset"
)

// usage is the /tools argument syntax shown in help and error messages.
const usage = "[@profile] [list | <group or tool> | search <words> | enable <tool or group>... | disable <tool or group>... | " +
	"place [<place> [enable <toolset>... | disable <toolset>... | base <toolset> | reset]]]"

type filler struct {
	tools *tools.Tools
}

// Register adds the /tools command and its argument completion to the slash registry.
func Register(host *slash.Slash, t *tools.Tools) {
	host.Register(filler{tools: t})
}

func (f filler) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: command, UiAction: slash.OpenView(command), Usage: usage, Help: "List, search, and turn the agent's tools on or off", Run: f.run}}
}

// run dispatches /tools to the verb its first word names, in the profile an "@profile" prefix names or the session's own, showing
// the session's tools when there is no verb and a group or a tool when the words name one.
func (f filler) run(ctx context.Context, call *slash.Call) (string, error) {
	cfg, rest := call.Config, strings.TrimSpace(call.Argument)
	if named, after := profile.Split(call.Argument); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, rest = reached, after
	}
	words := strings.Fields(rest)
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0])
	}
	switch verb {
	case list:
		return f.listed(ctx, call, cfg), nil
	case search:
		return f.searched(cfg, words[1:])
	case enable, disable:
		return f.turned(ctx, cfg, verb, words[1:])
	case place:
		return f.placed(ctx, cfg, words[1:])
	case "":
		return f.shown(ctx, call, cfg), nil
	}
	if said, ok := f.detailed(ctx, cfg, strings.Join(words, " "), told(call, cfg)); ok {
		return said, nil
	}
	return "", fmt.Errorf("No tool, tool group or /tools subcommand is called %q. Use /tools %s.", strings.Join(words, " "), usage)
}

// told returns how a /tools command in an answer names the profile of cfg: "/tools " for the session's own profile, and
// "/tools @<profile> " for another one, so a command the answer suggests changes the profile the answer is about.
func told(call *slash.Call, cfg *config.Config) string {
	if call.Config == nil || cfg.Profile() == call.Config.Profile() {
		return "/" + command + " "
	}
	return "/" + command + " @" + cfg.Profile() + " "
}

// shown lists the tools the session's place offers in the profile of cfg, grouped by toolset, each with the first sentence of its
// description.
func (f filler) shown(ctx context.Context, call *slash.Call, cfg *config.Config) string {
	surface := call.Platform
	listing := toolsserver.Listed(ctx, f.tools, cfg, &surface)
	if len(listing.GetOffered()) == 0 {
		return "No tools are available in this session."
	}
	byName := map[string]*toolsv1.Tool{}
	for _, tool := range listing.GetTools() {
		byName[tool.GetName()] = tool
	}
	sets := map[string][]*toolsv1.Tool{}
	for _, name := range listing.GetOffered() {
		if tool := byName[name]; tool != nil {
			set := cmp.Or(tool.GetToolset(), "other")
			sets[set] = append(sets[set], tool)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Available tools (%d):", len(listing.GetOffered()))
	for _, set := range slices.Sorted(maps.Keys(sets)) {
		fmt.Fprintf(&b, "\n\n[%s]", set)
		for _, tool := range sets[set] {
			fmt.Fprintf(&b, "\n  %s: %s", tool.GetName(), firstSentence(tool.GetDescription()))
		}
	}
	return b.String()
}

// listed reports each toolset's state in the session's place in the profile of cfg: built-in, custom, and plugin or server toolsets,
// the tools the profile's disabled list cuts from an enabled toolset, and any toolset configuration problems.
func (f filler) listed(ctx context.Context, call *slash.Call, cfg *config.Config) string {
	listing := toolsserver.Listed(ctx, f.tools, cfg, nil)
	at := placeOf(listing, call.Platform)
	held := map[string]bool{}
	var b strings.Builder
	if at != nil {
		for _, reached := range at.GetTools() {
			held[reached.GetTool()] = true
		}
		fmt.Fprintf(&b, "Toolsets for %s (starts from %s, ~%s):", cmp.Or(at.GetTitle(), at.GetName()), cmp.Or(at.GetBase(), "all toolsets"),
			strs.Count(int(at.GetTokens()), "token"))
	} else {
		b.WriteString("Toolsets:")
	}
	var builtin, own, loose []*toolsv1.Set
	for _, set := range listing.GetSets() {
		switch {
		case set.GetOwn():
			own = append(own, set)
		case set.GetLoose():
			loose = append(loose, set)
		case len(set.GetMembers()) == 0:
			builtin = append(builtin, set)
		}
	}
	section := func(title string, sets []*toolsv1.Set) {
		if len(sets) == 0 {
			return
		}
		b.WriteString("\n\n" + title + ":")
		for _, set := range sets {
			b.WriteString("\n  " + setLine(set, held, at == nil))
			if cut := set.GetDisabled(); len(cut) > 0 && len(cut) < len(set.GetTools()) {
				fmt.Fprintf(&b, "\n      %s turned off in the disabled tools list (run %senable %s to restore)", strings.Join(cut, ", "),
					told(call, cfg), strings.Join(cut, " "))
			}
		}
	}
	section("Built-in toolsets", builtin)
	section("Custom toolsets", own)
	section("Plugin and server toolsets", loose)
	problems := listing.GetProblems()
	if at != nil {
		problems = append(problems, at.GetProblems()...)
	}
	if len(problems) > 0 {
		b.WriteString("\n\nProblems:")
		for _, problem := range slices.Compact(slices.Sorted(slices.Values(problems))) {
			b.WriteString("\n  " + problem)
		}
	}
	return b.String()
}

// setLine formats one toolset row: its state in the place (on, off, or how many of its tools), name, summary, and token weight.
func setLine(set *toolsv1.Set, held map[string]bool, anywhere bool) string {
	names := set.GetTools()
	on := 0
	for _, name := range names {
		if anywhere || held[name] {
			on++
		}
	}
	state := "on"
	switch {
	case len(names) == 0 || on == 0:
		state = "off"
	case on < len(names):
		state = fmt.Sprintf("%d of %d on", on, len(names))
	}
	line := fmt.Sprintf("%-10s %s", state, set.GetName())
	if about := cmp.Or(set.GetAbout(), set.GetTitle()); about != "" && about != set.GetName() {
		line += "  " + about
	}
	if tokens := set.GetTokens(); tokens > 0 {
		line += fmt.Sprintf(" (~%s)", strs.Count(int(tokens), "token"))
	}
	return line
}

// searched runs one tool_search query made of the remaining words against the profile of cfg and lists the matches.
func (f filler) searched(cfg *config.Config, words []string) (string, error) {
	if len(words) == 0 {
		return "Usage: /tools search <words>\n  Example: /tools search github create issue", nil
	}
	found, err := toolsserver.Searched(f.tools, cfg, []string{strings.Join(words, " ")}, 0)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, answer := range found.GetAnswers() {
		if len(answer.GetTools()) == 0 {
			fmt.Fprintf(&b, "No searchable tool matches %q (%s indexed).", answer.GetQuery(), strs.Count(int(found.GetTotal()), "tool"))
			continue
		}
		fmt.Fprintf(&b, "Tools matching %q:", answer.GetQuery())
		for _, tool := range answer.GetTools() {
			line := "\n  " + tool.GetName()
			if group := tool.GetGroup(); group != "" {
				line += " (" + group + ")"
			}
			b.WriteString(line + ": " + firstSentence(tool.GetDescription()))
		}
	}
	return b.String(), nil
}

// turned enables or disables the named tools, toolsets, groups, or "server:tool" MCP tools for the profile of cfg.
func (f filler) turned(ctx context.Context, cfg *config.Config, verb string, names []string) (string, error) {
	if len(names) == 0 {
		return fmt.Sprintf("Usage: /tools %s <tool or group>...\n  Example: /tools %s web\n  For one MCP server tool: /tools %s github:create_issue",
			verb, verb, verb), nil
	}
	if err := widening(ctx, verb == enable); err != nil {
		return "", err
	}
	response, err := toolsserver.Turned(f.tools, cfg, names, verb == enable)
	if err != nil {
		return "", err
	}
	return response.GetSaid(), nil
}

// placed lists the places of the profile of cfg, shows one, or changes its base toolset, toolset additions and exclusions, or
// defaults.
func (f filler) placed(ctx context.Context, cfg *config.Config, words []string) (string, error) {
	listing := toolsserver.Listed(ctx, f.tools, cfg, nil)
	if len(words) == 0 {
		if len(listing.GetPlaces()) == 0 {
			return "No places are configured.", nil
		}
		var b strings.Builder
		b.WriteString("Places:")
		for _, at := range listing.GetPlaces() {
			fmt.Fprintf(&b, "\n  %s  %s (starts from %s, %s)", at.GetName(), cmp.Or(at.GetTitle(), at.GetName()), cmp.Or(at.GetBase(), "all toolsets"),
				strs.Count(len(at.GetTools()), "tool"))
		}
		return b.String(), nil
	}
	at := placeOf(listing, words[0])
	if at == nil {
		return "", fmt.Errorf("No place is called %q. Run /tools place to list the places.", words[0])
	}
	if len(words) == 1 {
		return placeDetail(at), nil
	}
	arrangement := tools.Arrangement{}
	switch strings.ToLower(words[1]) {
	case enable, disable:
		if len(words) < 3 {
			return fmt.Sprintf("Usage: /tools place %s %s <toolset>...", at.GetName(), strings.ToLower(words[1])), nil
		}
		arrangement.Turn, arrangement.On = words[2:], strings.EqualFold(words[1], enable)
	case base:
		chosen := strings.Join(words[2:], " ")
		arrangement.Base = &chosen
	case reset:
		arrangement.Reset = true
	default:
		return "", fmt.Errorf("Unknown /tools place action %q. Use enable, disable, base, or reset.", words[1])
	}
	// A toolset added to a place, a new base toolset and a reset to the defaults can each turn tools on there.
	if err := widening(ctx, arrangement.On || arrangement.Base != nil || arrangement.Reset); err != nil {
		return "", err
	}
	return toolsserver.Arranged(f.tools, cfg, at.GetName(), arrangement)
}

// detailed describes the tool group or the tool that named names in the profile of cfg, matching group titles, tool names and tool
// titles without regard to letter case. It reports false when nothing is called that.
func (f filler) detailed(ctx context.Context, cfg *config.Config, named, prefix string) (string, bool) {
	listing := toolsserver.Listed(ctx, f.tools, cfg, nil)
	for _, group := range listing.GetGroups() {
		if strings.EqualFold(group.GetTitle(), named) {
			return groupDetail(group, listing.GetTools()), true
		}
	}
	for _, tool := range listing.GetTools() {
		if strings.EqualFold(tool.GetName(), named) || strings.EqualFold(tool.GetTitle(), named) {
			return toolDetail(tool, prefix), true
		}
	}
	return "", false
}

// groupDetail describes a tool group: its standing, each of its tools on or off with the reason an enabled one cannot run, where an
// externally managed group is managed, and the settings sections that hold its options.
func groupDetail(group *toolsv1.Group, all []*toolsv1.Tool) string {
	var b strings.Builder
	b.WriteString(group.GetTitle() + ": " + group.GetState())
	if note := group.GetNote(); note != "" {
		b.WriteString(", " + note)
	}
	if group.GetManagement() == toolsv1.GroupManagement_GROUP_MANAGEMENT_EXTERNAL {
		if state := group.GetManagedState(); state != "" {
			b.WriteString(" (" + state + ")")
		}
		if note := group.GetManagedNote(); note != "" {
			b.WriteString("\n" + note)
		}
	}
	for _, tool := range all {
		if tool.GetGroup() != group.GetTitle() {
			continue
		}
		fmt.Fprintf(&b, "\n  %-4s %s", toolState(tool), tool.GetName())
		if about := cmp.Or(tool.GetAbout(), firstSentence(tool.GetDescription())); about != "" {
			b.WriteString("  " + about)
		}
		if lacks := tool.GetLacks(); lacks != "" && !tool.GetDisabled() {
			b.WriteString("\n       Cannot run: " + lacks)
		}
	}
	if refs := group.GetSectionRefs(); len(refs) > 0 {
		var keys []string
		for _, ref := range refs {
			keys = append(keys, ref.GetKey()+" ("+cmp.Or(ref.GetTitle(), ref.GetKey())+")")
		}
		b.WriteString("\nOptions in /settings: " + strings.Join(keys, ", "))
	}
	if link := group.GetLink(); link != nil {
		if guidance := link.GetGuidance(); guidance != "" {
			b.WriteString("\n" + guidance)
		}
		if command := link.GetSlashCommand(); command != "" {
			b.WriteString("\nManage it with /" + command + ".")
		}
	}
	return b.String()
}

// toolDetail describes one tool: its title and name, what it does, its toolset and group, whether it is on and can run, how a session
// loads it, its weight in every request, and the kind and fields of its result. prefix is the /tools command, with its profile, that
// a suggested change runs.
func toolDetail(tool *toolsv1.Tool, prefix string) string {
	var b strings.Builder
	b.WriteString(cmp.Or(tool.GetTitle(), tool.GetName()) + " (" + tool.GetName() + ")")
	if about := cmp.Or(tool.GetAbout(), firstSentence(tool.GetDescription())); about != "" {
		b.WriteString("\n" + about)
	}
	fmt.Fprintf(&b, "\nToolset: %s, group: %s", cmp.Or(tool.GetToolset(), "none"), cmp.Or(tool.GetGroup(), "none"))
	switch {
	case tool.GetDisabled():
		b.WriteString("\nOff: turned off in the disabled tools list. Run " + prefix + "enable " + tool.GetName() + " to turn it on.")
	case tool.GetLacks() != "":
		b.WriteString("\nOn, but it cannot run: " + tool.GetLacks())
	default:
		b.WriteString("\nOn")
	}
	if why := tool.GetSearch(); why != "" {
		b.WriteString("\nLoaded through tool search: " + why)
	}
	if tokens := tool.GetTokens(); tokens > 0 {
		b.WriteString("\nAdds about " + strs.Count(int(tokens), "token") + " to every request that offers it.")
	}
	display := tool.GetDisplay()
	if kind := resultKind(display.GetViewKind()); kind != "" {
		b.WriteString("\nResult: " + kind)
	}
	if properties := display.GetReturns().GetFields()["properties"].GetStructValue().GetFields(); len(properties) > 0 {
		b.WriteString("\nResult fields: " + strings.Join(slices.Sorted(maps.Keys(properties)), ", "))
	}
	return b.String()
}

// toolState is the state column of a tool in a group: on or off.
func toolState(tool *toolsv1.Tool) string {
	if tool.GetDisabled() {
		return "off"
	}
	return "on"
}

// resultKind names a kind of tool result in words, or returns empty for a tool of no listed kind.
func resultKind(kind toolsv1.ToolViewKind) string {
	switch kind {
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_DIFF:
		return "a change to files, as a diff"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_TERMINAL:
		return "a command's output and exit code"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_CONTENT_BLOCKS:
		return "content blocks of an MCP server or an extension"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_MEDIA_IMAGE:
		return "an image"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_MEDIA_VIDEO:
		return "a video"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_TASK_LIST:
		return "the session task list"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_SEARCH_RESULTS:
		return "search results"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_CONNECTIONS:
		return "connections"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_DELEGATION:
		return "work handed to subagents"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_CLARIFY:
		return "a question to you and your answer"
	case toolsv1.ToolViewKind_TOOL_VIEW_KIND_FILE_READ:
		return "the contents of a file, a page or a document"
	default:
		return ""
	}
}

// widening blocks profile-wide changes that enable tools when the sender cannot relax session-wide protections (see tools.GuardOf),
// such as shared-chat members, restricted senders, or chat-scheduled runs. Disabling tools is always allowed.
func widening(ctx context.Context, adds bool) error {
	if why := tools.GuardOf(ctx); adds && why != "" {
		return errors.New(why)
	}
	return nil
}

// placeDetail describes a place's toolset configuration and the tools it resolves to.
func placeDetail(at *toolsv1.Place) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)", cmp.Or(at.GetTitle(), at.GetName()), at.GetName())
	if about := at.GetAbout(); about != "" {
		b.WriteString("\n" + about)
	}
	fmt.Fprintf(&b, "\nStarts from: %s", cmp.Or(at.GetBase(), "all toolsets"))
	if bundle := at.GetBundle(); bundle != "" && bundle != at.GetBase() {
		fmt.Fprintf(&b, " (default %s)", bundle)
	}
	for _, part := range []struct {
		title string
		names []string
	}{{"Added", at.GetAdds()}, {"Excluded", at.GetLeaves()}, {"Turned on", at.GetOn()}, {"Turned off", at.GetOff()}} {
		if len(part.names) > 0 {
			fmt.Fprintf(&b, "\n%s: %s", part.title, strings.Join(part.names, ", "))
		}
	}
	fmt.Fprintf(&b, "\nTools (%d, ~%s):", len(at.GetTools()), strs.Count(int(at.GetTokens()), "token"))
	for _, reached := range at.GetTools() {
		b.WriteString("\n  " + reached.GetTool())
		if from := reached.GetFrom(); from != "" {
			b.WriteString("  " + from)
		}
	}
	for _, problem := range at.GetProblems() {
		b.WriteString("\nProblem: " + problem)
	}
	return b.String()
}

// placeOf returns the listed place called name, or nil.
func placeOf(listing *toolsv1.ListResponse, name string) *toolsv1.Place {
	for _, at := range listing.GetPlaces() {
		if strings.EqualFold(at.GetName(), name) {
			return at
		}
	}
	return nil
}

// firstSentence returns the first line of a description cut after its first sentence, splitting on ". " so "e.g." and "v2.0" stay
// intact.
func firstSentence(description string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(description), "\n")
	if at := strings.Index(line, ". "); at >= 0 {
		return line[:at+1]
	}
	return line
}

// Fill returns completions for tool and toolset names, group titles, and places in /tools.
func (f filler) Fill(_ context.Context, ask slash.Ask) ([]slash.Value, bool) {
	if ask.Command != command || ask.Config == nil {
		return nil, false
	}
	var out []slash.Value
	switch strings.ToLower(ask.Hole) {
	case "tool or group", "toolset":
		on := slices.Contains(ask.Words, enable)
		if !on && !slices.Contains(ask.Words, disable) {
			return nil, true
		}
		off := map[string]bool{}
		for _, name := range ask.Config.GetStringSlice(toolsconfig.Disabled) {
			off[name] = true
		}
		defs := f.tools.Of(ask.Config)
		groups := tools.Groups(defs)
		named := func(name string) bool {
			return slices.ContainsFunc(ask.Words, func(word string) bool { return strings.EqualFold(word, name) })
		}
		var sets, each []slash.Value
		seen := map[string]bool{}
		for _, def := range defs {
			if def.Toolset != "" && !seen[def.Toolset] && !named(def.Toolset) {
				seen[def.Toolset] = true
				sets = append(sets, slash.Value{Text: def.Toolset, About: "all tools in " + cmp.Or(groups[def.Toolset], def.Toolset)})
			}
			// Offer disabled tools after enable, and enabled tools after disable.
			if off[def.Name] == on && !named(def.Name) {
				each = append(each, slash.Value{Text: def.Name, About: def.Label()})
			}
		}
		out = append(sets, each...)
	case "group":
		for _, standing := range f.tools.Standings(ask.Config) {
			if !standing.Group.External() {
				out = append(out, slash.Value{Text: standing.Group.Title, About: standing.State})
			}
		}
	case "group or tool":
		for _, standing := range f.tools.Standings(ask.Config) {
			out = append(out, slash.Value{Text: standing.Group.Title, About: standing.State})
		}
		for _, def := range f.tools.Of(ask.Config) {
			out = append(out, slash.Value{Text: def.Name, About: def.Label()})
		}
	case "place", "<place>":
		for _, at := range f.tools.Places() {
			out = append(out, slash.Value{Text: at.Surface, About: at.Title})
		}
	default:
		return nil, false
	}
	return out, true
}
