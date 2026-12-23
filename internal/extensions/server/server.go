// Package server serves the extensions of a profile over RPC (ExtensionService and WidgetService) and runs /extensions and the slash
// commands that open widgets.
package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorserver "github.com/lotekrelay/icebath/v2/internal/doctor/server"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
)

type service struct {
	host   *extensions.Extensions
	config *config.Config
	// Answers to the requests that carried a request ID, one store for each call that takes one
	inspected server.Receipts[*extensionsv1.Review]
	reviewed  server.Receipts[*extensionsv1.Review]
	installed server.Receipts[*extensionsv1.InstallResponse]
	turned    server.Receipts[*extensionsv1.TurnResponse]
	removed   server.Receipts[*extensionsv1.RemoveResponse]
	restarted server.Receipts[*extensionsv1.RestartResponse]
	shown     server.Receipts[*extensionsv1.PackReview]
	packed    server.Receipts[*extensionsv1.InstallPackResponse]
	unpacked  server.Receipts[*extensionsv1.RemovePackResponse]
	moved     server.Receipts[*extensionsv1.UpdateAllResponse]
	completed server.Receipts[*extensionsv1.CompleteSignInResponse]
}

// Register mounts the extension RPC service and returns a Verbs handler for slash commands.
func Register(srv *server.Server, cfg *config.Config, host *extensions.Extensions, dr *doctor.Doctor, words *doctorserver.Verbs) *Verbs {
	s := &service{host: host, config: cfg}
	srv.Register(s)
	return &Verbs{service: s, checks: dr, doctor: words}
}

func (s *service) Mount(services *connect.Server) {
	extensionsv1connect.RegisterExtensionServiceHandler(services, s)
	extensionsv1connect.RegisterWidgetServiceHandler(services, &widgetService{host: s.host, config: s.config})
}

// Offers advertises optional extension capabilities supported by this server.
func (s *service) Offers() server.Offers {
	return server.Offers{
		Features: []string{
			WidgetsFeature,
			"extension_signin_remote",
			"extension_events_ready",
		},
	}
}

// Guards restricts extension mutations, pack changes, project approvals, idle task toggles, and OAuth sign-in actions to callers
// permitted to lower protections.
func (s *service) Guards() map[string]string {
	return map[string]string{
		extensionsv1connect.ExtensionServiceInstallProcedure:           server.CanLower,
		extensionsv1connect.ExtensionServiceUpdateProcedure:            server.CanLower,
		extensionsv1connect.ExtensionServiceUpdateAllProcedure:         server.CanLower,
		extensionsv1connect.ExtensionServiceTurnProcedure:              server.CanLower,
		extensionsv1connect.ExtensionServiceRemoveProcedure:            server.CanLower,
		extensionsv1connect.ExtensionServiceRestartProcedure:           server.CanLower,
		extensionsv1connect.ExtensionServiceInstallPackProcedure:       server.CanLower,
		extensionsv1connect.ExtensionServiceExportPackProcedure:        server.CanLower,
		extensionsv1connect.ExtensionServiceRemovePackProcedure:        server.CanLower,
		extensionsv1connect.ExtensionServiceAllowProjectProcedure:      server.CanLower,
		extensionsv1connect.ExtensionServiceTurnProjectProcedure:       server.CanLower,
		extensionsv1connect.ExtensionServiceForgetProjectProcedure:     server.CanLower,
		extensionsv1connect.ExtensionServiceSetProjectSettingProcedure: server.CanLower,
		extensionsv1connect.ExtensionServicePauseIdleTaskProcedure:     server.CanLower,
		extensionsv1connect.ExtensionServiceSignInProcedure:            server.CanLower,
		extensionsv1connect.ExtensionServiceCompleteSignInProcedure:    server.CanLower,
		extensionsv1connect.ExtensionServiceCancelSignInProcedure:      server.CanLower,
		extensionsv1connect.ExtensionServiceRefreshSignInProcedure:     server.CanLower,
		extensionsv1connect.ExtensionServiceSignOutProcedure:           server.CanLower,
	}
}

// failed translates extension and wire errors into Connect RPC errors.
func failed(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if answered, ok := errors.AsType[*wire.Error](err); ok {
		switch answered.Code {
		case protocolv1.Code_CODE_DENIED:
			return connect.NewError(connect.CodePermissionDenied, err.Error())
		case protocolv1.Code_CODE_UNKNOWN:
			return connect.NewError(connect.CodeNotFound, err.Error())
		}
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// whose names whose request it is and what it acts on, for the request IDs a server.Receipts keeps: cfg's profile, then names.
func whose(cfg *config.Config, names ...string) string {
	return strings.Join(append([]string{cfg.Profile()}, names...), "\x00")
}

// lasting returns the context the work of a request runs under: ctx, or for a request that carries the request ID id, ctx without its
// cancellation, so the first request finishes what it started after its connection dropped and the request sent again reads its answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

func (s *service) List(ctx context.Context, request *extensionsv1.ListRequest) (*extensionsv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.list(cfg), nil
}

// list builds the extension list and safe-mode flag for cfg, ordered by title without regard to case, then by name.
func (s *service) list(cfg *config.Config) *extensionsv1.ListResponse {
	updates := s.host.Updates(cfg)
	response := &extensionsv1.ListResponse{Safe: extensions.Safe(cfg)}
	for _, e := range s.host.Installed(cfg) {
		response.Extensions = append(response.Extensions, s.extension(cfg, e, updates))
	}
	slices.SortStableFunc(response.Extensions, func(a, b *extensionsv1.Extension) int {
		return cmp.Or(strings.Compare(strings.ToLower(a.GetTitle()), strings.ToLower(b.GetTitle())), strings.Compare(a.GetName(), b.GetName()))
	})
	return response
}

// Watch streams the profile extension list initially and whenever extension state or the profile's settings change until the client
// disconnects (a setting or a keys file value decides whether an extension is on and what it still needs). A list equal to the last
// one sent is not sent again.
func (s *service) Watch(ctx context.Context, request *extensionsv1.WatchRequest, out extensionsv1connect.ExtensionServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	changes, stop := following(s.host, cfg)
	defer stop()
	var sent *extensionsv1.ListResponse
	for {
		if listed := s.list(cfg); sent == nil || !proto.Equal(listed, sent) {
			if err := out.Send(listed); err != nil {
				return err
			}
			sent = listed
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changes:
		}
	}
}

// following returns a channel that holds one signal after any extension change of cfg's profile or any change of its settings files,
// and the function that stops listening.
func following(host *extensions.Extensions, cfg *config.Config) (<-chan struct{}, func()) {
	changes := make(chan struct{}, 1)
	signal := func() {
		select {
		case changes <- struct{}{}:
		default:
		}
	}
	stopListening := host.Listen(func(changed string) {
		if changed == cfg.Profile() {
			signal()
		}
	})
	stopFollowing := cfg.Follow(signal)
	return changes, func() {
		stopFollowing()
		stopListening()
	}
}

// extension converts an internal Extension into the protobuf representation, with how it stands among the extensions of cfg's
// profile.
func (s *service) extension(cfg *config.Config, e *extensions.Extension, updates map[string]extensions.Available) *extensionsv1.Extension {
	out := &extensionsv1.Extension{Name: e.Name, Title: e.Title(), On: e.On, Problem: e.Problem, Source: e.Record.Source, Url: e.Record.URL,
		Ref: e.Record.Ref, Commit: e.Record.Commit, Installed: stamp(e.Record.Installed), Updated: stamp(e.Record.Updated),
		Packs: s.host.PacksOf(cfg, e.Name)}
	if available, ok := updates[e.Name]; ok {
		out.Update = update(available)
	}
	if m := e.Manifest; m != nil {
		out.Version, out.Description, out.Runtime, out.Author, out.Homepage = m.Version, m.Description, m.Runtime, string(m.Author), m.Homepage
		out.License, out.Tags, out.Works, out.Portable, out.Grants = m.License, m.Tags, m.Works, m.Portable, s.host.Allows(m)
		if e.Configurable() || len(s.host.Allowances(e)) > 0 {
			out.Settings = extensionsconfig.Section(e.Name)
		}
		for _, spec := range m.Needs {
			if _, set := cfg.LookupEnv(spec.Name); !set {
				out.Missing = append(out.Missing, spec.Name)
			}
		}
	}
	guest, running := s.host.Runs(cfg.Profile(), e.Name)
	out.Running = running
	out.Adds = s.adds(e, guest)
	if !running && e.On && e.Manifest != nil && e.Manifest.Code() {
		for _, known := range s.host.Known(cfg.Profile()) {
			if known.Extension().Name == e.Name && known.Failed() != nil {
				out.Failed = known.Failed().Error()
			}
		}
	}
	out.Standing = extensions.Standing(out, extensions.Safe(cfg))
	out.StandingLabel, out.Severity = extensions.Label(out.Standing), extensions.SeverityOf(out.Standing)
	return out
}

// adds collects the features provided by an extension from live registrations or its manifest.
func (s *service) adds(e *extensions.Extension, guest *extensions.Guest) []*extensionsv1.Adds {
	var out []*extensionsv1.Adds
	add := func(noun string, slash bool, names ...string) {
		if len(names) == 0 {
			return
		}
		at := slices.IndexFunc(out, func(a *extensionsv1.Adds) bool { return a.GetNoun() == noun })
		if at < 0 {
			out = append(out, &extensionsv1.Adds{Noun: noun, Slash: slash})
			at = len(out) - 1
		}
		for _, name := range names {
			if !slices.Contains(out[at].Names, name) {
				out[at].Names = append(out[at].Names, name)
			}
		}
	}
	if guest != nil {
		kinds := map[string]extensions.Kind{}
		for _, kind := range s.host.Kinds() {
			kinds[kind.Name()] = kind
		}
		for _, registration := range guest.Registrations() {
			if kind, ok := kinds[string(registration.GetSpec().MessageName())]; ok {
				add(kind.Noun, kind.Slash, registration.GetKey())
			}
		}
	} else if m := e.Manifest; m != nil {
		add("tool", false, m.Adds.Tools...)
		add("hook", false, m.Adds.Hooks...)
	}
	if m := e.Manifest; m != nil {
		for _, command := range m.Commands {
			add("command", true, command.Name)
		}
		for _, job := range m.Jobs {
			add("scheduled job", false, cmp.Or(job.Title, job.Name))
		}
		add("skill folder", false, m.Skills...)
		add("language pack", false, m.Locales...)
		add("MCP server", false, slices.Sorted(maps.Keys(m.Servers))...)
	}
	return out
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

func update(available extensions.Available) *extensionsv1.Available {
	return &extensionsv1.Available{From: available.From, To: available.To, Checked: stamp(available.Checked)}
}

func (s *service) Catalog(ctx context.Context, request *extensionsv1.CatalogRequest) (*extensionsv1.CatalogResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	entries, removed, readErr := s.host.Offered(ctx, cfg, request.GetFresh())
	response := &extensionsv1.CatalogResponse{}
	if readErr != nil {
		response.Error = readErr.Error()
	}
	for _, e := range extensions.ByShelf(entries) {
		response.Entries = append(response.Entries, &extensionsv1.Entry{Name: e.Name, Title: cmp.Or(e.Title, e.Name), Description: e.Description,
			Category: e.Category, Tier: e.Tier, Version: e.Version, Repo: e.Repo, Docs: e.Docs, Tools: e.Tools, Hooks: e.Hooks, Needs: e.Needs,
			Issues: e.Issues, Problem: e.Problem(), Installed: s.host.Has(cfg, e.Name), Default: e.Default, Tags: e.Tags, License: e.License,
			Platforms: e.Platforms, Onboarding: e.Onboarding, Disclosure: e.Disclosure()})
	}
	for _, r := range removed {
		response.Removed = append(response.Removed, &extensionsv1.Removed{Name: r.Name, Reason: r.Reason, Date: r.Date})
	}
	return response, nil
}

func review(r *extensions.Review) *extensionsv1.Review {
	m := r.Manifest
	out := &extensionsv1.Review{Token: r.Token, Name: m.Name, Title: cmp.Or(m.Title, m.Name), Version: m.Version, Description: m.Description,
		Runtime: m.Runtime, Source: r.Record.Source, Url: r.Record.URL, Commit: r.Record.Commit, Grants: r.Grants, Widened: r.Widened,
		Replaces: r.Replaces != nil, Report: r.Report, Dangerous: r.Dangerous, Caution: r.Caution, Notes: r.Notes, Builds: r.Builds,
		Author: string(m.Author), License: m.License, Tags: m.Tags, Works: m.Works, Portable: m.Portable, Tier: r.Record.Tier}
	if r.Replaces != nil && r.Replaces.Manifest != nil {
		out.ReplacedVersion = r.Replaces.Manifest.Version
	}
	for _, spec := range r.Missing {
		out.Missing = append(out.Missing, &extensionsv1.Need{Name: spec.Name, Description: spec.About, Url: spec.URL, Secret: spec.Hidden()})
	}
	return out
}

func (s *service) Inspect(ctx context.Context, request *extensionsv1.InspectRequest) (*extensionsv1.Review, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.inspected.Once(ctx, whose(cfg, request.GetSource(), request.GetRef()), id, func() (*extensionsv1.Review, error) {
		r, err := s.host.Inspect(lasting(ctx, id), cfg, request.GetSource(), request.GetRef())
		if err != nil {
			return nil, failed(err)
		}
		return review(r), nil
	})
}

func (s *service) Update(ctx context.Context, request *extensionsv1.UpdateRequest) (*extensionsv1.Review, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.reviewed.Once(ctx, whose(cfg, request.GetName()), id, func() (*extensionsv1.Review, error) {
		r, err := s.host.Update(lasting(ctx, id), cfg, request.GetName())
		if err != nil {
			return nil, failed(err)
		}
		return review(r), nil
	})
}

func (s *service) Install(ctx context.Context, request *extensionsv1.InstallRequest) (*extensionsv1.InstallResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.installed.Once(ctx, whose(cfg, request.GetToken()), id, func() (*extensionsv1.InstallResponse, error) {
		work := lasting(ctx, id)
		e, err := s.host.Install(work, cfg, request.GetToken(), request.GetValues(), request.GetAnyway())
		if err != nil {
			return nil, failed(err)
		}
		return &extensionsv1.InstallResponse{Extension: s.extension(cfg, e, s.host.Updates(cfg)),
			Activation: activation(s.host.Activate(work, cfg, e.Name))}, nil
	})
}

func (s *service) Cancel(ctx context.Context, request *extensionsv1.CancelRequest) (*extensionsv1.CancelResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	s.host.Cancel(cfg, request.GetToken())
	return &extensionsv1.CancelResponse{}, nil
}

func (s *service) Turn(ctx context.Context, request *extensionsv1.TurnRequest) (*extensionsv1.TurnResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.turned.Once(ctx, whose(cfg, request.GetName()), id, func() (*extensionsv1.TurnResponse, error) {
		if _, ok := s.host.Extension(cfg, request.GetName()); !ok {
			return nil, connect.NewError(connect.CodeNotFound, "Extension "+request.GetName()+" not found.")
		}
		if err := s.host.Turn(cfg, request.GetName(), request.GetOn()); err != nil {
			return nil, failed(err)
		}
		if !request.GetOn() {
			return &extensionsv1.TurnResponse{}, nil
		}
		return &extensionsv1.TurnResponse{Activation: activation(s.host.Activate(lasting(ctx, id), cfg, request.GetName()))}, nil
	})
}

func (s *service) Remove(ctx context.Context, request *extensionsv1.RemoveRequest) (*extensionsv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.removed.Once(ctx, whose(cfg, request.GetName()), request.GetRequestId(), func() (*extensionsv1.RemoveResponse, error) {
		if err := s.host.Remove(cfg, request.GetName(), request.GetPurge()); err != nil {
			return nil, failed(err)
		}
		return &extensionsv1.RemoveResponse{}, nil
	})
}

func (s *service) Verify(ctx context.Context, request *extensionsv1.VerifyRequest) (*extensionsv1.VerifyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	ok, reason, err := s.host.Check(cfg, request.GetName())
	if err != nil {
		return nil, failed(err)
	}
	return &extensionsv1.VerifyResponse{Ok: ok, Reason: reason}, nil
}

func (s *service) CheckUpdates(ctx context.Context, request *extensionsv1.CheckUpdatesRequest) (*extensionsv1.CheckUpdatesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	found, checkErr := s.host.CheckUpdates(ctx, cfg)
	response := &extensionsv1.CheckUpdatesResponse{}
	for _, name := range slices.Sorted(maps.Keys(found)) {
		response.Updates = append(response.Updates, &extensionsv1.Update{Name: name, Available: update(found[name])})
	}
	if checkErr != nil {
		response.Error = checkErr.Error()
	}
	return response, nil
}

func (s *service) Restart(ctx context.Context, request *extensionsv1.RestartRequest) (*extensionsv1.RestartResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.restarted.Once(ctx, whose(cfg, request.GetName()), request.GetRequestId(), func() (*extensionsv1.RestartResponse, error) {
		if err := s.host.Restart(cfg, request.GetName()); err != nil {
			return nil, failed(err)
		}
		return &extensionsv1.RestartResponse{}, nil
	})
}
