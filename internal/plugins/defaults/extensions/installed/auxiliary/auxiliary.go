// Package auxiliary registers helper tasks from a profile's extensions, each with settings under Helper models like icebath's built-in
// tasks, and runs their requests. The extension sends its messages and receives the answer, never a provider key, and the call's usage
// is counted toward the task and its session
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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Place among the helper models of a task of an extension that names none, after icebath's own
const unplaced = 500

// Most messages one call hands the model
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
			Trust: "Asks the profile's helper models questions, which spend the tokens of the providers they run on.", Starts: true,
			Limit: 2 * time.Minute, Most: 10 * time.Minute, Often: 60, Together: 4, Serve: t.run}}})
	registry.Register(t)
	checks.Register(t)
}

// No task is fixed: every one comes and goes with its extension
func (*tasks) Tasks() []auxiliary.Task { return nil }

// Tasks the extensions running for the profile bring, in the order of their extensions' names. One whose name can't be part of a key left
// out, as is one whose name a task before it has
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

// Name of a task of an extension, as its settings are kept under it: the spec's, otherwise the key, lower case
func named(item extensions.Item[*protocolv1.AuxiliaryTask]) string {
	return strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
}

// What brought a task of an extension, as a user reads it
func from(e *extensions.Extension) string {
	return "the extension " + e.Title()
}

// Seconds of a length of time, a part of a second counted whole
func seconds(length time.Duration) int {
	return int(math.Ceil(length.Seconds()))
}

// The task one registration of an extension brings, false for one whose name can't be part of a key
func task(e *extensions.Extension, item extensions.Item[*protocolv1.AuxiliaryTask]) (auxiliary.Task, bool) {
	spec, name := item.Spec, named(item)
	if !config.Named(name) {
		return auxiliary.Task{}, false
	}
	out := auxiliary.Task{Name: name, Title: cmp.Or(strings.TrimSpace(spec.GetTitle()), name),
		About: cmp.Or(strings.TrimSpace(spec.GetAbout()), "From the extension "+e.Title()), Order: cmp.Or(int(spec.GetOrder()), unplaced),
		Timeout: seconds(spec.GetTimeout().AsDuration()), MinTimeout: seconds(spec.GetMinTimeout().AsDuration()),
		Inherit: strings.ToLower(strings.TrimSpace(spec.GetInherit())), Vision: spec.GetVision(), Critical: spec.GetCritical(),
		Effort: strings.ToLower(strings.TrimSpace(spec.GetEffort())), Provider: strings.TrimSpace(spec.GetProvider()),
		Model: strings.TrimSpace(spec.GetModel()), From: from(e)}
	if extra := spec.GetExtra().AsMap(); len(extra) > 0 {
		out.Extra = extra
	}
	return out, true
}

// Name of the task of the extension a request runs, by the task's name or its key: one the extension registered and the profile has
// under its name, so a task of icebath's own or of another extension is never run in its place
func (t *tasks) resolve(asker extensions.Asker, asked string) (string, error) {
	asked = strings.TrimSpace(asked)
	if asked == "" {
		return "", errors.New("Name the helper task to run, one the extension registered.")
	}
	guest, ok := t.host.Runs(asker.Config.Profile(), asker.Extension.Name)
	if !ok {
		return "", fmt.Errorf("%s is not running, so it has no helper task to run.", asker.Title())
	}
	for _, item := range extensions.Specs[protocolv1.AuxiliaryTask](guest) {
		name := named(item)
		if item.Key != asked && name != strings.ToLower(asked) {
			continue
		}
		task, ok := t.registry.TaskOf(asker.Config, name)
		switch {
		case !ok:
			return "", fmt.Errorf("The helper task %s from %s can't be used: its name can't be part of a setting's key. Use only lower "+
				"case letters, digits, - and _ in its name.", asked, asker.Title())
		case task.From != from(asker.Extension):
			return "", fmt.Errorf("The helper task %s from %s can't run: %s already has a task with that name. Give the task another name.",
				name, asker.Title(), cmp.Or(task.From, "icebath"))
		}
		return name, nil
	}
	return "", wire.Unknown("%s has no helper task %s.", asker.Title(), asked)
}

// Messages of a call as the model takes them, refused when there are none or too many, and their pictures as the helper models take
// pictures, refused in words as Pictured refuses them
func messages(asked []*protocolv1.TaskMessage) ([]*sessionsv1.Message, error) {
	if len(asked) == 0 {
		return nil, errors.New("The call of the helper task has no message.")
	}
	if len(asked) > mostMessages {
		return nil, fmt.Errorf("The call of the helper task has %d messages, more than the %d one call takes.", len(asked), mostMessages)
	}
	out := make([]*sessionsv1.Message, 0, len(asked))
	// Pictures of every message, and the message each is of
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
			return nil, fmt.Errorf("A message of the call says it is of %q. Say system, user or assistant.", message.GetRole())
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

// Runs a helper task of the asking extension on the helper models of its profile, routed, retried and falling back as the task's
// settings say. What the call took is counted to the task, and to the session it names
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
	// A call for a session shares the provider's caches as the session's own requests do, under the first session of its chain of summaries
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
	// The call as the session keeps it: a helper call of the task, on the route that answered, kept off the session's own counters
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
	return []doctor.Check{{Name: "extensions.tasks", Title: "Helper tasks of extensions", Area: doctor.AreaExtensions, Order: 62, Run: t.check}}
}

// Helper tasks the running extensions of the profile registered that the profile can't take: a name that can't be part of a key, or one a
// task of icebath's own or of another extension has
func (t *tasks) check(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, guest := range t.host.Running(cfg.Profile()) {
		e := guest.Extension()
		for _, item := range extensions.Specs[protocolv1.AuxiliaryTask](guest) {
			name := named(item)
			found, ok := t.registry.TaskOf(cfg, name)
			switch {
			case !config.Named(name):
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The extension " + e.Title() + " brings a helper task whose name can't " +
					"be part of a setting's key, so it is left out", Detail: item.Key, Key: e.Name + "/" + item.Key,
					Fix: "Ask whoever wrote " + e.Title() + " to name the task with lower case letters, digits, - and _."})
			case !ok || found.From != from(e):
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The helper task " + name + " of the extension " + e.Title() +
					" is left out: " + cmp.Or(found.From, "icebath") + " has a task of that name", Key: e.Name + "/" + name,
					Fix: "Turn off the other extension in /extensions, or ask whoever wrote " + e.Title() + " to rename the task."})
			}
		}
	}
	return out, nil
}
