package extensionsdk

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

func named(noun, what, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		article := "a"
		if strings.ContainsAny(strings.ToLower(noun[:1]), "aeiou") {
			article = "an"
		}
		return "", fmt.Errorf("%s %s requires %s", article, noun, what)
	}
	return name, nil
}

func variables(names []string) []string {
	var out []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// Kind registers an arbitrary protocol capability type not covered by a typed SDK struct.
type Kind struct {
	Noun  string
	Key   string
	Spec  proto.Message
	Serve func(ctx context.Context, request proto.Message) (proto.Message, error)
}

func (k Kind) bind() (*binding, error) {
	noun := cmp.Or(strings.TrimSpace(k.Noun), "registration")
	key, err := named(noun, "a key", k.Key)
	if err != nil {
		return nil, err
	}
	if k.Spec == nil || !k.Spec.ProtoReflect().IsValid() {
		return nil, fmt.Errorf("%s %s is missing a spec", noun, key)
	}
	serve := k.Serve
	if serve == nil {
		serve = func(_ context.Context, request proto.Message) (proto.Message, error) {
			return nil, unserved(noun, key, request)
		}
	}
	return &binding{noun: noun, key: key, spec: k.Spec, serve: serve}, nil
}

// Tool registers a callable model tool.
type Tool struct {
	Name        string
	Toolset     string
	Title       string
	About       string
	Description string
	Parameters  map[string]any
	Needs       []string
	// ReadOnly marks tools with no side effects so retries or cancellations are safe.
	ReadOnly bool
	// Untrusted marks tool output as untrusted external data.
	Untrusted bool
	// RunsCode hides the tool when terminal code execution is unavailable in the session.
	RunsCode bool
	Timeout  time.Duration
	Check    func(ctx context.Context) bool
	Handler  func(ctx context.Context, call ToolCall) (string, error)
}

// ToolCall provides arguments and session context for a tool invocation.
type ToolCall struct {
	Args      map[string]any
	CallID    string
	SessionID string
	Cwd       string
	use       *[]string
}

// Decode unmarshals tool arguments into a Go struct or map using JSON tags.
func (c ToolCall) Decode(into any) error {
	data, err := json.Marshal(c.Args)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, into)
}

// Limits attaches data-use constraints (such as no_training or zero_retention) to the tool result.
func (c ToolCall) Limits(uses ...string) {
	if c.use != nil {
		*c.use = append(*c.use, uses...)
	}
}

func (t Tool) bind() (*binding, error) {
	name, err := named("tool", "a name", t.Name)
	if err != nil {
		return nil, err
	}
	if t.Handler == nil {
		return nil, fmt.Errorf("tool %s is missing a handler", name)
	}
	parameters, err := structOf(t.Parameters)
	if err != nil {
		return nil, fmt.Errorf("tool %s parameters must be a JSON object: %w", name, err)
	}
	spec := &protocolv1.Tool{Name: name, Toolset: t.Toolset, Title: t.Title, About: t.About, Description: t.Description, Parameters: parameters,
		Needs: variables(t.Needs), Check: t.Check != nil, ReadOnly: t.ReadOnly, Untrusted: t.Untrusted, RunsCode: t.RunsCode}
	if t.Timeout > 0 {
		spec.Timeout = durationpb.New(t.Timeout)
	}
	return &binding{noun: "tool", key: name, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		switch asked := request.(type) {
		case *protocolv1.ToolRun:
			var use []string
			text, err := t.Handler(ctx, ToolCall{Args: asked.GetArgs().AsMap(), CallID: asked.GetCall(), SessionID: asked.GetSession(),
				Cwd: asked.GetCwd(), use: &use})
			return &protocolv1.ToolResult{Text: text, DataUse: use}, err
		case *protocolv1.ToolCheck:
			return &protocolv1.Ready{Ok: t.Check == nil || t.Check(ctx)}, nil
		}
		return nil, unserved("tool", name, request)
	}}, nil
}

// Hook registers a lifecycle callback at a named hook point (such as pre_tool_call).
type Hook struct {
	Point string
	// Hold buffers streaming output on transform_llm_output until the hook finishes.
	Hold    bool
	Handler HookFunc
}

// HookFunc handles a lifecycle event, returning nil to take no action.
type HookFunc func(ctx context.Context, event Event) (*HookResult, error)

// Event contains payload data for a fired hook point.
type Event struct {
	Point     string
	SessionID string
	Payload   map[string]any
}

// Action specifies the directive returned by a hook.
type Action string

const (
	Block    Action = "block"
	Modify   Action = "modify"
	Approve  Action = "approve"
	Continue Action = "continue"
)

// HookResult specifies how a hook modifies, blocks, or approves an event.
type HookResult struct {
	Action  Action
	Message string
	Args    map[string]any
	Rule    string
	Context string
	Replace *string
	Set     map[string]string
}

func (h Hook) bind() (*binding, error) {
	point, err := named("hook", "a point", h.Point)
	if err != nil {
		return nil, err
	}
	if h.Handler == nil {
		return nil, fmt.Errorf("hook %s is missing a handler", point)
	}
	spec := &protocolv1.Hook{Point: point, Hold: h.Hold}
	return &binding{noun: "hook on", key: point, numbered: true, spec: spec,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			asked, ok := request.(*protocolv1.HookRun)
			if !ok {
				return nil, unserved("hook on", point, request)
			}
			result, err := h.Handler(ctx, Event{Point: asked.GetPoint(), SessionID: asked.GetSession(), Payload: asked.GetEvent().AsMap()})
			if err != nil || result == nil {
				return &protocolv1.HookResult{}, err
			}
			args, err := structOf(result.Args)
			if err != nil {
				return nil, fmt.Errorf("hook %s returned args that are not a JSON object: %w", point, err)
			}
			return &protocolv1.HookResult{Action: string(result.Action), Message: result.Message, Args: args, Rule: result.Rule,
				Context: result.Context, Replace: result.Replace, Set: result.Set}, nil
		}}, nil
}

// Command registers a session slash command.
type Command struct {
	Name    string
	Aliases []string
	Usage   string
	Help    string
	Handler func(ctx context.Context, call CommandCall) (string, error)
}

// CommandCall provides the argument and session context for a slash command.
type CommandCall struct {
	Argument  string
	SessionID string
	Cwd       string
}

func slashless(name string) string {
	return strings.TrimPrefix(strings.TrimSpace(name), "/")
}

func (c Command) bind() (*binding, error) {
	name, err := named("command", "a name", slashless(c.Name))
	if err != nil {
		return nil, err
	}
	if c.Handler == nil {
		return nil, fmt.Errorf("command /%s is missing a handler", name)
	}
	var aliases []string
	for _, alias := range c.Aliases {
		if alias = slashless(alias); alias != "" {
			aliases = append(aliases, alias)
		}
	}
	spec := &protocolv1.Command{Name: name, Aliases: aliases, Usage: c.Usage, Help: c.Help}
	return &binding{noun: "command", key: name, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		asked, ok := request.(*protocolv1.CommandRun)
		if !ok {
			return nil, unserved("command", name, request)
		}
		text, err := c.Handler(ctx, CommandCall{Argument: asked.GetArgument(), SessionID: asked.GetSession(), Cwd: asked.GetCwd()})
		return &protocolv1.Text{Text: text}, err
	}}, nil
}

// Tier selects the caching stability tier for a system prompt section.
type Tier = protocolv1.Tier

const (
	// TierStable is invariant across all turns and sessions.
	TierStable = protocolv1.Tier_TIER_STABLE
	// TierProject depends on the session's working directory.
	TierProject = protocolv1.Tier_TIER_PROJECT
	// TierKept stores persistent cross-session agent notes.
	TierKept = protocolv1.Tier_TIER_KEPT
	// TierTurn is rebuilt per turn.
	TierTurn = protocolv1.Tier_TIER_TURN
)

// Section registers a system prompt section.
type Section struct {
	ID       string
	Tier     Tier
	Text     string
	Build    func(ctx context.Context, turn Turn) (string, error)
	MaxChars int
}

// Turn describes the active turn when building a dynamic prompt section.
type Turn struct {
	SessionID string
	Cwd       string
	Provider  string
	Model     string
	Platform  string
}

func (s Section) bind() (*binding, error) {
	id, err := named("prompt section", "an id", s.ID)
	if err != nil {
		return nil, err
	}
	tier := s.Tier
	if tier == protocolv1.Tier_TIER_UNSPECIFIED {
		tier = TierTurn
	}
	if _, ok := protocolv1.Tier_name[int32(tier)]; !ok {
		return nil, fmt.Errorf("prompt section %s specifies an unknown tier", id)
	}
	if s.Build == nil && strings.TrimSpace(s.Text) == "" {
		return nil, fmt.Errorf("prompt section %s requires either static text or a Build function", id)
	}
	spec := &protocolv1.Section{Id: id, Tier: tier, MaxChars: count(s.MaxChars)}
	if s.Build == nil {
		spec.Text = s.Text
	}
	return &binding{noun: "prompt section", key: id, spec: spec, serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
		asked, ok := request.(*protocolv1.SectionBuild)
		if !ok {
			return nil, unserved("prompt section", id, request)
		}
		if s.Build == nil {
			return &protocolv1.Text{Text: s.Text}, nil
		}
		text, err := s.Build(ctx, Turn{SessionID: asked.GetSession(), Cwd: asked.GetCwd(), Provider: asked.GetProvider(), Model: asked.GetModel(),
			Platform: asked.GetPlatform()})
		return &protocolv1.Text{Text: text}, err
	}}, nil
}

// Skills registers a directory of skill folders (each containing a SKILL.md) inside the extension directory.
type Skills struct {
	Dir string
}

func (s Skills) bind() (*binding, error) {
	given := strings.TrimSpace(s.Dir)
	dir := path.Clean(filepath.ToSlash(given))
	if dir == "." || dir == ".." || strings.HasPrefix(dir, "../") || path.IsAbs(dir) || filepath.IsAbs(given) ||
		filepath.VolumeName(given) != "" {
		return nil, fmt.Errorf("skills directory %q must be inside the extension directory", s.Dir)
	}
	return &binding{noun: "skills folder", key: dir, spec: &protocolv1.Skills{Dir: dir},
		serve: func(_ context.Context, request proto.Message) (proto.Message, error) {
			return nil, unserved("skills folder", dir, request)
		}}, nil
}

// Subscription subscribes to an event emitted by another extension as <extension>:<event>.
type Subscription struct {
	Event   string
	Handler func(ctx context.Context, payload json.RawMessage) error
}

func (s Subscription) bind() (*binding, error) {
	event := strings.TrimSpace(s.Event)
	if source, name, ok := strings.Cut(event, ":"); !ok || source == "" || name == "" {
		return nil, fmt.Errorf("event %q must be formatted as <extension>:<event>", s.Event)
	}
	if s.Handler == nil {
		return nil, fmt.Errorf("subscription to %s is missing a handler", event)
	}
	return &binding{noun: "subscription to", key: event, spec: &protocolv1.Subscription{Event: event},
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			asked, ok := request.(*protocolv1.Delivery)
			if !ok {
				return nil, unserved("subscription to", event, request)
			}
			return nil, s.Handler(ctx, json.RawMessage(asked.GetPayload()))
		}}, nil
}
