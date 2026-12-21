package tools

import (
	toolsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1"
)

// ViewKind identifies a shared call renderer category for a tool call and its output.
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
	// Tools are toggled on the Tools screen.
	ManageInline GroupManagement = iota
	// Tools are managed where the group's Link leads.
	ManageExternal
)

// GroupLink names where a tool group is managed: a settings section, and within it the one resource the group stands for. A frontend
// opens the page it shows that section on, and one with no such page shows Guidance and offers SlashCommand.
type GroupLink struct {
	// Settings section key whose page manages the group.
	ConfigSection string
	// The one resource on that page the group stands for, such as a server name, or empty for the whole page.
	ResourceID string
	// Short label for the link, defaulting to the section title.
	Label string
	// Sentence that tells where the group is managed, for a frontend that cannot open the page.
	Guidance string
	// Slash command, without the leading slash, that opens the page from chat.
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

// IconSign returns the emoji fallback for icon, defaulting to a gear icon.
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

// EffectiveLatestOnly reports whether clients should render only the latest call result in a reply.
func (d Def) EffectiveLatestOnly() bool {
	return d.LatestOnly || d.Tasks
}

// ProtoDisplay builds the wire ToolDisplay metadata for d.
func (d Def) ProtoDisplay() *toolsv1.ToolDisplay {
	return &toolsv1.ToolDisplay{
		Icon:         IconProto(d.Icon),
		Emoji:        IconSign(d.Icon),
		Badge:        IconBadge(d.Icon),
		ViewKind:     ViewKindProto(d.EffectiveViewKind()),
		ViewHint:     d.View,
		SubjectArg:   d.Subject,
		LineArg:      d.Line,
		LatestOnly:   d.EffectiveLatestOnly(),
		CarriesTasks: d.Tasks,
	}
}
