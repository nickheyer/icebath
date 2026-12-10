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

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Name of a registration with its spaces trimmed, refused when it has none
func named(noun, what, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		article := "a"
		if strings.ContainsAny(strings.ToLower(noun[:1]), "aeiou") {
			article = "an"
		}
		return "", fmt.Errorf("%s %s needs %s", article, noun, what)
	}
	return name, nil
}

// Names of variables with their spaces trimmed, the empty ones left out
func variables(names []string) []string {
	var out []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// Registration of any kind icebath takes, such as one a plugin of icebath added that this library has no type of: its spec, a message
// whose type names the kind, its key among the registrations of its kind, and what answers the requests icebath asks of it
type Kind struct {
	// What a user calls one, such as board, for the failures of registering it
	Noun string
	Key  string
	Spec proto.Message
	// Answers one request of icebath with a message the request names, nil for a kind that is asked nothing
	Serve func(ctx context.Context, request proto.Message) (proto.Message, error)
}

func (k Kind) bind() (*binding, error) {
	noun := cmp.Or(strings.TrimSpace(k.Noun), "registration")
	key, err := named(noun, "a key", k.Key)
	if err != nil {
		return nil, err
	}
	if k.Spec == nil || !k.Spec.ProtoReflect().IsValid() {
		return nil, fmt.Errorf("%s %s has no spec", noun, key)
	}
	serve := k.Serve
	if serve == nil {
		serve = func(_ context.Context, request proto.Message) (proto.Message, error) {
			return nil, unserved(noun, key, request)
		}
	}
	return &binding{noun: noun, key: key, spec: k.Spec, serve: serve}, nil
}

// Tool the model can call
type Tool struct {
	Name    string
	Toolset string
	// Name the app shows, and what the tool lets the agent do in a phrase for a person
	Title string
	About string
	// What the model reads of the tool, and the JSON schema object of its arguments
	Description string
	Parameters  map[string]any
	// Variables that must be set for the tool to be offered
	Needs []string
	// Only reads, so a call stopped or run again changes nothing
	ReadOnly bool
	// What it returns comes from outside, such as a web page, so the model reads it as data
	Untrusted bool
	// It runs commands or code the model writes, such as a script, so a session is offered it only while it is offered the terminal
	RunsCode bool
	// Longest a call may take, the extension's call limit when zero
	Timeout time.Duration
	// Whether the tool can run now, asked before it is offered, nil for always
	Check   func(ctx context.Context) bool
	Handler func(ctx context.Context, call ToolCall) (string, error)
}

// One call of a tool
type ToolCall struct {
	// Arguments as the model sent them
	Args      map[string]any
	CallID    string
	SessionID string
	// Working folder of the session
	Cwd string
	// Data use limits the handler named, which the answer carries
	use *[]string
}

// Reads the arguments into a value as encoding/json reads an object, such as a struct with json tags
func (c ToolCall) Decode(into any) error {
	data, err := json.Marshal(c.Args)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, into)
}

// Limits names the data use limits of what the call read, such as no_training or zero_retention, which every request that carries its
// result honours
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
		return nil, fmt.Errorf("tool %s has no handler", name)
	}
	parameters, err := structOf(t.Parameters)
	if err != nil {
		return nil, fmt.Errorf("the parameters for tool %s are not a JSON object: %w", name, err)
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

// Callback on a hook point of the agent's lifecycle, such as pre_tool_call
type Hook struct {
	Point string
	// On transform_llm_output the reply is held back from the screen while it streams
	Hold    bool
	Handler HookFunc
}

// Runs on every firing of a hook point, answering nil for no directive
type HookFunc func(ctx context.Context, event Event) (*HookResult, error)

// Firing of a hook point, its event as icebath's observers read it
type Event struct {
	Point     string
	SessionID string
	Payload   map[string]any
}

// What a hook does with what fired it
type Action string

const (
	Block    Action = "block"
	Modify   Action = "modify"
	Approve  Action = "approve"
	Continue Action = "continue"
)

// Directive of a hook and what its action takes
type HookResult struct {
	Action  Action
	Message string
	// Arguments of a tool call it modifies
	Args    map[string]any
	Rule    string
	Context string
	// Text that replaces what fired it, nil to keep that
	Replace *string
	Set     map[string]string
}

func (h Hook) bind() (*binding, error) {
	point, err := named("hook", "a point", h.Point)
	if err != nil {
		return nil, err
	}
	if h.Handler == nil {
		return nil, fmt.Errorf("the hook on %s has no handler", point)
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
				return nil, fmt.Errorf("the arguments returned by the hook on %s are not a JSON object: %w", point, err)
			}
			return &protocolv1.HookResult{Action: string(result.Action), Message: result.Message, Args: args, Rule: result.Rule,
				Context: result.Context, Replace: result.Replace, Set: result.Set}, nil
		}}, nil
}

// Slash command of a session
type Command struct {
	Name    string
	Aliases []string
	Usage   string
	Help    string
	Handler func(ctx context.Context, call CommandCall) (string, error)
}

// One run of a slash command: what followed it, the session it ran in and that session's working folder
type CommandCall struct {
	Argument  string
	SessionID string
	Cwd       string
}

// Name of a slash command or widget without its slash
func slashless(name string) string {
	return strings.TrimPrefix(strings.TrimSpace(name), "/")
}

func (c Command) bind() (*binding, error) {
	name, err := named("command", "a name", slashless(c.Name))
	if err != nil {
		return nil, err
	}
	if c.Handler == nil {
		return nil, fmt.Errorf("command /%s has no handler", name)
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

// Part of the system prompt a section goes in, the parts joined in this order so what changes least comes first
type Tier = protocolv1.Tier

const (
	// Same on every turn of every session
	TierStable = protocolv1.Tier_TIER_STABLE
	// Of the session's working folder
	TierProject = protocolv1.Tier_TIER_PROJECT
	// What the agent keeps across sessions and changes as it works
	TierKept = protocolv1.Tier_TIER_KEPT
	// Of the moment the prompt is built
	TierTurn = protocolv1.Tier_TIER_TURN
)

// Section of the agent's system prompt
type Section struct {
	ID string
	// Part of the prompt it goes in, TierTurn when unset
	Tier Tier
	// Text that never changes, or Build to make it on each turn
	Text  string
	Build func(ctx context.Context, turn Turn) (string, error)
	// Longest the text may be, no bound when zero
	MaxChars int
}

// The turn a prompt section is built for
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
		return nil, fmt.Errorf("prompt section %s has a tier icebath does not know", id)
	}
	if s.Build == nil && strings.TrimSpace(s.Text) == "" {
		return nil, fmt.Errorf("prompt section %s has neither text nor a build function", id)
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

// Folder of skills inside the extension's folder, each a folder holding a SKILL.md, loaded as <extension>:<skill>
type Skills struct {
	Dir string
}

func (s Skills) bind() (*binding, error) {
	given := strings.TrimSpace(s.Dir)
	dir := path.Clean(filepath.ToSlash(given))
	if dir == "." || dir == ".." || strings.HasPrefix(dir, "../") || path.IsAbs(dir) || filepath.IsAbs(given) ||
		filepath.VolumeName(given) != "" {
		return nil, fmt.Errorf("skills folder %q must be inside the extension's folder", s.Dir)
	}
	return &binding{noun: "skills folder", key: dir, spec: &protocolv1.Skills{Dir: dir},
		serve: func(_ context.Context, request proto.Message) (proto.Message, error) {
			return nil, unserved("skills folder", dir, request)
		}}, nil
}

// Event the extension hears from the extensions of its profile
type Subscription struct {
	// Name of the extension that emits it and the event, as <extension>:<event>
	Event string
	// Runs for each delivery, the payload as the extension that emitted it encoded it, JSON for one written with this library
	Handler func(ctx context.Context, payload json.RawMessage) error
}

func (s Subscription) bind() (*binding, error) {
	event := strings.TrimSpace(s.Event)
	if source, name, ok := strings.Cut(event, ":"); !ok || source == "" || name == "" {
		return nil, fmt.Errorf("event %q needs the name of the extension that emits it, as <extension>:<event>", s.Event)
	}
	if s.Handler == nil {
		return nil, fmt.Errorf("the subscription to %s has no handler", event)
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
