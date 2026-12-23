package tools

import (
	"encoding/json"

	"google.golang.org/protobuf/types/known/structpb"

	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
)

// ViewKind is the kind of result a tool call returns.
type ViewKind int

const (
	ViewUnspecified ViewKind = iota
	ViewDiff
	ViewTerminal
	ViewContentBlocks
	ViewMediaImage
	ViewMediaVideo
	ViewTaskList
	ViewSearchResults
	ViewConnections
	ViewDelegation
	ViewClarify
	ViewFileRead
)

// GroupManagement says where the tools of a group are turned on and off.
type GroupManagement int

const (
	// Tools are toggled one by one through ToolService.Turn and /tools.
	ManageInline GroupManagement = iota
	// Tools are managed where the group's Link leads.
	ManageExternal
)

// GroupLink names where a tool group is managed: a settings section, and within it the one resource the group stands for. A client
// shows that section as it shows any settings section, and a client that shows no settings shows Guidance and offers SlashCommand.
type GroupLink struct {
	// Settings section key that manages the group.
	ConfigSection string
	// The one resource in that section the group stands for, such as a server name, or empty for the whole section.
	ResourceID string
	// Short label for the link, defaulting to the section title.
	Label string
	// Sentence that tells where the group is managed, for a client that shows no settings.
	Guidance string
	// Slash command, without the leading slash, that manages the group from chat.
	SlashCommand string
}

// Clone returns a copy of l, or nil when l is nil.
func (l *GroupLink) Clone() *GroupLink {
	if l == nil {
		return nil
	}
	copied := *l
	return &copied
}

// IconProto maps an Icon constant to its wire ToolIcon enum value, returning TOOL_ICON_UNSPECIFIED for empty or unknown values.
func IconProto(icon string) toolsv1.ToolIcon {
	switch icon {
	case IconRead:
		return toolsv1.ToolIcon_TOOL_ICON_READ
	case IconWrite:
		return toolsv1.ToolIcon_TOOL_ICON_WRITE
	case IconEdit:
		return toolsv1.ToolIcon_TOOL_ICON_EDIT
	case IconFind:
		return toolsv1.ToolIcon_TOOL_ICON_FIND
	case IconSearch:
		return toolsv1.ToolIcon_TOOL_ICON_SEARCH
	case IconShell:
		return toolsv1.ToolIcon_TOOL_ICON_SHELL
	case IconOutput:
		return toolsv1.ToolIcon_TOOL_ICON_OUTPUT
	case IconKill:
		return toolsv1.ToolIcon_TOOL_ICON_KILL
	case IconFetch:
		return toolsv1.ToolIcon_TOOL_ICON_FETCH
	case IconAgent:
		return toolsv1.ToolIcon_TOOL_ICON_AGENT
	case IconRecord:
		return toolsv1.ToolIcon_TOOL_ICON_RECORD
	case IconPlan:
		return toolsv1.ToolIcon_TOOL_ICON_PLAN
	case IconServer:
		return toolsv1.ToolIcon_TOOL_ICON_SERVER
	case IconAsk:
		return toolsv1.ToolIcon_TOOL_ICON_ASK
	default:
		return toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED
	}
}

// IconSign returns the emoji the server puts before a call of icon in its own chat app and API stream output, a gear for an icon that
// is unset or unknown.
func IconSign(icon string) string {
	switch icon {
	case IconRead:
		return "📖"
	case IconWrite:
		return "📝"
	case IconEdit:
		return "✏️"
	case IconFind:
		return "🔎"
	case IconSearch:
		return "🔍"
	case IconShell:
		return "💻"
	case IconOutput:
		return "📄"
	case IconKill:
		return "🛑"
	case IconFetch:
		return "🌐"
	case IconAgent:
		return "🤖"
	case IconRecord:
		return "💾"
	case IconPlan:
		return "📋"
	case IconServer:
		return "🔌"
	case IconAsk:
		return "❓"
	default:
		return "⚙️"
	}
}

// IconBadge returns the ASCII token for icon, which is the icon's own name, or "tool" for an icon that is unset or unknown.
func IconBadge(icon string) string {
	if IconProto(icon) == toolsv1.ToolIcon_TOOL_ICON_UNSPECIFIED {
		return "tool"
	}
	return icon
}

// ViewKindProto maps a ViewKind value to its wire ToolViewKind enum value.
func ViewKindProto(k ViewKind) toolsv1.ToolViewKind {
	switch k {
	case ViewDiff:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_DIFF
	case ViewTerminal:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_TERMINAL
	case ViewContentBlocks:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_CONTENT_BLOCKS
	case ViewMediaImage:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_MEDIA_IMAGE
	case ViewMediaVideo:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_MEDIA_VIDEO
	case ViewTaskList:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_TASK_LIST
	case ViewSearchResults:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_SEARCH_RESULTS
	case ViewConnections:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_CONNECTIONS
	case ViewDelegation:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_DELEGATION
	case ViewClarify:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_CLARIFY
	case ViewFileRead:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_FILE_READ
	default:
		return toolsv1.ToolViewKind_TOOL_VIEW_KIND_UNSPECIFIED
	}
}

// GroupManagementProto maps a GroupManagement value to its wire GroupManagement enum value.
func GroupManagementProto(m GroupManagement) toolsv1.GroupManagement {
	if m == ManageExternal {
		return toolsv1.GroupManagement_GROUP_MANAGEMENT_EXTERNAL
	}
	return toolsv1.GroupManagement_GROUP_MANAGEMENT_INLINE
}

// EffectiveViewKind returns d.ViewKind, defaulting to ViewTaskList when d.Tasks is true.
func (d Def) EffectiveViewKind() ViewKind {
	if d.ViewKind != ViewUnspecified {
		return d.ViewKind
	}
	if d.Tasks {
		return ViewTaskList
	}
	return ViewUnspecified
}

// EffectiveLatestOnly reports whether each call's result replaces the one before it in a reply, so only the latest one is current.
func (d Def) EffectiveLatestOnly() bool {
	return d.LatestOnly || d.Tasks
}

// ProtoDisplay builds the wire ToolDisplay of d: what its calls do, what kind of result they return, which arguments name their
// target, and the shape of a successful result when the tool declares one.
func (d Def) ProtoDisplay() *toolsv1.ToolDisplay {
	display := &toolsv1.ToolDisplay{
		Icon:         IconProto(d.Icon),
		Badge:        IconBadge(d.Icon),
		ViewKind:     ViewKindProto(d.EffectiveViewKind()),
		ViewHint:     d.View,
		SubjectArg:   d.Subject,
		LineArg:      d.Line,
		LatestOnly:   d.EffectiveLatestOnly(),
		CarriesTasks: d.Tasks,
	}
	if d.Returns != nil {
		// A schema built with Go slices such as []string goes through JSON, which structpb reads where it would refuse the slice itself.
		if encoded, err := json.Marshal(d.Returns); err == nil {
			returns := &structpb.Struct{}
			if returns.UnmarshalJSON(encoded) == nil {
				display.Returns = returns
			}
		}
	}
	return display
}
