package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"

	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/tools"
	webhooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	Name    = "webhook"
	toolset = "webhooks"
)

type registrant struct {
	hooks *server.Service
}

func Register(registry *tools.Registry, hooks *server.Service) {
	registry.Register(registrant{hooks: hooks})
}

var actions = []string{"subscribe", "list", "remove", "test"}

func str(description string) map[string]any { return tools.Property("string", description) }

func list(description string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": description}
}

func flag(description string) map[string]any {
	return map[string]any{"type": "boolean", "description": description}
}

func (r registrant) Tools() []tools.Def {
	return []tools.Def{{
		Name:    Name,
		Toolset: toolset,
		Title:   "Webhooks",
		About:   "Create webhook URLs that start runs when an external service posts an event",
		Group:   "Planning",
		Icon:    tools.IconServer,
		Subject: "action",
		Schema: tools.Schema("Manage this profile's webhooks, which let an external service (GitHub, GitLab, Stripe, CI, monitoring) start "+
			"a run by posting an event to a URL. subscribe creates a webhook, or updates the named one while keeping its secret, signature "+
			"scheme, and any field not given. list shows each webhook with its URL, events, and destination. remove deletes one. test "+
			"posts a signed sample event to it and returns the response.\n\nEach event runs a fresh session with the prompt, {fields} "+
			"filled in from the event payload (such as {pull_request.title}); without a prompt the whole payload is sent. The run's answer "+
			"comes back to this session. The signing secret is stored with the webhook and shown masked; the person configures the sender "+
			"with it.\n\nYou can change, test, and remove only the webhooks an agent made; webhooks the person made in /webhooks are listed "+
			"but stay theirs.",
			[]string{"action"},
			map[string]any{
				"action":      map[string]any{"type": "string", "enum": actions, "description": "Operation to perform."},
				"name":        str("Webhook name for subscribe, remove, and test: lowercase letters, digits, hyphens, and underscores."),
				"description": str("For subscribe: what the webhook is for."),
				"events":      list("For subscribe: event types to accept, using the sender's names (such as pull_request). Empty accepts all."),
				"prompt":      str("For subscribe: prompt template for each run, with {dotted.fields} from the event payload."),
				"skills":      list("For subscribe: skills to load in each run."),
				"deliver": str("For subscribe: where the run's answer goes. origin (the default for a new webhook) delivers it to this " +
					"session; an empty string keeps it in the run history only. A webhook you make cannot deliver anywhere else."),
				"deliver_only": flag("For subscribe: send the rendered prompt straight to deliver without running the agent."),
				"mirror":       flag("For subscribe: also add each delivered message to the receiving chat's history, so a reply there continues from it."),
				"script":       str("For subscribe: script from the profile's scripts folder that drops or rewrites each event first."),
				"scheme": str("For subscribe: signature scheme the sender uses (generic, github, gitlab, linear, stripe, and others). New " +
					"webhooks default to generic."),
				"secret":  str("For subscribe on a new webhook: signing secret to use instead of a generated one."),
				"payload": str("For test: JSON event payload. Defaults to a small test event."),
				"event":   str("For test: event type to send. Defaults to test."),
			}),
		Handler: tools.Bind(r.handle),
		Check: func(env *tools.Env) bool {
			return env.Config != nil && env.Config.GetBool(webhooksconfig.Agent) && env.Delegated == nil && env.Platform != server.Source
		},
		Lacks: func(env *tools.Env) string {
			switch {
			case env.Delegated != nil:
				return "Subagents cannot manage webhooks. Ask the main session to do it."
			case env.Platform == server.Source:
				return "A run started by a webhook cannot manage webhooks, because the event it carries is untrusted text from outside."
			}
			return "Agent control of webhooks is disabled. Enable Agent control under Webhooks in /settings to let the agent manage webhooks."
		},
		Effect: tools.Mutates,
		Search: tools.Rare,
		Summary: func(args map[string]any, content string, _, _ int) string {
			return "[" + Name + "] " + tools.SummaryText(args, "action", "?") + tools.SummaryFailure(content)
		},
	}}
}

type input struct {
	Action      string    `json:"action"`
	Name        string    `json:"name"`
	Description *string   `json:"description"`
	Events      *[]string `json:"events"`
	Prompt      *string   `json:"prompt"`
	Skills      *[]string `json:"skills"`
	Deliver     *string   `json:"deliver"`
	DeliverOnly *bool     `json:"deliver_only"`
	Mirror      *bool     `json:"mirror"`
	Script      *string   `json:"script"`
	Scheme      *string   `json:"scheme"`
	Secret      string    `json:"secret"`
	Payload     string    `json:"payload"`
	Event       string    `json:"event"`
}

// handle runs one webhook tool action in the calling session's profile. Every call is marked as the agent's, so the service holds it to
// the agent's limits whatever the arguments say.
func (r registrant) handle(ctx context.Context, call *tools.Call, in input) (string, error) {
	cfg := call.Env.Config
	if strings.TrimSpace(call.SessionID) == "" {
		return "", errors.New("The webhook tool works only inside a session, because a webhook the agent makes delivers to the session " +
			"that made it.")
	}
	ctx = server.ByAgent(ctx, call.SessionID)
	handler := r.hooks.Handler()
	name := strings.TrimSpace(in.Name)
	if in.Action != "list" && name == "" {
		return "", fmt.Errorf("%s needs the webhook name.", cmp.Or(in.Action, "This action"))
	}
	switch in.Action {
	case "list":
		listed, err := handler.List(ctx, &webhooksv1.ListRequest{Profile: cfg.Profile()})
		if err != nil {
			return "", plain(err)
		}
		return listing(listed), nil
	case "subscribe":
		return r.subscribe(ctx, call, name, in)
	case "remove":
		if _, err := handler.Remove(ctx, &webhooksv1.NameRequest{Profile: cfg.Profile(), Name: name}); err != nil {
			return "", plain(err)
		}
		return tools.JSON(map[string]any{"removed": name}), nil
	case "test":
		tested, err := handler.Test(ctx, &webhooksv1.TestRequest{Profile: cfg.Profile(), Name: name, Payload: in.Payload, Event: in.Event})
		if err != nil {
			return "", plain(err)
		}
		return tools.JSON(map[string]any{"status": tested.GetStatus(), "answer": tested.GetAnswer(), "note": tested.GetNote()}), nil
	}
	return "", fmt.Errorf("Unknown action %s. Use %s.", strs.Typed(in.Action), strs.Or(actions))
}

// subscribe creates the named webhook or updates it in place, keeping its secret, scheme, on or off state, and every field not given.
func (r registrant) subscribe(ctx context.Context, call *tools.Call, name string, in input) (string, error) {
	cfg := call.Env.Config
	handler := r.hooks.Handler()
	listed, err := handler.List(ctx, &webhooksv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		return "", plain(err)
	}
	var old *webhooksv1.Hook
	for _, hook := range listed.GetHooks() {
		if hook.GetName() == strings.ToLower(strings.ReplaceAll(name, " ", "-")) {
			old = hook
		}
	}
	// A new webhook answers back to this session unless the agent asks to keep answers in the run history only.
	hook := &webhooksv1.Hook{Name: name, Enabled: true, Deliver: runner.FromOrigin}
	original, revision := "", ""
	if old != nil {
		hook, original, revision = old, old.GetName(), old.GetRevision()
		hook.Revision, hook.Url, hook.Details, hook.Sender, hook.CronTitle, hook.Problem = "", "", nil, nil, "", ""
	}
	set := func(field *string, value *string) {
		if value != nil {
			*field = strings.TrimSpace(*value)
		}
	}
	set(&hook.Description, in.Description)
	set(&hook.Prompt, in.Prompt)
	set(&hook.Deliver, in.Deliver)
	set(&hook.Script, in.Script)
	set(&hook.Scheme, in.Scheme)
	// origin names the session making the call; the service refuses any other destination.
	addresses := runner.Split(hook.Deliver)
	for i, address := range addresses {
		if address == runner.FromOrigin {
			addresses[i] = "session:" + call.SessionID
		}
	}
	hook.Deliver = strings.Join(addresses, ",")
	if old == nil && strings.TrimSpace(hook.GetDescription()) == "" {
		hook.Description = "Agent-created webhook: " + hook.GetName()
	}
	if in.Events != nil {
		hook.Events = *in.Events
	}
	if in.Skills != nil {
		hook.Skills = *in.Skills
	}
	if in.DeliverOnly != nil {
		hook.DeliverOnly = *in.DeliverOnly
	}
	if in.Mirror != nil {
		hook.Mirror = *in.Mirror
	}
	saved, err := handler.Save(ctx, &webhooksv1.SaveRequest{Profile: cfg.Profile(), Original: original, Hook: hook, Revision: revision,
		Secret: strings.TrimSpace(in.Secret)})
	if err != nil {
		return "", plain(err)
	}
	made := saved.GetHook()
	out := map[string]any{"status": "updated", "name": made.GetName(), "url": made.GetUrl(), "profile": cfg.Profile(),
		"events": cmp.Or(strings.Join(made.GetEvents(), ", "), "(all)"), "signature": made.GetScheme(),
		"deliver": cmp.Or(made.GetDeliver(), "(run history only)"), "enabled": made.GetEnabled()}
	if old == nil {
		out["status"] = "created"
	}
	if secret := saved.GetSecret(); secret != "" {
		// The full secret stays out of the transcript; the person reads it from the webhooks file or rotates it in /webhooks.
		out["secret"] = masked(secret)
		out["secret_file"] = server.File(cfg)
	}
	if made.GetDeliverOnly() {
		out["mode"] = "direct delivery of the rendered prompt, no agent run"
	}
	if made.GetMirror() {
		out["mirror"] = true
	}
	if problem := made.GetProblem(); problem != "" {
		out["problem"] = problem
	}
	if lines := made.GetSender(); len(lines) > 0 {
		out["sender"] = lines
	}
	return tools.JSON(out), nil
}

// listing formats the profile's webhooks and the listener state for the agent.
func listing(listed *webhooksv1.ListResponse) string {
	hooks := make([]map[string]any, 0, len(listed.GetHooks()))
	for _, hook := range listed.GetHooks() {
		row := map[string]any{"name": hook.GetName(), "url": hook.GetUrl(), "events": cmp.Or(strings.Join(hook.GetEvents(), ", "), "(all)"),
			"deliver": cmp.Or(hook.GetDeliver(), "(run history only)"), "enabled": hook.GetEnabled(), "signature": hook.GetScheme()}
		if hook.GetDescription() != "" {
			row["description"] = hook.GetDescription()
		}
		if hook.GetDeliverOnly() {
			row["deliver_only"] = true
		}
		if hook.GetCronJob() != "" {
			row["cron_job"] = cmp.Or(hook.GetCronTitle(), hook.GetCronJob())
		}
		if hook.GetScript() != "" {
			row["script"] = hook.GetScript()
		}
		if hook.GetMirror() {
			row["mirror"] = true
		}
		if hook.GetAgent() != "" {
			row["made_by_agent"] = true
		}
		if hook.GetDeclared() {
			row["declared_at"] = hook.GetSetting()
		}
		if hook.GetProblem() != "" {
			row["problem"] = hook.GetProblem()
		}
		hooks = append(hooks, row)
	}
	out := map[string]any{"webhooks": hooks}
	if listener := listed.GetListener(); listener != nil && (!listener.GetEnabled() || !listener.GetListening()) {
		out["listener"] = "The webhook listener is not receiving events. Enable Receive under Webhooks in /settings."
		if problem := listener.GetProblem(); problem != "" {
			out["listener"] = problem
		}
	}
	return tools.JSON(out)
}

// masked shows the first and last characters of a secret, enough to recognize it without revealing it.
func masked(secret string) string {
	if len(secret) < 12 {
		return "****"
	}
	return secret[:4] + "..." + secret[len(secret)-4:]
}

// plain returns a Connect error's message without its code prefix.
func plain(err error) error {
	if failed, ok := errors.AsType[*connect.Error](err); ok {
		return errors.New(strs.Full(failed.Message()))
	}
	return err
}
