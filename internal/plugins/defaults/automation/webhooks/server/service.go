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

	"github.com/nickheyer/icebath/v2/internal/config"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	webhooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1/webhooksv1connect"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The webhooks of every profile: the kinds of webhook and how the events of each reach it, the one listener of this computer that services
// post to while an icebath holds it, the inbox of the profiles this icebath runs, and what each event does
type Service struct {
	Registry
	config *config.Config
	host   *runner.Runner
	groups *coalescer

	mu sync.Mutex
	// Listener services post to and the lock it holds, nil unless this icebath holds it
	public *http.Server
	lease  func()
	// This icebath's inbox, where it takes the events of the profiles it runs, and the locks it holds of each profile's inbox
	inbox        *http.Server
	inboxAddress string
	boxes        map[string]func()
	// Whether a stop of icebath holds the work of a profile, whose events are then kept until it is lifted. nil until it is handed over
	// (held.go)
	pausing func(profile string) bool
}

// The connect service of the webhooks, which the screens reach them through. It holds the webhooks rather than embedding them, so the
// server closing its services never closes the webhooks, which the runner host they work for closes
type service struct {
	hooks *Service
}

// Makes the webhooks, serves them to the screens, and gives them back for the runner host
func Register(registry *server.Registry, cfg *config.Config, host *runner.Runner) *Service {
	hooks := &Service{config: cfg, host: host, boxes: map[string]func(){}}
	hooks.Registry.host = hooks
	hooks.groups = newCoalescer(hooks.settled)
	hooks.Register(posted{})
	registry.Register(service{hooks: hooks})
	return hooks
}

// Adds a registrant. A registry nested in the webhooks reaches them through Host
func (s *Service) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = s
	}
	s.Registry.Register(registrant)
}

func (s *Service) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Webhook"}}
}

// How the one listener of this computer stands for the profile of the settings, as the screens and the report of the install say it:
// whether it is on, whether an icebath listens and it is this one, where as the settings write it, never with the value of a variable they
// name, why it could not, the start of every webhook's address, and whether the events of the profile are taken
func (s *Service) Listener(cfg *config.Config) *webhooksv1.Listener {
	listening, here, _, written, problem := s.standing()
	_, inboxed := inboxOf(cfg)
	return &webhooksv1.Listener{Enabled: s.config.GetBool(webhooksconfig.Enabled), Listening: listening, Here: here, Address: written,
		Problem: problem, Base: s.base(), Served: s.host.Claimed(cfg.Profile()) || inboxed}
}

// Webhooks of the profile of the settings in the order the screens list them, the routes the settings declare among them, each with where
// it takes its events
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

func (s service) Mount(services *connect.Server) {
	webhooksv1connect.RegisterWebhooksServiceHandler(services, s)
}

func invalid(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

// Where a user is told the webhook takes its events: the place its kind names, otherwise its address at the listener as the settings write
// it
func (s *Service) where(cfg *config.Config, hook *Hook) string {
	if kind := s.of(hook); kind.Address != nil {
		return kind.Address(cfg, hook)
	}
	return s.base() + path(cfg.Profile(), hook.Name)
}

// The lines a sender follows to post to the address signed as the webhook takes it: those of the scheme it names, and for a webhook that
// takes any scheme those of the generic one with a timestamp, which a sender a user writes implements
func senderLines(scheme, address string) []string {
	named, _ := hooksig.Named(scheme)
	if named.Name == hooksig.Auto {
		named, _ = hooksig.Named(hooksig.Generic)
	}
	return named.Sender(address)
}

// The webhook as the screens show it, never with its secret, its address as the settings write it, with what its kind tells of it
func (s service) record(ctx context.Context, cfg *config.Config, hook *Hook) *webhooksv1.Hook {
	kind := s.hooks.of(hook)
	out := &webhooksv1.Hook{Name: hook.Name, Description: hook.Description, Events: hook.Events, Prompt: hook.Prompt, Skills: hook.Skills,
		Deliver: hook.Deliver, DeliverOnly: hook.DeliverOnly, CronJob: hook.CronJob, Script: hook.Script, Filters: string(hook.Filters),
		Enabled: !hook.Disabled, Unsigned: hook.Unsigned, Created: timestamppb.New(hook.Created), Url: s.hooks.where(cfg, hook),
		Kind: kind.Name, Resources: hook.Resources, Changes: hook.Changes, ResourceData: hook.Data, Scheme: cmp.Or(hook.Scheme, hooksig.Auto),
		Writable: hook.Writable}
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
	return out
}

func (s service) List(ctx context.Context, request *webhooksv1.ListRequest) (*webhooksv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	hooks, err := s.hooks.routes(ctx, cfg)
	if err != nil {
		return nil, err
	}
	response := &webhooksv1.ListResponse{}
	for _, hook := range sorted(hooks) {
		response.Hooks = append(response.Hooks, s.record(ctx, cfg, hook))
	}
	response.Listener = s.hooks.Listener(cfg)
	// The kinds a webhook may be of, which its form offers to pick from
	for _, kind := range s.hooks.Kinds() {
		response.Kinds = append(response.Kinds, &webhooksv1.Kind{Name: kind.Name, Title: kind.Title, About: kind.About, Posted: kind.Posted})
	}
	// The schemes of signature a webhook may take, which its form offers to pick from, any of them first
	for _, name := range hooksig.Names() {
		scheme, _ := hooksig.Named(name)
		response.Schemes = append(response.Schemes, &webhooksv1.Scheme{Name: scheme.Name, Title: scheme.Title, About: scheme.About,
			Written: scheme.Written, Replayable: scheme.Replayable})
	}
	// The jobs a webhook may run, which its form offers to pick from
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

// Checks the webhook as a whole, filling in what it leaves to icebath, such as the id of the job it names, and what its kind asks of it
func (s service) check(ctx context.Context, cfg *config.Config, hook *Hook) error {
	kind, known := s.hooks.kind(hook.Kind)
	if !known {
		var names []string
		for _, k := range s.hooks.Kinds() {
			names = append(names, k.Name)
		}
		return fmt.Errorf("There is no kind of webhook %s. Pick %s.", hook.Kind, strs.Or(names))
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
		return fmt.Errorf("There is no scheme of signature %s. Pick %s.", hook.Scheme, strs.Or(hooksig.Names()))
	case !kind.Posted && hook.Scheme != "" && hook.Scheme != hooksig.Icebath:
		return fmt.Errorf("A %s webhook only accepts icebath's own signatures, so it can't use another signature scheme.", kind.Title)
	case hook.Unsigned && hook.Scheme != "":
		return errors.New("A webhook that accepts unsigned events can't have a signature scheme. Set Signature to Any, or turn off Unsigned.")
	}
	switch {
	case !namePattern.MatchString(hook.Name):
		return fmt.Errorf("%q can't be a webhook's name. Use lower case letters, digits, hyphens and underscores, starting with a letter or "+
			"a digit.", hook.Name)
	case hook.Unsigned && !kind.Posted:
		return fmt.Errorf("A %s webhook can't accept unsigned events because icebath signs its events.", kind.Title)
	case hook.Unsigned && !s.hooks.loopback():
		return errors.New("A webhook can only accept unsigned events while the listener only accepts local events. Set the listener's " +
			"address to 127.0.0.1, or turn on signature checks for the webhook.")
	case !hook.Unsigned && strings.TrimSpace(hook.Secret) == "":
		return errors.New("A webhook that checks signatures needs a secret.")
	case hook.DeliverOnly && hook.CronJob != "":
		return errors.New("A webhook either delivers its message directly or runs a scheduled job, not both.")
	case hook.DeliverOnly && (hook.Deliver == "" || hook.Deliver == runner.Local):
		return errors.New("A webhook that delivers its message directly needs a destination. Pick a destination in Deliver.")
	case hook.Coalesce != nil && (hook.DeliverOnly || hook.CronJob != ""):
		return errors.New("Only a webhook whose events the agent runs groups events.")
	case hook.Coalesce != nil && strings.TrimSpace(hook.Coalesce.Key) == "":
		return errors.New("Grouping needs the field that names the thing, such as pull_request.number.")
	case hook.Coalesce != nil && (hook.Coalesce.Window < 0 || hook.Coalesce.MaxWait < 0):
		return errors.New("A group's wait times can't be less than zero seconds, and zero uses the defaults.")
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

// Says what is wrong with the places a webhook delivers to: each kind is the webhook's own, and only a target that takes its rest from
// the event may have fields of the event in braces, which each event fills in and which are checked then
func (s service) checkDeliver(cfg *config.Config, addresses string) error {
	targets := map[string]runner.Target{}
	for _, target := range s.hooks.host.Targets(cfg) {
		targets[strings.ToLower(target.Kind)] = target
	}
	for _, address := range runner.Split(addresses) {
		kind, rest, _ := strings.Cut(address, ":")
		switch {
		case address == runner.FromOrigin:
			return errors.New("A webhook is made where nothing can be delivered back, so origin reaches nothing. Pick another place.")
		case strings.ContainsAny(kind, "{}"):
			return fmt.Errorf("The destination kind in %s can't come from the event. Write it literally, such as github:{repository.full_name}#1.",
				address)
		case !strings.Contains(rest, "{"):
			if err := s.hooks.host.Check(cfg, address); err != nil {
				return err
			}
		case !targets[strings.ToLower(kind)].FromEvent:
			return fmt.Errorf("The %s destination can't come from the event. Write it literally.", kind)
		}
	}
	return nil
}

func (s service) Save(ctx context.Context, request *webhooksv1.SaveRequest) (*webhooksv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	given := request.GetHook()
	hook := &Hook{Name: normalName(given.GetName()), Description: strings.TrimSpace(given.GetDescription()), Events: strs.Unique(strs.List(given.GetEvents())),
		Unsigned: given.GetUnsigned(), Prompt: strings.TrimSpace(given.GetPrompt()), Skills: strs.Unique(strs.List(given.GetSkills())),
		Deliver: strings.TrimSpace(given.GetDeliver()), DeliverOnly: given.GetDeliverOnly(), CronJob: strings.TrimSpace(given.GetCronJob()),
		Script: strings.TrimSpace(given.GetScript()), Disabled: !given.GetEnabled(), Kind: strings.ToLower(strings.TrimSpace(given.GetKind())),
		Resources: strs.Unique(strs.List(given.GetResources())), Changes: strs.Unique(strs.List(given.GetChanges())),
		Data: given.GetResourceData(), Scheme: strings.ToLower(strings.TrimSpace(given.GetScheme()))}
	if filters := strings.TrimSpace(given.GetFilters()); filters != "" {
		hook.Filters = json.RawMessage(filters)
	}
	if hook.Writable, err = filesconfig.JobFolders(given.GetWritable()); err != nil {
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
	// A route the settings declare changes there, never in the file of the webhooks, and no webhook made here takes its name
	if original != "" {
		if why := s.hooks.unchangeable(ctx, cfg, original); why != "" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, why)
		}
	}
	if hook.Name != original {
		if declared := s.hooks.declaredAs(ctx, cfg, hook.Name); declared != nil {
			return nil, invalid(fmt.Errorf("A route named %s is declared in the settings already, at %s. Give this one another name.",
				hook.Name, declared.Setting))
		}
	}
	secret := ""
	err = storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		old := hooks[original]
		if original != "" && old == nil {
			return fmt.Errorf("There is no webhook %s. Open the webhook list to see the webhooks.", original)
		}
		if hook.Name != original && hooks[hook.Name] != nil {
			return fmt.Errorf("There is a webhook named %s already. Give this one another name.", hook.Name)
		}
		hook.Created = time.Now().UTC()
		if old != nil {
			// A webhook a feature keeps stays that feature's, whatever a user changes of it, and the secret before its last rotation is
			// taken until the overlap ends
			hook.Created, hook.Secret, hook.Owner = old.Created, old.Secret, old.Owner
			hook.Previous, hook.PreviousUntil = old.Previous, old.PreviousUntil
		}
		kind := s.hooks.of(hook)
		if old != nil && s.hooks.of(old).Posted != kind.Posted {
			// A secret a user was shown is never kept to icebath, nor one icebath kept handed out: a webhook that changed how its events
			// come gets a new one
			hook.Secret, hook.Previous, hook.PreviousUntil = "", "", time.Time{}
		}
		switch {
		case hook.Secret == "" && !hook.Unsigned && kind.Posted:
			// A webhook made, or one that took signatures up, gets its secret this once
			secret = cmp.Or(strings.TrimSpace(request.GetSecret()), strs.Token(32))
			hook.Secret = secret
		case hook.Secret == "" && !kind.Posted:
			// A kind whose events come another way keeps the secret to icebath, which signs what it carries to the webhook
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
		if err := journalOf(cfg).rename(ctx, original, hook.Name); err != nil {
			return nil, err
		}
	}
	// What the kind keeps outside the webhooks, such as the subscriptions of Microsoft Graph, follows the webhook
	if kind := s.hooks.of(hook); kind.Changed != nil {
		kind.Changed(ctx, cfg, hook.Name)
	}
	return &webhooksv1.SaveResponse{Hook: s.record(ctx, cfg, hook), Secret: secret}, nil
}

func (s service) Remove(ctx context.Context, request *webhooksv1.NameRequest) (*webhooksv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := normalName(request.GetName())
	if why := s.hooks.unchangeable(ctx, cfg, name); why != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, why)
	}
	var removed *Hook
	err = storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		if removed = hooks[name]; removed == nil {
			return fmt.Errorf("There is no webhook %s.", name)
		}
		delete(hooks, name)
		return nil
	})
	if err != nil {
		return nil, invalid(err)
	}
	s.hooks.host.CancelOf(cfg.Profile(), Source, name, "The webhook was removed.")
	if err := journalOf(cfg).forget(ctx, name); err != nil {
		return nil, err
	}
	// What the kind kept for the webhook, such as its subscriptions of Microsoft Graph, is let go of
	if kind := s.hooks.of(removed); kind.Changed != nil {
		kind.Changed(ctx, cfg, name)
	}
	return &webhooksv1.RemoveResponse{}, nil
}

// Puts what the kind of the webhook keeps for it right now, such as its subscriptions of Microsoft Graph, saying what it did
func (s service) Renew(ctx context.Context, request *webhooksv1.NameRequest) (*webhooksv1.RenewResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := normalName(request.GetName())
	hooks, err := s.hooks.routes(ctx, cfg)
	if err != nil {
		return nil, err
	}
	hook := hooks[name]
	if hook == nil {
		return nil, invalid(fmt.Errorf("There is no webhook %s.", name))
	}
	kind := s.hooks.of(hook)
	if kind.Renew == nil {
		return nil, invalid(fmt.Errorf("A %s webhook has nothing to renew.", kind.Title))
	}
	said, err := kind.Renew(ctx, cfg, hook)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, strs.Full(err.Error()))
	}
	return &webhooksv1.RenewResponse{Hook: s.record(ctx, cfg, hook), Said: said}, nil
}

func (s service) Rotate(ctx context.Context, request *webhooksv1.NameRequest) (*webhooksv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := normalName(request.GetName())
	if why := s.hooks.unchangeable(ctx, cfg, name); why != "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, why+" Its secret comes from the variable in its settings. Change that variable "+
			"to rotate it.")
	}
	var rotated *Hook
	secret := strs.Token(32)
	err = storeOf(cfg).Change(ctx, func(hooks map[string]*Hook) error {
		if rotated = hooks[name]; rotated == nil {
			return fmt.Errorf("There is no webhook %s.", name)
		}
		if rotated.Unsigned {
			return errors.New("The webhook takes unsigned events, so it has no secret to change.")
		}
		if kind := s.hooks.of(rotated); !kind.Posted {
			return fmt.Errorf("A %s webhook's secret is internal to icebath, so it can't be rotated.", kind.Title)
		}
		// The old secret is taken beside the new one as long as the settings say, so the service moves over before it is refused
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
	return &webhooksv1.SaveResponse{Hook: s.record(ctx, cfg, rotated), Secret: secret}, nil
}

// Client that posts a test event to the listener of this computer, never through a proxy
var testClient = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: httpx.Dial}}

// Sends the webhook a test event signed as a sender of its scheme signs: to the listener when an icebath holds it, otherwise straight to
// the icebath that runs the profile, otherwise to this one
func (s service) Test(ctx context.Context, request *webhooksv1.TestRequest) (*webhooksv1.TestResponse, error) {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := normalName(request.GetName())
	hooks, err := s.hooks.routes(ctx, cfg)
	if err != nil {
		return nil, err
	}
	hook := hooks[name]
	if hook == nil {
		return nil, invalid(fmt.Errorf("There is no webhook %s.", name))
	}
	payload := strings.TrimSpace(request.GetPayload())
	if payload == "" {
		payload = `{"test": true, "event_type": "test", "message": "A test event from icebath"}`
	}
	if !json.Valid([]byte(payload)) {
		return nil, invalid(errors.New("The test event must be JSON, such as {\"action\": \"opened\"}."))
	}
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set(icebathEvent, cmp.Or(strings.TrimSpace(request.GetEvent()), "test"))
	header.Set(icebathDelivery, "test-"+strs.Random(8))
	header.Set("User-Agent", "icebath-test")
	if !hook.Unsigned {
		// Signed as a sender of the scheme the webhook takes signs, icebath's own for any
		hooksig.Sign(hook.Scheme, header, []byte(payload), hook.Secret, time.Now())
	}
	if listening, _, address, written, _ := s.hooks.standing(); listening {
		// Sent where the listener listens, and said where the settings write that it does
		target, shown := "http://"+reachable(address)+path(cfg.Profile(), name), "http://"+reachable(written)+path(cfg.Profile(), name)
		post, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader([]byte(payload)))
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, fmt.Sprintf("The test could not be sent to %s: %v.", shown,
				httpx.Unaddressed(err)))
		}
		post.Header = header
		response, err := testClient.Do(post)
		if err != nil {
			return nil, connect.NewError(connect.CodeUnavailable, fmt.Sprintf("The listener did not answer at %s: %v.", shown,
				httpx.Unaddressed(err)))
		}
		defer response.Body.Close()
		reply := map[string]any{}
		json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&reply)
		return &webhooksv1.TestResponse{Status: int32(response.StatusCode), Answer: said(reply),
			Note: "Sent to the listener at " + shown + "."}, nil
	}
	status, reply := s.hooks.route(ctx, cfg, name, header, []byte(payload), true)
	return &webhooksv1.TestResponse{Status: int32(status), Answer: said(reply),
		Note: "No icebath listens now, so the test went straight to the webhook."}, nil
}

// What a webhook answered, in words
func said(reply map[string]any) string {
	status, _ := reply["status"].(string)
	reason, _ := reply["reason"].(string)
	switch {
	case status == "" && reason == "":
		return "It did not answer."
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
	received, err := journalOf(cfg).list(normalName(request.GetName()))
	if err != nil {
		return nil, err
	}
	response := &webhooksv1.DeliveriesResponse{}
	for _, r := range received {
		response.Deliveries = append(response.Deliveries, &webhooksv1.Delivery{Id: r.ID, Hook: r.Hook, Event: r.Event, At: timestamppb.New(r.At),
			Status: r.Status, Reason: r.Reason, Run: r.Run, Code: int32(r.Code), Scheme: r.Scheme, Previous: r.Previous})
	}
	return response, nil
}
