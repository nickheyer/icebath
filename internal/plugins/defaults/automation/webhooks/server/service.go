package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1/webhooksv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Service manages webhook routes, listener leases, profile inboxes, and event dispatch across all profiles.
type Service struct {
	Registry
	config *config.Config
	host   *runner.Runner
	groups *coalescer

	mu sync.Mutex
	// public is the shared HTTP listener, bound is its socket address, boundFor is the wanted setting it bound for,
	// and lease releases its lock when this process owns the listener.
	public   *http.Server
	bound    string
	boundFor string
	lease    func()
	// inbox is this process's local HTTP server for active profile events, and boxes maps each profile to its inbox lock release func.
	inbox        *http.Server
	inboxAddress string
	boxes        map[string]func()
	// replays tracks background held-event replay goroutines started by keep.
	replays sync.WaitGroup
	// pausing reports whether a profile is currently paused so incoming events can be queued until resumed.
	pausing func(profile string) bool
	// ingress lists the handlers chat apps publish for the shared listener, or nil when the gateway offers none.
	ingress Ingress
	// unread maps each profile to unreadable held event paths and their last errors so warnings are not repeated every replay.
	unread map[string]map[string]string
	// refused bounds the journal entries of refusals made before a sender proved a webhook's secret.
	refused refusals
	// changes carries the signals that tell watches a profile's webhook list or its delivery journal moved (set once by Changing before
	// the service starts).
	changes *hooks.Changes
	// Answers of the Save, Remove, Rotate, Test and Renew requests that carried a request ID, so a request sent again gets the first
	// answer, a secret it issued included, instead of acting twice
	saves     server.Receipts[*webhooksv1.SaveResponse]
	removals  server.Receipts[*webhooksv1.RemoveResponse]
	rotations server.Receipts[*webhooksv1.SaveResponse]
	tests     server.Receipts[*webhooksv1.TestResponse]
	renewals  server.Receipts[*webhooksv1.RenewResponse]
}

// Changing hands the service the carrier it raises changes of the webhook lists and the delivery journals on, so a watch of either hears
// them without polling.
func (s *Service) Changing(changes *hooks.Changes) { s.changes = changes }

// raise tells listeners that the webhook list of profile moved, or the list of every profile when profile is empty.
func (s *Service) raise(profile string) {
	s.changes.Raise(hooks.Change{Topic: hooks.ChangedWebhooks, Profile: profile})
}

// Ingress lists the HTTP handlers the chat app links of a profile publish on the shared listener instead of binding a port of their
// own, so several profiles' webhook-driven chat apps share one public address under /p/<profile>/.
type Ingress interface {
	// Published returns a handler serving the routes the profile's links published, or nil when none did.
	Published(profile string) http.Handler
}

// SetIngress hands over the gateway's published chat app handlers so the shared listener serves them.
func (s *Service) SetIngress(ingress Ingress) {
	s.mu.Lock()
	s.ingress = ingress
	s.mu.Unlock()
}

// noticeTarget is the delivery target of icebath's notices, where a webhook that runs the agent and names no destination delivers.
const noticeTarget = "notice"

// service exposes Service over ConnectRPC without embedding it so server shutdown does not close the runner-managed Service.
type service struct {
	hooks *Service
}

// Register creates the webhook Service, mounts its ConnectRPC handlers, and returns it for the runner.
func Register(registry *server.Registry, cfg *config.Config, host *runner.Runner) *Service {
	hooks := &Service{config: cfg, host: host, boxes: map[string]func(){}}
	hooks.Registry.host = hooks
	hooks.groups = newCoalescer(hooks.settle)
	hooks.Register(posted{})
	registry.Register(service{hooks: hooks})
	return hooks
}

// Register adds a webhook kind registrant, attaching nested registries to this Service.
func (s *Service) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

func (s *Service) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Webhook"}}
}

// Listener returns the current listener status for cfg.
func (s *Service) Listener(cfg *config.Config) *webhooksv1.Listener {
	listening, here, _, written, problem := s.standing()
	_, inboxed := inboxOf(cfg)
	return &webhooksv1.Listener{Enabled: s.config.GetBool(webhooksconfig.Enabled), Listening: listening, Here: here, Address: written,
		Problem: problem, Base: s.base(), Served: s.host.Claimed(cfg.Profile()) || inboxed}
}

// Hooks returns all configured and declared webhooks for cfg sorted by name, along with their display URLs.
func (s *Service) Hooks(cfg *config.Config) ([]*Hook, []string, error) {
	hooks, err := s.routes(context.Background(), cfg)
	if err != nil {
		return nil, nil, err
	}
	listed := sorted(hooks)
	addresses := make([]string, len(listed))
	for i, hook := range listed {
		addresses[i] = s.where(cfg, hook)
	}
	return listed, addresses, nil
}

// Handler returns the WebhooksService handler, so in-process callers such as the agent's webhook tool go through the same checks as
// clients.
func (s *Service) Handler() webhooksv1connect.WebhooksServiceHandler {
	return service{hooks: s}
}

func (s service) Mount(services *connect.Server) {
	webhooksv1connect.RegisterWebhooksServiceHandler(services, s)
}

// Guards keeps saving a webhook, which sets what its runs may write without asking, to the user.
func (s service) Guards() map[string]string {
	return map[string]string{webhooksv1connect.WebhooksServiceSaveProcedure: server.CanLower}
}

// invalid wraps err as an InvalidArgument Connect error unless it is already a Connect error.
func invalid(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

// where returns the display URL for hook, using the kind's Address callback or the unexpanded listener base.
func (s *Service) where(cfg *config.Config, hook *Hook) string {
	if kind := s.of(hook); kind.Address != nil {
		return kind.Address(cfg, hook)
	}
	return s.base() + path(cfg.Profile(), hook.Name)
}

// senderLines returns setup instructions for posting signed events to address using scheme.
func senderLines(scheme, address string) []string {
	named, _ := hooksig.Named(scheme)
	if named.Name == hooksig.Auto {
		named, _ = hooksig.Named(hooksig.Generic)
	}
	return named.Sender(address)
}

// record converts a Hook into its protobuf representation, omitting secrets.
func (s service) record(ctx context.Context, cfg *config.Config, hook *Hook) *webhooksv1.Hook {
	kind := s.hooks.of(hook)
	out := &webhooksv1.Hook{Name: hook.Name, Description: hook.Description, Events: hook.Events, Prompt: hook.Prompt, Skills: hook.Skills,
		Deliver: hook.Deliver, DeliverOnly: hook.DeliverOnly, CronJob: hook.CronJob, Script: hook.Script, Filters: string(hook.Filters),
		Disabled: hook.Disabled, Unsigned: hook.Unsigned, Created: timestamppb.New(hook.Created), Url: s.hooks.where(cfg, hook),
		Kind: kind.Name, Resources: hook.Resources, Changes: hook.Changes, ResourceData: hook.Data, Scheme: cmp.Or(hook.Scheme, hooksig.Auto),
		Writable: hook.Writable, Mirror: hook.Mirror, Agent: hook.Agent}
	if kind.Detail != nil {
		out.Details = kind.Detail(cfg, hook)
	}
	if hook.Previous != "" && time.Now().Before(hook.PreviousUntil) {
		out.PreviousUntil = timestamppb.New(hook.PreviousUntil)
	}
	if kind.Posted && !hook.Unsigned {
		out.Sender = senderLines(hook.Scheme, out.Url)
	}
	out.Declared, out.Setting, out.Managed, out.Problem = hook.Declared, hook.Setting, hook.Managed, hook.Problem
	if !hook.Declared {
		out.Revision = revisionOf(hook)
		// A saved route whose destination no longer exists refuses every event, so say so where the route is listed.
		if err := s.checkDeliver(cfg, hook.Deliver); err != nil && out.Problem == "" {
			out.Problem = strs.Full(err.Error()) + " Edit the webhook's Deliver setting to a destination that exists."
		}
	}
	if hook.Coalesce != nil {
		out.CoalesceKey, out.CoalesceWindow, out.CoalesceMaxWait = hook.Coalesce.Key, int32(hook.Coalesce.Window), int32(hook.Coalesce.MaxWait)
	}
	if hook.Toolsets != nil {
		out.Toolsets, out.Restricted = *hook.Toolsets, true
	}
	if hook.CronJob != "" {
		if scheduler, err := s.hooks.host.Scheduler(); err == nil {
			if job, err := scheduler.Job(ctx, cfg, hook.CronJob); err == nil {
				out.CronTitle = job.Name
			}
		}
	}
	out.DeliverShown = s.hooks.shown(cfg, hook, out.CronTitle)
	return out
}

// Shown labels for a person where hook's answers go: the labels of its delivery addresses, or the scheduled job it fires, which
// delivers wherever the job does.
func (s *Service) Shown(ctx context.Context, cfg *config.Config, hook *Hook) string {
	title := ""
	if hook.CronJob != "" {
		if scheduler, err := s.host.Scheduler(); err == nil {
			if job, err := scheduler.Job(ctx, cfg, hook.CronJob); err == nil {
				title = job.Name
			}
		}
	}
	return s.shown(cfg, hook, title)
}

// shown is Shown with the title of the scheduled job hook fires already looked up, empty when it is unknown.
func (s *Service) shown(cfg *config.Config, hook *Hook, title string) string {
	if hook.CronJob == "" {
		return s.host.Said(cfg, hook.Deliver)
	}
	return "Scheduled job " + strs.Line(cmp.Or(title, hook.CronJob))
}

func (s service) List(ctx context.Context, request *webhooksv1.ListRequest) (*webhooksv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.list(ctx, cfg)
}

// list builds the List answer for cfg's profile.
func (s service) list(ctx context.Context, cfg *config.Config) (*webhooksv1.ListResponse, error) {
	hooks, err := s.hooks.routes(ctx, cfg)
	if err != nil {
		return nil, err
	}
	response := &webhooksv1.ListResponse{}
	for _, hook := range sorted(hooks) {
		response.Hooks = append(response.Hooks, s.record(ctx, cfg, hook))
	}
	response.Listener = s.hooks.Listener(cfg)
	// Include the webhook kinds a webhook may take, with the change types each allows and whether it renews subscriptions.
	for _, kind := range s.hooks.Kinds() {
		response.Kinds = append(response.Kinds, &webhooksv1.Kind{Name: kind.Name, Title: kind.Title, About: kind.About, Posted: kind.Posted,
			Changes: kind.Changes, Renews: kind.Renew != nil})
	}
	// Include available signature schemes, with the wildcard scheme first.
	for _, name := range hooksig.Names() {
		scheme, _ := hooksig.Named(name)
		response.Schemes = append(response.Schemes, &webhooksv1.Scheme{Name: scheme.Name, Title: scheme.Title, About: scheme.About,
			Written: scheme.Written, Replayable: scheme.Replayable})
	}
	// Include available scheduled jobs that webhooks can trigger.
	if scheduler, err := s.hooks.host.Scheduler(); err == nil {
		jobs, err := scheduler.Jobs(ctx, cfg)
		if err != nil {
			return nil, err
		}
		for _, job := range jobs {
			response.Jobs = append(response.Jobs, &webhooksv1.Job{Id: job.ID, Name: job.Name, Schedule: job.Schedule})
		}
	}
	return response, nil
}

// check validates a hook and its kind-specific requirements, resolving cron job names to IDs.
func (s service) check(ctx context.Context, cfg *config.Config, hook *Hook) error {
	kind, known := s.hooks.kind(hook.Kind)
	if !known {
		var names []string
		for _, k := range s.hooks.Kinds() {
			names = append(names, k.Name)
		}
		return fmt.Errorf("Unknown webhook kind %q. Choose %s.", hook.Kind, strs.Or(names))
	}
	if kind.Name == Signed {
		hook.Kind = ""
	}
	scheme, schemed := hooksig.Named(hook.Scheme)
	if schemed && scheme.Name == hooksig.Auto {
		hook.Scheme = ""
	}
	switch {
	case !schemed:
		return fmt.Errorf("Unknown signature scheme %q. Choose %s.", hook.Scheme, strs.Or(hooksig.Names()))
	case !kind.Posted && hook.Scheme != "" && hook.Scheme != hooksig.Icebath:
		return fmt.Errorf("%s webhooks only accept icebath signatures and cannot use another scheme.", kind.Title)
	case hook.Unsigned && hook.Scheme != "":
		return errors.New("Unsigned webhooks cannot specify a signature scheme. Set Signature to Any or disable Unsigned.")
	}
	switch {
	case !namePattern().MatchString(hook.Name):
		return fmt.Errorf("Invalid webhook name %q. Use lowercase letters, digits, hyphens, and underscores, starting with a letter or digit.", hook.Name)
	case hook.Unsigned && !kind.Posted:
		return fmt.Errorf("%s webhooks cannot accept unsigned events because icebath signs them.", kind.Title)
	case hook.Unsigned && !s.hooks.loopback():
		return errors.New("Unsigned webhooks require a loopback-only listener. Set the listener address to 127.0.0.1 or enable signature " +
			"verification.")
	case !hook.Unsigned && strings.TrimSpace(hook.Secret) == "":
		return errors.New("Signed webhooks require a secret.")
	case hook.DeliverOnly && hook.CronJob != "":
		return errors.New("A webhook either delivers its message directly or runs a scheduled job, not both.")
	case hook.DeliverOnly && (hook.Deliver == "" || hook.Deliver == runner.Local):
		return errors.New("Direct-delivery webhooks require a destination in Deliver.")
	case hook.Coalesce != nil && (hook.DeliverOnly || hook.CronJob != ""):
		return errors.New("Event coalescing is only supported for webhooks that run an agent.")
	case hook.Coalesce != nil && strings.TrimSpace(hook.Coalesce.Key) == "":
		return errors.New("Coalescing requires a grouping key field, such as pull_request.number.")
	case hook.Coalesce != nil && (hook.Coalesce.Window < 0 || hook.Coalesce.MaxWait < 0):
		return errors.New("Coalesce wait times cannot be negative. Zero uses the defaults.")
	}
	if err := checkFilters(string(hook.Filters)); err != nil {
		return err
	}
	if hook.Script != "" {
		if _, err := s.hooks.host.Script(cfg, hook.Script, ""); err != nil {
			return err
		}
	}
	if err := s.checkDeliver(cfg, hook.Deliver); err != nil {
		return err
	}
	if hook.CronJob != "" {
		scheduler, err := s.hooks.host.Scheduler()
		if err != nil {
			return err
		}
		job, err := scheduler.Job(ctx, cfg, hook.CronJob)
		if err != nil {
			return err
		}
		hook.CronJob = job.ID
	}
	if kind.Check != nil {
		return kind.Check(ctx, cfg, hook)
	}
	return nil
}

// checkDeliver validates webhook delivery targets, allowing event placeholders only for targets that support dynamic addresses. A
// webhook with no destination keeps its answers in the run history, so it needs no check and never consults the runner's targets.
func (s service) checkDeliver(cfg *config.Config, addresses string) error {
	listed := runner.Split(addresses)
	if len(listed) == 0 {
		return nil
	}
	var targets map[string]runner.Target
	for _, address := range listed {
		if targets == nil && strings.Contains(address, "{") {
			targets = map[string]runner.Target{}
			for _, target := range s.hooks.host.Targets(cfg) {
				targets[strings.ToLower(target.Kind)] = target
			}
		}
		kind, rest, _ := strings.Cut(address, ":")
		switch {
		case address == runner.FromOrigin:
			return errors.New("Origin delivery is unavailable for webhooks. Choose an explicit destination.")
		case strings.ContainsAny(kind, "{}"):
			return fmt.Errorf("Destination kind in %s cannot use event placeholders. Write it literally, such as github:{repository.full_name}#1.",
				address)
		case !strings.Contains(rest, "{"):
			if err := s.hooks.host.Check(cfg, address); err != nil {
				return err
			}
		case !targets[strings.ToLower(kind)].FromEvent:
			return fmt.Errorf("Destination %s does not support event placeholders. Write it literally.", kind)
		}
	}
	return nil
}

// Save runs once per request ID, and to its end even when the caller stops waiting, so a request sent again gets the first answer, the
// secret it issued included, instead of finding the webhook made or its revision moved on.
func (s service) Save(ctx context.Context, request *webhooksv1.SaveRequest) (*webhooksv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	asked := cfg.Profile() + "\x00" + normalName(request.GetOriginal()) + "\x00" + normalName(request.GetHook().GetName())
	return s.hooks.saves.Once(ctx, asked, request.GetRequestId(), func() (*webhooksv1.SaveResponse, error) {
		return s.save(context.WithoutCancel(ctx), cfg, request)
	})
}

// save creates or updates the webhook request carries in cfg's profile.
func (s service) save(ctx context.Context, cfg *config.Config, request *webhooksv1.SaveRequest) (*webhooksv1.SaveResponse, error) {
	var err error
	given := request.GetHook()
	hook := &Hook{Name: normalName(given.GetName()), Description: strings.TrimSpace(given.GetDescription()), Events: strs.Unique(strs.List(given.GetEvents())),
		Unsigned: given.GetUnsigned(), Prompt: strings.TrimSpace(given.GetPrompt()), Skills: strs.Unique(strs.List(given.GetSkills())),
		Deliver: strings.TrimSpace(given.GetDeliver()), DeliverOnly: given.GetDeliverOnly(), Mirror: given.GetMirror(),
		CronJob: strings.TrimSpace(given.GetCronJob()), Script: strings.TrimSpace(given.GetScript()), Disabled: given.GetDisabled(),
		Kind: strings.ToLower(strings.TrimSpace(given.GetKind())), Resources: strs.Unique(strs.List(given.GetResources())),
		Changes: strs.Unique(strs.List(given.GetChanges())), Data: given.GetResourceData(), Scheme: strings.ToLower(strings.TrimSpace(given.GetScheme()))}
	if filters := strings.TrimSpace(given.GetFilters()); filters != "" {
		hook.Filters = json.RawMessage(filters)
	}
	if hook.Writable, err = toolsconfig.JobFolders(given.GetWritable()); err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	if key := strings.TrimSpace(given.GetCoalesceKey()); key != "" {
		hook.Coalesce = &Coalesce{Key: key, Window: float64(given.GetCoalesceWindow()), MaxWait: float64(given.GetCoalesceMaxWait())}
	}
	if given.GetRestricted() {
		toolsets := strs.Unique(strs.List(given.GetToolsets()))
		hook.Toolsets = &toolsets
	}
	original := normalName(request.GetOriginal())
	// Declared routes are managed in settings and cannot be edited or shadowed in the hooks file.
	if original != "" {
		if why := s.hooks.unchangeable(ctx, cfg, original); why != "" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, why)
		}
	}
	if hook.Name != original {
		if declared := s.hooks.declaredAs(ctx, cfg, hook.Name); declared != nil {
			return nil, invalid(fmt.Errorf("Route %s is already declared in settings at %s. Choose another name.",
				hook.Name, declared.Setting))
		}
	}
	secret, revision, by := "", strings.TrimSpace(request.GetRevision()), agentOf(ctx)
	err = storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		old := hooks[original]
		switch {
		case original != "" && old == nil:
			return fmt.Errorf("Webhook %s was not found. List the webhooks again to see the ones that exist.", original)
		case old != nil && revision == "":
			// Every change names the version it was made from, so it is never applied over a change it did not see.
			return fmt.Errorf("A change to webhook %s must carry the revision it was made from. List the webhooks again and try again.",
				original)
		case old != nil && revisionOf(old) != revision:
			// A save made from a stale copy must not overwrite, re-enable, or rename a webhook someone else changed meanwhile.
			return connect.NewError(connect.CodeAborted, fmt.Sprintf("Webhook %s changed since it was read, so this save was not applied. "+
				"List the webhooks again and make the change again.", original))
		}
		if hook.Name != original && hooks[hook.Name] != nil {
			return fmt.Errorf("Webhook %s already exists. Choose another name.", hook.Name)
		}
		hook.Created = time.Now().UTC()
		if old != nil {
			// Preserve plugin ownership, the agent that made the webhook, and secret rotation state across user edits.
			hook.Created, hook.Secret, hook.Owner, hook.Agent = old.Created, old.Secret, old.Owner, old.Agent
			hook.Previous, hook.PreviousUntil = old.Previous, old.PreviousUntil
		}
		kind := s.hooks.of(hook)
		if old != nil && s.hooks.of(old).Posted != kind.Posted {
			// Clear old secrets when switching between user-posted and internal delivery kinds.
			hook.Secret, hook.Previous, hook.PreviousUntil = "", "", time.Time{}
		}
		// A save that names no signature scheme keeps the webhook's pinned scheme, and a new signed webhook is pinned to timestamped
		// generic signatures, so it never accepts replayable body-only signatures unless someone chooses Any or a provider's scheme.
		if hook.Scheme == "" && !hook.Unsigned && kind.Posted {
			hook.Scheme = hooksig.Generic
			if old != nil && s.hooks.of(old).Posted && !old.Unsigned {
				hook.Scheme = cmp.Or(old.Scheme, hooksig.Auto)
			}
		}
		// A webhook that runs the agent and names no destination delivers to icebath's notices, and the agent's own webhook to the
		// session that made it. local is the destination that keeps answers in the run history only.
		if hook.Deliver == "" && !hook.DeliverOnly && hook.CronJob == "" {
			hook.Deliver = noticeTarget
			if by != "" {
				made := by
				if old != nil && old.Agent != "" {
					made = old.Agent
				}
				hook.Deliver = "session:" + made
			}
		}
		// The agent's webhook tool reaches only webhooks an agent made, held to the agent's limits under the same lock as the write.
		if by != "" {
			if err := agentMay(by, old, hook, kind.Posted); err != nil {
				return err
			}
		}
		switch {
		case hook.Secret == "" && !hook.Unsigned && kind.Posted:
			// Issue a secret once in the Save response for newly signed posted webhooks.
			secret = cmp.Or(strings.TrimSpace(request.GetSecret()), strs.Token(32))
			hook.Secret = secret
		case hook.Secret == "" && !kind.Posted:
			// Generate an internal secret for non-posted kinds so icebath can sign forwarded events.
			hook.Secret = strs.Token(32)
		}
		if err := s.check(ctx, cfg, hook); err != nil {
			return err
		}
		delete(hooks, original)
		hooks[hook.Name] = hook
		return nil
	})
	if err != nil {
		return nil, invalid(err)
	}
	if original != "" && original != hook.Name {
		s.hooks.dropHook(cfg.Profile(), original, "Webhook was renamed before coalesced events ran.")
		if err := s.hooks.journal(cfg).rename(ctx, original, hook.Name); err != nil {
			return nil, err
		}
	} else if hook.Disabled {
		s.hooks.dropHook(cfg.Profile(), hook.Name, "Webhook was disabled before coalesced events ran.")
	}
	s.hooks.raise(cfg.Profile())
	// Sync external kind state such as Microsoft Graph subscriptions.
	if kind := s.hooks.of(hook); kind.Changed != nil {
		kind.Changed(ctx, cfg, hook.Name)
	}
	return &webhooksv1.SaveResponse{Hook: s.record(ctx, cfg, hook), Secret: secret}, nil
}

// Remove runs once per request ID, and to its end even when the caller stops waiting, so a request sent again gets the first answer
// instead of finding the webhook gone.
func (s service) Remove(ctx context.Context, request *webhooksv1.NameRequest) (*webhooksv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := normalName(request.GetName())
	return s.hooks.removals.Once(ctx, cfg.Profile()+"\x00"+name, request.GetRequestId(), func() (*webhooksv1.RemoveResponse, error) {
		return s.remove(context.WithoutCancel(ctx), cfg, name)
	})
}

// remove deletes the webhook name of cfg's profile, drops its waiting coalesced events, stops its runs and clears its delivery history.
func (s service) remove(ctx context.Context, cfg *config.Config, name string) (*webhooksv1.RemoveResponse, error) {
	if why := s.hooks.unchangeable(ctx, cfg, name); why != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, why)
	}
	var removed *Hook
	err := storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		if removed = hooks[name]; removed == nil {
			return fmt.Errorf("Webhook %s was not found.", name)
		}
		if err := agentReaches(agentOf(ctx), removed); err != nil {
			return err
		}
		delete(hooks, name)
		return nil
	})
	if err != nil {
		return nil, invalid(err)
	}
	s.hooks.raise(cfg.Profile())
	s.hooks.dropHook(cfg.Profile(), name, "The webhook was removed before coalesced events ran.")
	s.hooks.host.CancelOf(cfg.Profile(), Source, name, "The webhook was removed.")
	if err := s.hooks.journal(cfg).forget(ctx, name); err != nil {
		return nil, err
	}
	// Release external kind state such as Microsoft Graph subscriptions.
	if kind := s.hooks.of(removed); kind.Changed != nil {
		kind.Changed(ctx, cfg, name)
	}
	return &webhooksv1.RemoveResponse{}, nil
}

// Renew refreshes external state for a webhook (for example, Microsoft Graph subscriptions) and returns the status message. It runs once
// per request ID, so a request sent again gets the first answer.
func (s service) Renew(ctx context.Context, request *webhooksv1.NameRequest) (*webhooksv1.RenewResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := normalName(request.GetName())
	return s.hooks.renewals.Once(ctx, cfg.Profile()+"\x00"+name, request.GetRequestId(), func() (*webhooksv1.RenewResponse, error) {
		return s.renew(context.WithoutCancel(ctx), cfg, name)
	})
}

// renew refreshes the external state the kind of the webhook name of cfg's profile keeps, such as its subscriptions.
func (s service) renew(ctx context.Context, cfg *config.Config, name string) (*webhooksv1.RenewResponse, error) {
	hooks, err := s.hooks.routes(ctx, cfg)
	if err != nil {
		return nil, err
	}
	hook := hooks[name]
	if hook == nil {
		return nil, invalid(fmt.Errorf("Webhook %s was not found.", name))
	}
	kind := s.hooks.of(hook)
	if kind.Renew == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("%s webhooks keep no subscriptions, so there is nothing to "+
			"renew.", kind.Title))
	}
	said, err := kind.Renew(ctx, cfg, hook)
	// A renewal that failed part of the way may still have made or dropped subscriptions, which the webhook's details list.
	s.hooks.raise(cfg.Profile())
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, strs.Full(err.Error()))
	}
	return &webhooksv1.RenewResponse{Hook: s.record(ctx, cfg, hook), Said: said}, nil
}

// Rotate runs once per request ID, and to its end even when the caller stops waiting, so a request sent again gets the secret the first
// one issued instead of turning it into the previous secret.
func (s service) Rotate(ctx context.Context, request *webhooksv1.NameRequest) (*webhooksv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := normalName(request.GetName())
	return s.hooks.rotations.Once(ctx, cfg.Profile()+"\x00"+name, request.GetRequestId(), func() (*webhooksv1.SaveResponse, error) {
		return s.rotate(context.WithoutCancel(ctx), cfg, name)
	})
}

// rotate issues a new secret for the webhook name of cfg's profile, keeping the old one during the configured overlap.
func (s service) rotate(ctx context.Context, cfg *config.Config, name string) (*webhooksv1.SaveResponse, error) {
	if why := s.hooks.unchangeable(ctx, cfg, name); why != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, why+" Update the secret variable in its settings to rotate it.")
	}
	var rotated *Hook
	secret := strs.Token(32)
	err := storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		if rotated = hooks[name]; rotated == nil {
			return fmt.Errorf("Webhook %s was not found.", name)
		}
		if rotated.Unsigned {
			return errors.New("Unsigned webhooks do not have a secret to rotate.")
		}
		if kind := s.hooks.of(rotated); !kind.Posted {
			return fmt.Errorf("%s webhook secrets are managed internally and cannot be rotated.", kind.Title)
		}
		// Keep the previous secret active during the configured overlap window.
		rotated.Previous, rotated.PreviousUntil = "", time.Time{}
		if overlap := cfg.GetDuration(webhooksconfig.Overlap); overlap > 0 {
			rotated.Previous, rotated.PreviousUntil = rotated.Secret, time.Now().Add(overlap).UTC()
		}
		rotated.Secret = secret
		return nil
	})
	if err != nil {
		return nil, invalid(err)
	}
	s.hooks.raise(cfg.Profile())
	return &webhooksv1.SaveResponse{Hook: s.record(ctx, cfg, rotated), Secret: secret}, nil
}

// testClient posts test events locally without proxies or redirects so signed headers and secrets are never leaked.
var testClient = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: httpx.Dial},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Test sends a signed test event to the active listener (or routes locally if no listener is active) without following redirects. It
// runs once per request ID, and to its end even when the caller stops waiting, so a request sent again gets the first answer instead of
// running the webhook a second time.
func (s service) Test(ctx context.Context, request *webhooksv1.TestRequest) (*webhooksv1.TestResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	asked := cfg.Profile() + "\x00" + normalName(request.GetName())
	return s.hooks.tests.Once(ctx, asked, request.GetRequestId(), func() (*webhooksv1.TestResponse, error) {
		return s.test(context.WithoutCancel(ctx), cfg, request)
	})
}

// test sends the test event request describes to the webhook it names in cfg's profile and returns the webhook's answer.
func (s service) test(ctx context.Context, cfg *config.Config, request *webhooksv1.TestRequest) (*webhooksv1.TestResponse, error) {
	name := normalName(request.GetName())
	hooks, err := s.hooks.routes(ctx, cfg)
	if err != nil {
		return nil, err
	}
	hook := hooks[name]
	if hook == nil {
		return nil, invalid(fmt.Errorf("Webhook %s was not found.", name))
	}
	// A test event runs the webhook and reaches its destinations, so the agent may test only the webhooks an agent made.
	if err := agentReaches(agentOf(ctx), hook); err != nil {
		return nil, err
	}
	payload := strings.TrimSpace(request.GetPayload())
	if payload == "" {
		payload = `{"test": true, "event_type": "test", "message": "A test event from icebath"}`
	}
	if !json.Valid([]byte(payload)) {
		return nil, invalid(errors.New("Test payload must be valid JSON, such as {\"action\": \"opened\"}."))
	}
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	// A test names the first event type the webhook accepts, so a webhook that filters event types does not ignore its own test.
	header.Set(icebathEvent, cmp.Or(strings.TrimSpace(request.GetEvent()), strings.TrimSpace(strs.First(hook.Events)), "test"))
	header.Set(icebathDelivery, "test-"+strs.Random(8))
	header.Set("User-Agent", "icebath-test")
	if !hook.Unsigned {
		// Sign the test payload using the configured scheme (or generic timestamped HMAC when set to any).
		hooksig.Sign(hook.Scheme, header, []byte(payload), hook.Secret, time.Now())
	}
	if listening, _, address, written, _ := s.hooks.standing(); listening {
		// Send to the actual listener address while displaying the unexpanded address.
		target, shown := "http://"+reachable(address)+path(cfg.Profile(), name), "http://"+reachable(written)+path(cfg.Profile(), name)
		post, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader([]byte(payload)))
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("Failed to build test request for %s: %v.", shown,
				httpx.Unaddressed(err)))
		}
		post.Header = header
		response, err := testClient.Do(post)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Sprintf("Listener did not respond at %s: %v.", shown,
				httpx.Unaddressed(err)))
		}
		defer response.Body.Close()
		note := "Sent to the listener at " + shown + "."
		if response.StatusCode >= 300 && response.StatusCode < 400 {
			words := "Listener returned a redirect, which tests do not follow."
			if location, err := response.Location(); err == nil {
				words = "Listener returned a redirect to " + location.Redacted() + ", which tests do not follow."
			}
			return &webhooksv1.TestResponse{Status: int32(response.StatusCode), Answer: words, Note: note}, nil
		}
		reply := map[string]any{}
		json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&reply)
		return &webhooksv1.TestResponse{Status: int32(response.StatusCode), Answer: said(reply), Note: note}, nil
	}
	status, reply := s.hooks.route(ctx, cfg, name, header, []byte(payload), true)
	return &webhooksv1.TestResponse{Status: int32(status), Answer: said(reply),
		Note: "No listener is active, so the event was dispatched directly to the webhook."}, nil
}

// said formats a webhook JSON response into a human-readable status string.
func said(reply map[string]any) string {
	status, _ := reply["status"].(string)
	reason, _ := reply["reason"].(string)
	switch {
	case status == "" && reason == "":
		return "No response received."
	case reason == "":
		return strs.Capital(status) + "."
	}
	return strs.Capital(status) + ". " + strs.Full(reason)
}

func (s service) Deliveries(ctx context.Context, request *webhooksv1.DeliveriesRequest) (*webhooksv1.DeliveriesResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.deliveries(cfg, normalName(request.GetName()))
}
