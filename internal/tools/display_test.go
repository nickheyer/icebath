package tools

import (
	"testing"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
)

// TestIconMappingsCoverEveryIcon verifies that each Icon constant has its own wire ToolIcon, ASCII badge, and the emoji the server's
// own chat app and API stream output use, that the wire enum defines no icon without a constant, and that an unset or unknown icon
// falls back to the gear and "tool".
func TestIconMappingsCoverEveryIcon(t *testing.T) {
	t.Parallel()
	icons := []string{
		IconRead, IconWrite, IconEdit, IconFind, IconSearch, IconShell, IconOutput,
		IconKill, IconFetch, IconAgent, IconRecord, IconPlan, IconServer, IconAsk,
	}
	seen := map[toolsv1.ToolIcon]string{}
	signs := map[string]string{}
	for _, icon := range icons {
		wire := IconProto(icon)
		if wire == toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED {
			t.Errorf("IconProto(%q) = UNSPECIFIED, want typed ToolIcon", icon)
		}
		if prev, dup := seen[wire]; dup {
			t.Errorf("IconProto(%q) collided with %q on %v", icon, prev, wire)
		}
		seen[wire] = icon
		sign := IconSign(icon)
		if sign == "" || sign == "⚙️" {
			t.Errorf("IconSign(%q) = %q, want distinct non-fallback emoji", icon, sign)
		}
		if prev, dup := signs[sign]; dup {
			t.Errorf("IconSign(%q) = %q, the emoji of %q", icon, sign, prev)
		}
		signs[sign] = icon
		if defSign := (Def{Icon: icon}).Sign(); defSign != sign {
			t.Errorf("Def{Icon:%q}.Sign() = %q, want %q", icon, defSign, sign)
		}
		badge := IconBadge(icon)
		if badge != icon {
			t.Errorf("IconBadge(%q) = %q, want %q", icon, badge, icon)
		}
		for i := range len(badge) {
			if badge[i] >= 128 {
				t.Errorf("IconBadge(%q) = %q contains non-ASCII byte 0x%x", icon, badge, badge[i])
			}
		}
	}
	if len(seen) != len(toolsv1.ToolIcon_name)-1 {
		t.Errorf("covered %d icons, proto defines %d non-unspecified ToolIcon values", len(seen), len(toolsv1.ToolIcon_name)-1)
	}
	for _, unknown := range []string{"", "unknown_icon", "READ"} {
		if got := IconProto(unknown); got != toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED {
			t.Errorf("IconProto(%q) = %v, want UNSPECIFIED", unknown, got)
		}
		if got := IconSign(unknown); got != "⚙️" {
			t.Errorf("IconSign(%q) = %q, want gear fallback", unknown, got)
		}
		if got := (Def{Icon: unknown}).Sign(); got != "⚙️" {
			t.Errorf("Def{Icon:%q}.Sign() = %q, want gear fallback", unknown, got)
		}
		if got := IconBadge(unknown); got != "tool" {
			t.Errorf("IconBadge(%q) = %q, want tool", unknown, got)
		}
	}
}

// TestViewKindMappingsCoverEveryKind verifies that each ViewKind has its own wire ToolViewKind and that the wire enum defines no kind
// without one.
func TestViewKindMappingsCoverEveryKind(t *testing.T) {
	t.Parallel()
	kinds := []ViewKind{
		ViewUnspecified, ViewDiff, ViewTerminal, ViewContentBlocks, ViewMediaImage, ViewMediaVideo,
		ViewTaskList, ViewSearchResults, ViewConnections, ViewDelegation, ViewClarify, ViewFileRead,
	}
	seen := map[toolsv1.ToolViewKind]ViewKind{}
	for _, kind := range kinds {
		wire := ViewKindProto(kind)
		if (kind == ViewUnspecified) != (wire == toolsv1.ToolViewKind_TOOL_VIEW_KIND_UNSPECIFIED) {
			t.Errorf("ViewKindProto(%d) = %v", kind, wire)
		}
		if prev, dup := seen[wire]; dup {
			t.Errorf("ViewKindProto(%d) collided with %d on %v", kind, prev, wire)
		}
		seen[wire] = kind
	}
	if len(seen) != len(toolsv1.ToolViewKind_name) {
		t.Errorf("covered %d view kinds, proto defines %d ToolViewKind values", len(seen), len(toolsv1.ToolViewKind_name))
	}
	if got := ViewKindProto(ViewKind(999)); got != toolsv1.ToolViewKind_TOOL_VIEW_KIND_UNSPECIFIED {
		t.Errorf("ViewKindProto(999) = %v, want UNSPECIFIED", got)
	}
}

// TestGroupManagementAndLinkCopies verifies the wire value of each GroupManagement and that a cloned GroupLink shares nothing with
// the link it was made from.
func TestGroupManagementAndLinkCopies(t *testing.T) {
	t.Parallel()
	if got := GroupManagementProto(ManageInline); got != toolsv1.GroupManagement_GROUP_MANAGEMENT_INLINE {
		t.Errorf("GroupManagementProto(ManageInline) = %v, want INLINE", got)
	}
	if got := GroupManagementProto(ManageExternal); got != toolsv1.GroupManagement_GROUP_MANAGEMENT_EXTERNAL {
		t.Errorf("GroupManagementProto(ManageExternal) = %v, want EXTERNAL", got)
	}
	var none *GroupLink
	if none.Clone() != nil {
		t.Fatal("Clone of a nil GroupLink must be nil")
	}
	link := &GroupLink{ConfigSection: "tools.sample", ResourceID: "sample-a", Label: "Manage sample-a"}
	cloned := link.Clone()
	cloned.Label = "Changed"
	if link.Label != "Manage sample-a" {
		t.Fatal("changing a cloned GroupLink changed the original")
	}
}

// TestDefEffectiveDisplayAndProtoDisplay verifies EffectiveViewKind, EffectiveLatestOnly, and ProtoDisplay defaults and overrides.
func TestDefEffectiveDisplayAndProtoDisplay(t *testing.T) {
	t.Parallel()
	blank := (Def{}).ProtoDisplay()
	if blank.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED || blank.GetBadge() != "tool" ||
		blank.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_UNSPECIFIED || blank.GetViewHint() != "" ||
		blank.GetSubjectArg() != "" || blank.GetLineArg() != "" || blank.GetLatestOnly() || blank.GetCarriesTasks() {
		t.Fatalf("blank ProtoDisplay() = %+v", blank)
	}
	tasks := Def{Name: "todo", Icon: IconPlan, Tasks: true}
	if tasks.EffectiveViewKind() != ViewTaskList || !tasks.EffectiveLatestOnly() {
		t.Fatalf("Tasks def effective display = (%d, %t), want (ViewTaskList, true)", tasks.EffectiveViewKind(), tasks.EffectiveLatestOnly())
	}
	tasksDisplay := tasks.ProtoDisplay()
	if tasksDisplay.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_PLAN || tasksDisplay.GetBadge() != "plan" ||
		tasksDisplay.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_TASK_LIST || !tasksDisplay.GetLatestOnly() || !tasksDisplay.GetCarriesTasks() {
		t.Fatalf("tasks ProtoDisplay() = %+v", tasksDisplay)
	}
	explicitTasks := Def{Name: "custom_tasks", Tasks: true, ViewKind: ViewContentBlocks}
	if explicitTasks.EffectiveViewKind() != ViewContentBlocks || !explicitTasks.EffectiveLatestOnly() {
		t.Fatalf("explicit ViewKind on Tasks def = (%d, %t), want (ViewContentBlocks, true)",
			explicitTasks.EffectiveViewKind(), explicitTasks.EffectiveLatestOnly())
	}
	latestOnly := Def{Name: "status_check", LatestOnly: true}
	if latestOnly.EffectiveViewKind() != ViewUnspecified || !latestOnly.EffectiveLatestOnly() {
		t.Fatalf("LatestOnly def = (%d, %t), want (ViewUnspecified, true)", latestOnly.EffectiveViewKind(), latestOnly.EffectiveLatestOnly())
	}
	if latestOnly.ProtoDisplay().GetCarriesTasks() || !latestOnly.ProtoDisplay().GetLatestOnly() {
		t.Fatalf("LatestOnly ProtoDisplay() = %+v", latestOnly.ProtoDisplay())
	}
	full := Def{
		Name: "patch", Icon: IconEdit, ViewKind: ViewDiff, View: "custom_diff", Subject: "path", Line: "offset",
		Action: "Patch file", Interactive: false, ReplacesFile: false, WritesFiles: true,
	}
	got := full.ProtoDisplay()
	if got.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_EDIT || got.GetBadge() != "edit" ||
		got.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_DIFF || got.GetViewHint() != "custom_diff" ||
		got.GetSubjectArg() != "path" || got.GetLineArg() != "offset" || got.GetLatestOnly() || got.GetCarriesTasks() {
		t.Fatalf("full ProtoDisplay() = %+v", got)
	}
}

// TestBridgeToolsDisplayMetadata verifies canonical ViewKind and display metadata on tool_search, tool_describe, and tool_call,
// and confirms Shown preserves attached ToolLabels when unwrapping a single-entry tool_call.
func TestBridgeToolsDisplayMetadata(t *testing.T) {
	t.Parallel()
	r := &Registry{}
	defs := map[string]Def{}
	for _, def := range (bridging{host: r}).Tools() {
		defs[def.Name] = def
	}
	search := defs[SearchTool]
	if search.Icon != IconSearch || search.ViewKind != ViewSearchResults || search.Sign() != "🔍" {
		t.Fatalf("tool_search display = icon:%q view:%d sign:%q", search.Icon, search.ViewKind, search.Sign())
	}
	if d := search.ProtoDisplay(); d.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_SEARCH || d.GetBadge() != "search" ||
		d.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_SEARCH_RESULTS {
		t.Fatalf("tool_search ProtoDisplay() = %+v", d)
	}
	describe := defs[DescribeTool]
	if describe.Icon != IconRead || describe.ViewKind != ViewFileRead || describe.Sign() != "📖" {
		t.Fatalf("tool_describe display = icon:%q view:%d sign:%q", describe.Icon, describe.ViewKind, describe.Sign())
	}
	if d := describe.ProtoDisplay(); d.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_READ || d.GetBadge() != "read" ||
		d.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_FILE_READ {
		t.Fatalf("tool_describe ProtoDisplay() = %+v", d)
	}
	callDef := defs[CallTool]
	if callDef.Icon != "" || callDef.ViewKind != ViewUnspecified || callDef.Sign() != "⚙️" || callDef.ProtoDisplay().GetBadge() != "tool" {
		t.Fatalf("tool_call display = icon:%q view:%d sign:%q badge:%q", callDef.Icon, callDef.ViewKind, callDef.Sign(), callDef.ProtoDisplay().GetBadge())
	}
	label := &sessionsv1.ToolLabel{Text: "Read file", Name: "read_file"}
	wrapped := &sessionsv1.ToolCall{
		Id:        "call_1",
		Uid:       "uid_1",
		Name:      CallTool,
		Arguments: `{"calls":[{"name":"read_file","arguments":{"path":"notes.txt"}}]}`,
		Labels:    []*sessionsv1.ToolLabel{label},
	}
	unwrapped := Shown(wrapped)
	if unwrapped.GetName() != "read_file" || len(unwrapped.GetLabels()) != 1 || unwrapped.GetLabels()[0] != label {
		t.Fatalf("Shown() = name:%q labels:%v, want read_file with preserved label", unwrapped.GetName(), unwrapped.GetLabels())
	}
}

// TestProtoDisplayCarriesTheResultSchema verifies that a tool's declared result schema reaches clients in ToolDisplay.returns, with Go
// slices in it read as JSON arrays, and that a tool without one sends none.
func TestProtoDisplayCarriesTheResultSchema(t *testing.T) {
	t.Parallel()
	if (Def{}).ProtoDisplay().GetReturns() != nil {
		t.Error("a tool without a result schema sends one")
	}
	def := Def{Returns: map[string]any{"type": "object", "required": []string{"result"},
		"properties": map[string]any{"result": map[string]any{"type": "string"}}}}
	returns := def.ProtoDisplay().GetReturns().AsMap()
	if required, _ := returns["required"].([]any); returns["type"] != "object" || len(required) != 1 {
		t.Errorf("returns = %v", returns)
	}
}

// recording describes one recorded step and offers nothing.
type recording struct{}

func (recording) Tools() []Def    { return nil }
func (recording) Recorded() []Def { return []Def{{Name: "step_a", Title: "Step A"}} }

// TestRecordedToolsAreDescribedButNeverOffered verifies that Def finds a recorded definition through a nested registry and Recorded lists
// it, while Tools, and so every offered and listed set, leaves it out.
func TestRecordedToolsAreDescribedButNeverOffered(t *testing.T) {
	t.Parallel()
	registry, nested := &Registry{}, &Registry{}
	registry.Register(nested)
	nested.Register(recording{})
	if def, ok := registry.Def("step_a"); !ok || def.Title != "Step A" {
		t.Fatalf("Def(step_a) = %+v, %v, want the recorded definition", def, ok)
	}
	if len(registry.Tools()) != 0 || len(registry.Recorded()) != 1 {
		t.Errorf("Tools() = %d, Recorded() = %d, want 0 and 1", len(registry.Tools()), len(registry.Recorded()))
	}
}
