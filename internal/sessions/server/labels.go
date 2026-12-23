package server

import (
	"cmp"
	"encoding/json"
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
	"github.com/lotekrelay/icebath/v2/pkg/toolsearch"
)

// labelPreview caps the argument preview a label carries.
const labelPreview = 120

// labelIndex caches registered tool definitions and resolved group titles for one labelling pass.
type labelIndex struct {
	registry *tools.Registry
	defs     map[string]tools.Def
	groups   map[string]string
}

func newLabelIndex(registry *tools.Registry) *labelIndex {
	defs := registry.Tools()
	byName := make(map[string]tools.Def, len(defs))
	for _, def := range defs {
		if _, exists := byName[def.Name]; !exists {
			byName[def.Name] = def
		}
	}
	return &labelIndex{
		registry: registry,
		defs:     byName,
		groups:   tools.Groups(defs),
	}
}

func (idx *labelIndex) def(name string) (tools.Def, bool) {
	if def, ok := idx.defs[name]; ok {
		return def, true
	}
	return idx.registry.Def(name)
}

func (idx *labelIndex) group(def tools.Def) string {
	if def.Toolset != "" {
		if title := idx.groups[def.Toolset]; title != "" {
			return title
		}
	}
	if def.Group != "" {
		return def.Group
	}
	if def.Toolset != "" {
		return strs.Capital(strings.NewReplacer("_", " ", "-", " ").Replace(def.Toolset))
	}
	return ""
}

// Labelled returns message with a readable label in the language said on every tool call it carries, so a client renders what a
// call does without parsing tool names. A bridged call gets one label for each call it carries. The message itself is returned when
// it has no tool calls, and it is never changed in place.
func Labelled(said *lang.Language, registry *tools.Registry, message *sessionsv1.Message) *sessionsv1.Message {
	if registry == nil || len(message.GetToolCalls()) == 0 {
		return message
	}
	return labelMessage(said, newLabelIndex(registry), message)
}

// labelMessage clones message and populates labels on every tool call using said and index.
func labelMessage(said *lang.Language, index *labelIndex, message *sessionsv1.Message) *sessionsv1.Message {
	if len(message.GetToolCalls()) == 0 {
		return message
	}
	out := proto.CloneOf(message)
	for _, call := range out.GetToolCalls() {
		call.Labels = labelsOf(said, index, call.GetName(), cmp.Or(call.GetShown(), call.GetArguments()))
	}
	return out
}

// labelsOf describes one model-facing call: the tool search bridge by what it looks up or carries, and any other tool directly.
func labelsOf(said *lang.Language, index *labelIndex, name, arguments string) []*sessionsv1.ToolLabel {
	switch name {
	case tools.SearchTool:
		first := ""
		for _, query := range listed(arguments, "queries") {
			if first = strings.TrimSpace(query); first != "" {
				break
			}
		}
		def, _ := index.def(name)
		icon := cmp.Or(def.Icon, tools.IconSearch)
		viewKind := def.EffectiveViewKind()
		if viewKind == tools.ViewUnspecified {
			viewKind = tools.ViewSearchResults
		}
		return []*sessionsv1.ToolLabel{buildLabel(labelSpec{
			origin:       sessionsv1.ToolOrigin_TOOL_ORIGIN_BUILTIN,
			app:          said.Copy("", "Searching tools"),
			action:       strs.Line(safetext.CleanText(first)),
			icon:         icon,
			viewKind:     tools.ViewKindProto(viewKind),
			viewHint:     def.View,
			group:        cmp.Or(index.group(def), "Tool search"),
			name:         name,
			carriesTasks: def.Tasks,
			latestOnly:   def.EffectiveLatestOnly(),
		})}
	case tools.DescribeTool:
		def, _ := index.def(name)
		icon := cmp.Or(def.Icon, tools.IconRead)
		viewKind := def.EffectiveViewKind()
		if viewKind == tools.ViewUnspecified {
			viewKind = tools.ViewFileRead
		}
		return []*sessionsv1.ToolLabel{buildLabel(labelSpec{
			origin:       sessionsv1.ToolOrigin_TOOL_ORIGIN_BUILTIN,
			app:          said.Copy("", "Reading tool details"),
			action:       strs.Count(len(listed(arguments, "names")), "tool"),
			icon:         icon,
			viewKind:     tools.ViewKindProto(viewKind),
			viewHint:     def.View,
			group:        cmp.Or(index.group(def), "Tool search"),
			name:         name,
			carriesTasks: def.Tasks,
			latestOnly:   def.EffectiveLatestOnly(),
		})}
	case tools.CallTool:
		calls, refusal := toolsearch.Calls(cmp.Or(strings.TrimSpace(arguments), "{}"))
		if refusal != "" {
			return nil
		}
		labels := make([]*sessionsv1.ToolLabel, 0, len(calls))
		for _, call := range calls {
			if strings.TrimSpace(call.Name) == "" {
				labels = append(labels, buildLabel(labelSpec{
					origin:   sessionsv1.ToolOrigin_TOOL_ORIGIN_UNSPECIFIED,
					app:      said.Copy("", "Unnamed call"),
					viewKind: toolsv1.ToolViewKind_TOOL_VIEW_KIND_UNSPECIFIED,
				}))
				continue
			}
			labels = append(labels, labelOf(said, index, call.Name, call.Arguments))
		}
		return labels
	}
	return []*sessionsv1.ToolLabel{labelOf(said, index, name, arguments)}
}

// labelOf describes one tool by name using its registered definition, or falls back to a generic unknown-tool label.
func labelOf(said *lang.Language, index *labelIndex, name, arguments string) *sessionsv1.ToolLabel {
	def, known := index.def(name)
	if !known {
		return buildLabel(labelSpec{
			origin:   sessionsv1.ToolOrigin_TOOL_ORIGIN_UNSPECIFIED,
			app:      titled(safetext.CleanText(name)),
			name:     name,
			viewKind: toolsv1.ToolViewKind_TOOL_VIEW_KIND_UNSPECIFIED,
		})
	}
	preview := strs.Clip(safetext.CleanText(def.SubjectOf(arguments)), labelPreview)
	group := index.group(def)
	viewKind := tools.ViewKindProto(def.EffectiveViewKind())
	if def.MCP != "" {
		cleanMCP := safetext.CleanText(def.MCP)
		return buildLabel(labelSpec{
			origin:       sessionsv1.ToolOrigin_TOOL_ORIGIN_MCP,
			app:          titled(cleanMCP),
			action:       mcpAction(def, cleanMCP),
			icon:         cmp.Or(def.Icon, tools.IconServer),
			viewKind:     viewKind,
			viewHint:     def.View,
			group:        cmp.Or(group, cleanMCP),
			name:         name,
			preview:      preview,
			carriesTasks: def.Tasks,
			latestOnly:   def.EffectiveLatestOnly(),
		})
	}
	if def.Extension != "" {
		app := said.Copy("tool:"+def.Name+":title", def.Label())
		action := strs.Line(safetext.CleanText(def.Action))
		if action != "" {
			app = cmp.Or(group, titled(safetext.CleanText(def.Extension)))
		}
		return buildLabel(labelSpec{
			origin:       sessionsv1.ToolOrigin_TOOL_ORIGIN_EXTENSION,
			app:          app,
			action:       action,
			icon:         def.Icon,
			viewKind:     viewKind,
			viewHint:     def.View,
			group:        cmp.Or(group, safetext.CleanText(def.Extension)),
			name:         name,
			preview:      preview,
			carriesTasks: def.Tasks,
			latestOnly:   def.EffectiveLatestOnly(),
		})
	}
	return buildLabel(labelSpec{
		origin:       sessionsv1.ToolOrigin_TOOL_ORIGIN_BUILTIN,
		app:          said.Copy("tool:"+def.Name+":title", def.Label()),
		action:       strs.Line(safetext.CleanText(def.Action)),
		icon:         def.Icon,
		viewKind:     viewKind,
		viewHint:     def.View,
		group:        group,
		name:         name,
		preview:      preview,
		carriesTasks: def.Tasks,
		latestOnly:   def.EffectiveLatestOnly(),
	})
}

// mcpAction extracts a clean action title for an MCP tool without parsing the model-facing tool name.
func mcpAction(def tools.Def, cleanMCP string) string {
	if action := strs.Line(safetext.CleanText(def.Action)); action != "" {
		return action
	}
	title := strs.Line(safetext.CleanText(def.Title))
	if title == "" {
		return ""
	}
	if rest, ok := strings.CutPrefix(title, cleanMCP+" · "); ok {
		return strings.TrimSpace(rest)
	}
	if rest, ok := strings.CutPrefix(title, def.MCP+" · "); ok {
		return strings.TrimSpace(rest)
	}
	if strings.EqualFold(title, cleanMCP) {
		return ""
	}
	return title
}

// labelSpec carries fields used to construct a sanitized ToolLabel message.
type labelSpec struct {
	origin       sessionsv1.ToolOrigin
	app          string
	action       string
	icon         string
	viewKind     toolsv1.ToolViewKind
	viewHint     string
	group        string
	name         string
	preview      string
	carriesTasks bool
	latestOnly   bool
}

// buildLabel builds a ToolLabel, sanitizing its text fields and writing text as app followed by action when set.
func buildLabel(spec labelSpec) *sessionsv1.ToolLabel {
	app := safetext.CleanText(spec.app)
	action := safetext.CleanText(spec.action)
	text := app
	if action != "" {
		if text != "" {
			text = app + " · " + action
		} else {
			text = action
		}
	}
	return &sessionsv1.ToolLabel{
		App:          app,
		Action:       action,
		Text:         text,
		Name:         spec.name,
		Preview:      safetext.CleanText(spec.preview),
		Origin:       spec.origin,
		Icon:         tools.IconProto(spec.icon),
		Badge:        tools.IconBadge(spec.icon),
		ViewKind:     spec.viewKind,
		ViewHint:     spec.viewHint,
		Group:        safetext.CleanText(spec.group),
		CarriesTasks: spec.carriesTasks,
		LatestOnly:   spec.latestOnly,
	}
}

// spaced replaces the separators of an identifier with single spaces.
func spaced(identifier string) string {
	return strings.Join(strings.FieldsFunc(identifier, func(r rune) bool { return r == '_' || r == '-' || unicode.IsSpace(r) }), " ")
}

// titled turns an identifier such as "issue-tracker" into a title such as "Issue Tracker".
func titled(identifier string) string {
	words := strings.Fields(spaced(identifier))
	for i, word := range words {
		first := []rune(word)
		first[0] = unicode.ToUpper(first[0])
		words[i] = string(first)
	}
	if len(words) == 0 {
		return identifier
	}
	return strings.Join(words, " ")
}

// listed reads the string list under key from JSON arguments. A single string counts as a list of one.
func listed(arguments, key string) []string {
	var top map[string]json.RawMessage
	if json.Unmarshal([]byte(arguments), &top) != nil {
		return nil
	}
	var many []string
	if json.Unmarshal(top[key], &many) == nil {
		return many
	}
	var one string
	if json.Unmarshal(top[key], &one) == nil && one != "" {
		return []string{one}
	}
	return nil
}
