package slash

import (
	"context"
	"strings"

	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
)

// UiActionKind says what a UiAction asks a client for. Every kind is part of the answer of a command that runs on the server: the text
// that command answers with is complete without it.
type UiActionKind int

const (
	UiActionUnspecified UiActionKind = iota
	// UiActionOpenView asks the client to show its view of a set of the server's own data. The target is the name of the slash command
	// that owns that data, and the argument is what the command was given, which names the part of the data to show.
	UiActionOpenView
	// UiActionOpenArea asks the client to show a settings section. The target is the key of the section.
	UiActionOpenArea
	// UiActionOpenSetting asks the client to show one setting for editing. The target is the key of the setting.
	UiActionOpenSetting
	// UiActionClientAction asks the client to do work only it can do, on its own computer, with what the command answered. The target is
	// one of Actions, and a command asks it only of a client that declared the action's feature (ActionFeature).
	UiActionClientAction
	// UiActionOpenWidget asks the client to show a widget an extension serves. The target is the widget's key and Extension names its
	// extension.
	UiActionOpenWidget
)

// Proto converts k to its protobuf enum value.
func (k UiActionKind) Proto() slashv1.UiActionKind {
	switch k {
	case UiActionOpenView:
		return slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW
	case UiActionOpenArea:
		return slashv1.UiActionKind_UI_ACTION_KIND_OPEN_AREA
	case UiActionOpenSetting:
		return slashv1.UiActionKind_UI_ACTION_KIND_OPEN_SETTING
	case UiActionClientAction:
		return slashv1.UiActionKind_UI_ACTION_KIND_CLIENT_ACTION
	case UiActionOpenWidget:
		return slashv1.UiActionKind_UI_ACTION_KIND_OPEN_WIDGET
	default:
		return slashv1.UiActionKind_UI_ACTION_KIND_UNSPECIFIED
	}
}

// UiAction is what a command asks the caller's client to show or do. The text a command answers with is complete without it: a
// client that does not act on a UiAction shows the text and loses nothing but the richer presentation. A client action is asked only
// of a client that declared it performs that action (Call.Performs, ActionFeature).
type UiAction struct {
	Kind UiActionKind
	// Target is the command name, section key, setting key, client action name or widget key the kind says it is.
	Target string
	// Argument is what the command was given for the target, such as the part of a view to open on, or the link ActionOpen opens.
	Argument string
	// Extension is the extension that owns the widget a UiActionOpenWidget opens, and empty for every other kind.
	Extension string
}

// OpenView builds a UiAction that opens the view the command named target owns.
func OpenView(target string) *UiAction {
	return &UiAction{Kind: UiActionOpenView, Target: target}
}

// OpenArea builds a UiAction that opens the settings section with the key target.
func OpenArea(target string) *UiAction {
	return &UiAction{Kind: UiActionOpenArea, Target: target}
}

// OpenSetting builds a UiAction that opens the setting with the key target.
func OpenSetting(target string) *UiAction {
	return &UiAction{Kind: UiActionOpenSetting, Target: target}
}

// ClientAction builds a UiAction that has the client perform the action named target, one of Actions, with what the command answered.
func ClientAction(target string) *UiAction {
	return &UiAction{Kind: UiActionClientAction, Target: target}
}

// OpenWidget builds a UiAction that opens the widget key of extension.
func OpenWidget(extension, key string) *UiAction {
	return &UiAction{Kind: UiActionOpenWidget, Target: key, Extension: extension}
}

// The client actions: work a command that runs on the server hands to the caller's client, because only the client can do it on its
// own computer.
const (
	// ActionOpen opens the link the argument holds in a browser on the client's computer, such as the page that signs the person in to a
	// service. The client sends nothing back: the sign-in, or whatever the page does, reaches the server on its own way. The answer's
	// text holds the link too, for a client that does not open it.
	ActionOpen = "open"
)

// Actions returns every client action a command may ask for, which is every target of a UiActionClientAction.
func Actions() []string {
	return []string{ActionOpen}
}

// ActionFeature returns the client feature a client declares to say it performs the client action target.
func ActionFeature(target string) string {
	return "action." + target
}

// ActionFeatures returns the client feature of every client action, which the server offers so a client knows what it may be asked.
func ActionFeatures() []string {
	var out []string
	for _, action := range Actions() {
		out = append(out, ActionFeature(action))
	}
	return out
}

// Clone returns a copy of a, or nil when a is nil.
func (a *UiAction) Clone() *UiAction {
	if a == nil {
		return nil
	}
	copied := *a
	return &copied
}

// WithArgument returns a copy of a with Argument set, or nil when a is nil.
func (a *UiAction) WithArgument(argument string) *UiAction {
	copied := a.Clone()
	if copied == nil {
		return nil
	}
	copied.Argument = argument
	return copied
}

// For returns a as caller is told of it: nil for a client action a named client did not declare it performs, which its command would
// not ask of it. A caller that names no client is told every action, the way it is told about every command.
func (a *UiAction) For(caller Caller) *UiAction {
	if a == nil || a.Kind == UiActionClientAction && !caller.Client.Unnamed() && !caller.Performs(a.Target) {
		return nil
	}
	return a
}

// Proto converts a to its protobuf message, or nil when a is nil or names no kind.
func (a *UiAction) Proto() *slashv1.UiAction {
	if a == nil || a.Kind == UiActionUnspecified {
		return nil
	}
	return &slashv1.UiAction{Kind: a.Kind.Proto(), Target: a.Target, Argument: a.Argument, Extension: a.Extension}
}

// Open records what the call asks the caller's client to show or do.
func (c *Call) Open(action *UiAction) {
	c.UiAction = action.Clone()
}

// Performs reports whether the caller's client declared that it performs the client action target.
func (c *Call) Performs(target string) bool {
	return c.Caller().Has(ActionFeature(target))
}

// OpenLink asks the caller's client to open link in a browser on its own computer (ActionOpen), when the client performs that action,
// and reports whether it asked. here says the link works only in a browser on the server's computer, such as a sign-in page that
// returns to a loopback address of the server, so only a client on that computer is asked. The command's text names the link either
// way.
func (c *Call) OpenLink(ctx context.Context, link string, here bool) bool {
	if strings.TrimSpace(link) == "" || !c.Performs(ActionOpen) || here && !c.From(ctx).Link.Here {
		return false
	}
	c.Open(ClientAction(ActionOpen).WithArgument(link))
	return true
}

// acting returns the command with its UiAction made part of what it runs, so a listing never promises what a call does not ask for:
// a bare call whose Run asked for nothing itself asks the client for the UiAction, and for a client action only a client that performs
// it.
func (c Command) acting() Command {
	action, run := c.UiAction.Clone(), c.Run
	c.Run = func(ctx context.Context, call *Call) (string, error) {
		said, err := run(ctx, call)
		if err == nil && call.UiAction == nil && strings.TrimSpace(call.Argument) == "" &&
			(action.Kind != UiActionClientAction || call.Performs(action.Target)) {
			call.Open(action)
		}
		return said, err
	}
	return c
}

// View returns the command that opens the view the feature named name owns. Bare, it asks the client for the view. With an argument
// it asks for the view on what the argument names. Either way it answers with what said returns, which is the feature's own account of
// what the view shows, so a client without the view still gets the facts. A view belongs to icebath's own clients and runs with a
// profile and a folder alone.
func View(name, usage, help string, said func(ctx context.Context, call *Call) (string, error)) Command {
	return Command{
		Name:        name,
		Usage:       usage,
		Help:        help,
		LocalOnly:   true,
		Sessionless: true,
		ReadOnly:    true,
		UiAction:    OpenView(name),
		Run: func(ctx context.Context, call *Call) (string, error) {
			call.Open(OpenView(name).WithArgument(strings.TrimSpace(call.Argument)))
			return said(ctx, call)
		},
	}
}
