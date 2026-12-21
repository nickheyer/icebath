package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	toolsserver "github.com/nickheyer/icebath/v2/internal/tools/server"
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
const usage = "[list | search <words> | enable <tool or group>... | disable <tool or group>... | " +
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

// run dispatches /tools to the verb its first word names, showing the session's tools when there is none.
func (f filler) run(ctx context.Context, call *slash.Call) (string, error) {
	words := strings.Fields(call.Argument)
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0])
	}
	switch verb {
	case list:
		return f.listed(ctx, call), nil
	case search:
		return f.searched(call, words[1:])
	case enable, disable:
		return f.turned(ctx, call, verb, words[1:])
	case place:
		return f.placed(ctx, call, words[1:])
	case "":
		return f.shown(ctx, call), nil
	}
	return "", fmt.Errorf("Unknown /tools subcommand %q. Use /tools %s.", words[0], usage)
}

// shown lists the tools the session's place offers, grouped by toolset, each with the first sentence of its description.
func (f filler) shown(ctx context.Context, call *slash.Call) string {
	surface := call.Platform
	listing := toolsserver.Listed(ctx, f.tools, call.Config, &surface)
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

// listed reports each toolset's state in the session's place: built-in, custom, and plugin or server toolsets, the tools the profile's
// disabled list cuts from an enabled toolset, and any toolset configuration problems.
func (f filler) listed(ctx context.Context, call *slash.Call) string {
	listing := toolsserver.Listed(ctx, f.tools, call.Config, nil)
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
				fmt.Fprintf(&b, "\n      %s turned off in the disabled tools list (run /tools enable %s to restore)", strings.Join(cut, ", "),
					strings.Join(cut, " "))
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

// searched runs one tool_search query made of the remaining words and lists the matches.
func (f filler) searched(call *slash.Call, words []string) (string, error) {
	if len(words) == 0 {
		return "Usage: /tools search <words>\n  Example: /tools search github create issue", nil
	}
	found, err := toolsserver.Searched(f.tools, call.Config, []string{strings.Join(words, " ")}, 0)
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

// turned enables or disables the named tools, toolsets, groups, or "server:tool" MCP tools for the session's profile.
func (f filler) turned(ctx context.Context, call *slash.Call, verb string, names []string) (string, error) {
	if len(names) == 0 {
		return fmt.Sprintf("Usage: /tools %s <tool or group>...\n  Example: /tools %s web\n  For one MCP server tool: /tools %s github:create_issue",
			verb, verb, verb), nil
	}
	if err := widening(ctx, verb == enable); err != nil {
		return "", err
	}
	response, err := toolsserver.Turned(f.tools, call.Config, names, verb == enable)
	if err != nil {
		return "", err
	}
	return response.GetSaid(), nil
}

// placed lists places, shows one, or changes its base toolset, toolset additions and exclusions, or defaults.
func (f filler) placed(ctx context.Context, call *slash.Call, words []string) (string, error) {
	listing := toolsserver.Listed(ctx, f.tools, call.Config, nil)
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
	return toolsserver.Arranged(f.tools, call.Config, at.GetName(), arrangement)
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
	case "place", "<place>":
		for _, at := range f.tools.Places() {
			out = append(out, slash.Value{Text: at.Surface, About: at.Title})
		}
	default:
		return nil, false
	}
	return out, true
}
