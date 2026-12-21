package slash

import (
	"context"
	"slices"
	"strings"

	slashv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/slash/v1"
)

// UiActionKind says what a UiAction asks a client for.
type UiActionKind int

const (
	UiActionUnspecified UiActionKind = iota
	// UiActionOpenView opens the view of a feature. The target is the name of the slash command that owns the view.
	UiActionOpenView
	// UiActionOpenArea opens a settings section. The target is the key of the section.
	UiActionOpenArea
	// UiActionOpenSetting opens one setting for editing. The target is the key of the setting.
	UiActionOpenSetting
	// UiActionClientAction is something only the client can do, such as redrawing its screen. The target is the name of the slash
	// command the client performs.
	UiActionClientAction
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
	default:
		return slashv1.UiActionKind_UI_ACTION_KIND_UNSPECIFIED
	}
}

// UiAction is what a command asks the caller's client to show or do. The text a command answers with is complete without it: a
// client that does not act on a UiAction shows the text and loses nothing but the richer presentation. The one exception is a
// client action, which has no text, and is offered only to a client that declared it performs that action (ActionFeature).
type UiAction struct {
	Kind UiActionKind
	// Target is the command name, section key or setting key the kind says it is.
	Target string
	// Argument is what the command was given for the target, such as the page of a view to open on.
	Argument string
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

// ClientAction builds a UiAction that has the client perform the command named target itself.
func ClientAction(target string) *UiAction {
	return &UiAction{Kind: UiActionClientAction, Target: target}
}

// ActionFeature returns the client feature a client declares to say it performs the client action target.
func ActionFeature(target string) string {
	return "action." + target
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

// Proto converts a to its protobuf message, or nil when a is nil or names no kind.
func (a *UiAction) Proto() *slashv1.UiAction {
	if a == nil || a.Kind == UiActionUnspecified {
		return nil
	}
	return &slashv1.UiAction{Kind: a.Kind.Proto(), Target: a.Target, Argument: a.Argument}
}

// Open records what the call asks the caller's client to show or do.
func (c *Call) Open(action *UiAction) {
	c.UiAction = action.Clone()
}

// Performs reports whether the caller's client declared that it performs the client action target.
func (c *Call) Performs(target string) bool {
	return c.Caller().Has(ActionFeature(target))
}

// acting returns the command with its UiAction made part of what it runs, so a listing never promises what a call does not ask for.
// A command with a Run of its own asks the client for the UiAction when it is called bare and its Run asked for nothing itself. A
// command with no Run does nothing but ask for the UiAction, with the argument it was called with when the UiAction names none, and
// answers with no text. When that UiAction is a client action the command also needs the client feature of that action, so a client
// that cannot perform it is never offered a command that would do nothing there.
func (c Command) acting() Command {
	action, run := c.UiAction.Clone(), c.Run
	if run != nil {
		c.Run = func(ctx context.Context, call *Call) (string, error) {
			said, err := run(ctx, call)
			if err == nil && call.UiAction == nil && strings.TrimSpace(call.Argument) == "" {
				call.Open(action)
			}
			return said, err
		}
		return c
	}
	if action.Kind == UiActionClientAction {
		if feature := ActionFeature(action.Target); !slices.Contains(c.Needs, feature) {
			c.Needs = append(slices.Clone(c.Needs), feature)
		}
	}
	c.Run = func(_ context.Context, call *Call) (string, error) {
		asked := action.Clone()
		if asked.Argument == "" {
			asked.Argument = call.Argument
		}
		call.Open(asked)
		return "", nil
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
