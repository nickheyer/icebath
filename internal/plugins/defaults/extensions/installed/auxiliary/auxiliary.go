// Package auxiliary registers helper tasks from profile extensions under Helper models and runs their requests without exposing provider keys.
package auxiliary

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// unplaced sets the default sort order for extension helper tasks after built-in tasks.
const unplaced = 500

// mostMessages caps the number of messages per helper task call.
const mostMessages = 200

type tasks struct {
	host        *extensions.Extensions
	registry    *auxiliary.Registry
	providers   *provider.Registry
	transports  *transport.Registry
	credentials *credentials.Registry
	sessions    *sessions.Registry
	models      *models.Registry
}

func Register(registry *auxiliary.Registry, kinds *extensions.Registry, providers *provider.Registry, transports *transport.Registry,
	accounts *credentials.Registry, stores *sessions.Registry, catalog *models.Registry, checks *doctor.Registry) {
	t := &tasks{host: kinds.Host(), registry: registry, providers: providers, transports: transports, credentials: accounts, sessions: stores,
		models: catalog}
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "helper task", Spec: &protocolv1.AuxiliaryTask{}}},
		Serve: []extensions.Answer{{Request: &protocolv1.RunTask{}, Name: "run_task", Grant: "models", Noun: "answers of your helper models",
			Trust: "Asks the profile's helper models questions and spends tokens on their configured providers.", Starts: true,
			Limit: 2 * time.Minute, Most: 10 * time.Minute, Often: 60, Together: 4, Serve: t.run}}})
	registry.Register(t)
	checks.Register(t)
}

// Tasks returns nil because extension tasks are loaded dynamically via Live.
func (*tasks) Tasks() []auxiliary.Task { return nil }

// Live returns helper tasks from running extensions in extension name order.
func (t *tasks) Live(profile string) []auxiliary.Task {
	var out []auxiliary.Task
	for _, guest := range t.host.Running(profile) {
		for _, item := range extensions.Specs[protocolv1.AuxiliaryTask](guest) {
			if task, ok := task(guest.Extension(), item); ok {
				out = append(out, task)
			}
		}
	}
	return out
}

// named returns the lowercase config key name for an extension helper task.
func named(item extensions.Item[*protocolv1.AuxiliaryTask]) string {
	return strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
}

// from formats the user-facing source label for an extension.
func from(e *extensions.Extension) string {
	return e.Title() + " extension"
}

// seconds converts duration to integer seconds, rounding up.
func seconds(length time.Duration) int {
	return int(math.Ceil(length.Seconds()))
}

// task converts a proto AuxiliaryTask spec into an auxiliary.Task, returning false if its name is invalid.
func task(e *extensions.Extension, item extensions.Item[*protocolv1.AuxiliaryTask]) (auxiliary.Task, bool) {
	spec, name := item.Spec, named(item)
	if !config.Named(name) {
		return auxiliary.Task{}, false
	}
	out := auxiliary.Task{Name: name, Title: cmp.Or(strings.TrimSpace(spec.GetTitle()), name),
		About: cmp.Or(strings.TrimSpace(spec.GetAbout()), "From "+e.Title()+" extension"), Order: cmp.Or(int(spec.GetOrder()), unplaced),
		Timeout: seconds(spec.GetTimeout().AsDuration()), Least: max(spec.GetMinTimeout().AsDuration(), 0),
		Inherit: strings.ToLower(strings.TrimSpace(spec.GetInherit())), Vision: spec.GetVision(), Critical: spec.GetCritical(),
		Effort: strings.ToLower(strings.TrimSpace(spec.GetEffort())), Provider: strings.TrimSpace(spec.GetProvider()),
		Model: strings.TrimSpace(spec.GetModel()), From: from(e)}
	if extra := spec.GetExtra().AsMap(); len(extra) > 0 {
		out.Extra = extra
	}
	return out, true
}

// resolve finds the profile helper task matching asked, verifying it belongs to the requesting extension.
func (t *tasks) resolve(asker extensions.Asker, asked string) (string, error) {
	asked = strings.TrimSpace(asked)
	if asked == "" {
		return "", errors.New("Specify the helper task name to run.")
	}
	guest, ok := t.host.Runs(asker.Config.Profile(), asker.Extension.Name)
	if !ok {
		return "", fmt.Errorf("%s is not running and does not have available helper tasks.", asker.Title())
	}
	for _, item := range extensions.Specs[protocolv1.AuxiliaryTask](guest) {
		name := named(item)
		if item.Key != asked && name != strings.ToLower(asked) {
			continue
		}
		task, ok := t.registry.TaskOf(asker.Config, name)
		switch {
		case !ok:
			return "", fmt.Errorf("Helper task %s from %s has an invalid config key name: use lowercase letters, digits, -, and _.",
				asked, asker.Title())
		case task.From != from(asker.Extension):
			return "", fmt.Errorf("Helper task %s from %s conflicts with an existing task from %s. Rename the task.",
				name, asker.Title(), cmp.Or(task.From, "icebath"))
		}
		return name, nil
	}
	return "", wire.Unknown("%s does not define helper task %s.", asker.Title(), asked)
}

// messages converts protocol task messages and attached images into session messages.
func messages(asked []*protocolv1.TaskMessage) ([]*sessionsv1.Message, error) {
	if len(asked) == 0 {
		return nil, errors.New("Helper task call requires at least one message.")
	}
	if len(asked) > mostMessages {
		return nil, fmt.Errorf("Helper task call has %d messages, exceeding the limit of %d.", len(asked), mostMessages)
	}
	out := make([]*sessionsv1.Message, 0, len(asked))
	// Collect attached images alongside their owning message index.
	var pictures []auxiliary.Picture
	var of []int
	for i, message := range asked {
		role := sessionsv1.Role_ROLE_USER
		switch strings.ToLower(strings.TrimSpace(message.GetRole())) {
		case "", "user":
		case "system":
			role = sessionsv1.Role_ROLE_SYSTEM
		case "assistant":
			role = sessionsv1.Role_ROLE_ASSISTANT
		default:
			return nil, fmt.Errorf("Unsupported message role %q: use system, user, or assistant.", message.GetRole())
		}
		out = append(out, &sessionsv1.Message{Role: role, Text: message.GetText()})
		for _, image := range message.GetImages() {
			pictures = append(pictures, auxiliary.Picture{Mime: image.GetMime(), Data: image.GetData()})
			of = append(of, i)
		}
	}
	media, err := auxiliary.Pictured(pictures)
	if err != nil {
		return nil, err
	}
	for i, picture := range media {
		out[of[i]].Media = append(out[of[i]].Media, picture)
	}
	return out, nil
}

// run executes an extension helper task using the profile's helper model config and records token usage.
func (t *tasks) run(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.RunTask)
	name, err := t.resolve(asker, asked.GetTask())
	if err != nil {
		return nil, err
	}
	session := strings.TrimSpace(asked.GetSession())
	if session != "" {
		if err := asker.Owned(ctx, session); err != nil {
			return nil, err
		}
	}
	sent, err := messages(asked.GetMessages())
	if err != nil {
		return nil, err
	}
	call := auxiliary.Request{Task: name, Messages: sent, MaxTokens: int(max(asked.GetMaxTokens(), 0))}
	if asked.Temperature != nil {
		temperature := max(asked.GetTemperature(), 0)
		call.Temperature = &temperature
	}
	if schema := asked.GetSchema().AsMap(); len(schema) > 0 {
		call.Format = &provider.Format{Name: strings.ReplaceAll(name, "-", "_"), Schema: schema, Strict: true}
	}
	if asked.Effort != nil {
		effort := strings.ToLower(strings.TrimSpace(asked.GetEffort()))
		call.Reasoning = &effort
	}
	client := &auxiliary.Client{Tasks: t.registry, Config: asker.Config, Providers: t.providers, Transports: t.transports,
		Credentials: t.credentials, Scope: session}
	// Share provider prompt caches under the root session in the compaction lineage.
	if session != "" {
		if store, err := t.sessions.Of(asker.Config); err == nil {
			if lineage, err := store.Lineage(ctx, session); err == nil {
				client.Scope = transport.Root(lineage, session)
			}
		}
	}
	answer, err := client.Ask(ctx, call)
	if err != nil {
		return nil, err
	}
	used := answer.Usage
	out := &protocolv1.TaskAnswer{Text: answer.Text, Finish: answer.Finish, Provider: answer.Route.Provider, Model: answer.Route.Model,
		Usage: &protocolv1.TaskUsage{Input: used.Input, CacheRead: used.CacheRead, CacheWrite: used.CacheWrite, Output: used.Output,
			Reasoning: used.Reasoning}, FellBack: answer.Failure}
	// Record helper usage against the task without incrementing the session's main counters.
	spent := sessions.AuxiliaryCall{Model: answer.Route.Model, Provider: answer.Route.Provider, BaseURL: answer.Route.Shown(),
		Tokens: sessions.TokenCounts{Input: used.Input, Output: used.Output, CacheRead: used.CacheRead, CacheWrite: used.CacheWrite,
			Reasoning: used.Reasoning}, Calls: 1, CostStatus: "unknown", CostSource: "none", Profile: asker.Config.Profile()}
	if catalog := t.models.Host(); catalog != nil && used != (provider.Usage{}) {
		cost := catalog.Cost(ctx, asker.Config, answer.Route, used)
		spent.Estimated, spent.CostStatus, spent.CostSource = cost.Amount(), cost.Status, cost.Source
		if cost.USD != nil {
			out.Cost = new(cost.Amount())
		}
	}
	if session != "" && used != (provider.Usage{}) {
		store, err := t.sessions.Of(asker.Config)
		if err == nil {
			err = store.AuxiliaryUsage(context.WithoutCancel(ctx), session, name, spent)
		}
		if err != nil {
			log.Debug().Str("session", session).Str("extension", asker.Title()).Str("task", name).Err(err).Msg("Token persistence failed")
		}
	}
	return out, nil
}

func (t *tasks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "extensions.tasks", Title: "Extension helper tasks", Area: doctor.AreaExtensions, Order: 62, Run: t.check}}
}

// check reports extension helper tasks skipped due to invalid names or collisions.
func (t *tasks) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, guest := range t.host.Running(cfg.Profile()) {
		e := guest.Extension()
		for _, item := range extensions.Specs[protocolv1.AuxiliaryTask](guest) {
			name := named(item)
			found, ok := t.registry.TaskOf(cfg, name)
			switch {
			case !config.Named(name):
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Helper task from extension " + e.Title() + " has an invalid " +
					"config key name and was skipped", Detail: item.Key, Key: e.Name + "/" + item.Key,
					Fix: "Ask the author of " + e.Title() + " to use only lowercase letters, digits, -, and _ in the task name."})
			case !ok || found.From != from(e):
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Helper task " + name + " from extension " + e.Title() +
					" was skipped because " + cmp.Or(found.From, "icebath") + " already defines it", Key: e.Name + "/" + name,
					Fix: "Disable the conflicting extension with /extensions off <name>, or ask the author of " + e.Title() + " to rename the task."})
			}
		}
	}
	return out, nil
}
