// Connect service of the extensions host, through which the terminal app manages the extensions of each profile on the machine the server
// runs on
package server

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	doctorserver "github.com/nickheyer/icebath/v2/internal/doctor/server"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
)

type service struct {
	host   *extensions.Extensions
	config *config.Config
}

// Mounts the service of the extensions, and answers the verbs /extensions runs on it, its doctor run through the doctor and its words
func Register(srv *server.Server, cfg *config.Config, host *extensions.Extensions, dr *doctor.Doctor, words *doctorserver.Verbs) *Verbs {
	s := &service{host: host, config: cfg}
	srv.Register(s)
	return &Verbs{service: s, checks: dr, doctor: words}
}

func (s *service) Mount(services *connect.Server) {
	extensionsv1connect.RegisterExtensionServiceHandler(services, s)
}

// A failure the user reads as it is, coded as an extension answered it when one did: refused by what its manifest grants or by the
// extension, asked for what it does not have, otherwise failed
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

func (s *service) List(ctx context.Context, request *extensionsv1.ListRequest) (*extensionsv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.list(cfg), nil
}

// Every extension of the profile with how it stands, and whether the profile runs in safe mode
func (s *service) list(cfg *config.Config) *extensionsv1.ListResponse {
	updates := s.host.Updates(cfg)
	response := &extensionsv1.ListResponse{Safe: extensions.Safe(cfg)}
	for _, e := range s.host.Installed(cfg) {
		response.Extensions = append(response.Extensions, s.extension(cfg, e, updates))
	}
	return response
}

// Sends the extensions of the profile as List reads them, then again each time how they stand changed, a burst of changes sent once,
// until the caller goes
func (s *service) Watch(ctx context.Context, request *extensionsv1.WatchRequest, out extensionsv1connect.ExtensionServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	changes := make(chan struct{}, 1)
	stop := s.host.Listen(func(profile string) {
		if profile != cfg.Profile() {
			return
		}
		select {
		case changes <- struct{}{}:
		default:
		}
	})
	defer stop()
	for {
		if err := out.Send(s.list(cfg)); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changes:
		}
	}
}

// An extension as the app shows it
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
	return out
}

// What an extension adds by kind: what its code registered while it runs, otherwise what its manifest says it adds, with what it ships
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
		add("style", false, m.Styles...)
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
	for _, e := range entries {
		response.Entries = append(response.Entries, &extensionsv1.Entry{Name: e.Name, Title: cmp.Or(e.Title, e.Name), Description: e.Description,
			Category: e.Category, Tier: e.Tier, Version: e.Version, Repo: e.Repo, Docs: e.Docs, Tools: e.Tools, Hooks: e.Hooks, Needs: e.Needs,
			Issues: e.Issues, Problem: e.Problem(), Installed: s.host.Has(cfg, e.Name), Default: e.Default, Tags: e.Tags, License: e.License})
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
	r, err := s.host.Inspect(ctx, cfg, request.GetSource(), request.GetRef())
	if err != nil {
		return nil, failed(err)
	}
	return review(r), nil
}

func (s *service) Update(ctx context.Context, request *extensionsv1.UpdateRequest) (*extensionsv1.Review, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	r, err := s.host.Update(ctx, cfg, request.GetName())
	if err != nil {
		return nil, failed(err)
	}
	return review(r), nil
}

func (s *service) Install(ctx context.Context, request *extensionsv1.InstallRequest) (*extensionsv1.InstallResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	e, err := s.host.Install(ctx, cfg, request.GetToken(), request.GetValues(), request.GetAnyway())
	if err != nil {
		return nil, failed(err)
	}
	return &extensionsv1.InstallResponse{Extension: s.extension(cfg, e, s.host.Updates(cfg))}, nil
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
	if _, ok := s.host.Extension(cfg, request.GetName()); !ok {
		return nil, connect.NewError(connect.CodeNotFound, "No extension is called "+request.GetName()+".")
	}
	return &extensionsv1.TurnResponse{}, failed(s.host.Turn(cfg, request.GetName(), request.GetOn()))
}

func (s *service) Remove(ctx context.Context, request *extensionsv1.RemoveRequest) (*extensionsv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &extensionsv1.RemoveResponse{}, failed(s.host.Remove(cfg, request.GetName(), request.GetPurge()))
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
	return &extensionsv1.RestartResponse{}, failed(s.host.Restart(cfg, request.GetName()))
}

func (s *service) Widgets(ctx context.Context, request *extensionsv1.WidgetsRequest) (*extensionsv1.WidgetsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &extensionsv1.WidgetsResponse{}
	// The widgets of icebath's own come first, under its name, drawn by the same model as an extension's (builtin.go)
	for _, widget := range s.host.Builtins(cfg) {
		response.Widgets = append(response.Widgets, &extensionsv1.Widget{Extension: extensions.Itself, Spec: widget.Spec, Key: widget.Spec.GetId()})
	}
	// An extension still starting at its start limit is answered as it stands. The shelf hears through Watch once it started and reads
	// again
	for _, guest := range s.host.Settled(ctx, cfg) {
		for _, item := range extensions.Specs[protocolv1.Widget](guest) {
			// Its id is its slash command, so one whose id is no word of its own could never be opened
			if !callable(item.Spec.GetId()) {
				continue
			}
			response.Widgets = append(response.Widgets, &extensionsv1.Widget{Extension: guest.Extension().Name, Spec: item.Spec, Key: item.Key})
		}
	}
	return response, nil
}

// Whether a widget's id can be a slash command: one word of printable characters with no slash
func callable(id string) bool {
	return id != "" && !strings.ContainsFunc(id, func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) || r == '/' })
}

// Asks the widget an extension of the profile registered under the key, the answer read into result
func (s *service) widget(ctx context.Context, profile, extension, key string, request, result proto.Message) error {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return err
	}
	// A widget of icebath's own answers here, as an extension's code answers in its guest
	if extension == extensions.Itself {
		widget, ok := s.host.Builtin(cfg, key)
		if !ok {
			return connect.NewError(connect.CodeNotFound, "icebath has no widget "+key+".")
		}
		answer, err := widget.Serve(ctx, cfg, request)
		if err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
		}
		if answer == nil || extensions.KindOf(answer) != extensions.KindOf(result) {
			return connect.NewError(connect.CodeInternal, "icebath's widget "+key+" answered in a form the app can't read.")
		}
		proto.Merge(result, answer)
		return nil
	}
	guest, ok := s.host.Guest(cfg, extension)
	if !ok {
		return connect.NewError(connect.CodeUnavailable, extension+" is not running.")
	}
	return failed(guest.Call(ctx, extensions.KindOf(&protocolv1.Widget{}), key, request, result, 0))
}

func (s *service) OpenWidget(ctx context.Context, request *extensionsv1.OpenWidgetRequest) (*extensionsv1.OpenWidgetResponse, error) {
	state := &protocolv1.WidgetState{}
	if err := s.widget(ctx, request.GetProfile(), request.GetExtension(), request.GetId(), &protocolv1.WidgetOpen{Argument: request.GetArgument()},
		state); err != nil {
		return nil, err
	}
	return &extensionsv1.OpenWidgetResponse{State: state}, nil
}

func (s *service) PressWidget(ctx context.Context, request *extensionsv1.PressWidgetRequest) (*extensionsv1.PressWidgetResponse, error) {
	state := &protocolv1.WidgetState{}
	if err := s.widget(ctx, request.GetProfile(), request.GetExtension(), request.GetId(),
		&protocolv1.WidgetInput{State: request.GetState(), Key: request.GetKey()}, state); err != nil {
		return nil, err
	}
	return &extensionsv1.PressWidgetResponse{State: state}, nil
}

func (s *service) TickWidget(ctx context.Context, request *extensionsv1.TickWidgetRequest) (*extensionsv1.TickWidgetResponse, error) {
	state := &protocolv1.WidgetState{}
	if err := s.widget(ctx, request.GetProfile(), request.GetExtension(), request.GetId(), &protocolv1.WidgetTick{State: request.GetState()},
		state); err != nil {
		return nil, err
	}
	return &extensionsv1.TickWidgetResponse{State: state}, nil
}

func (s *service) RenderWidget(ctx context.Context, request *extensionsv1.RenderWidgetRequest) (*extensionsv1.RenderWidgetResponse, error) {
	view := &protocolv1.WidgetView{}
	if err := s.widget(ctx, request.GetProfile(), request.GetExtension(), request.GetId(),
		&protocolv1.WidgetRender{State: request.GetState(), Cols: request.GetCols(), Rows: request.GetRows()}, view); err != nil {
		return nil, err
	}
	return &extensionsv1.RenderWidgetResponse{View: view}, nil
}

// Styles the extensions of the profile that are on ship, each with the extension it comes with and the text of its file
func (s *service) Skins(ctx context.Context, request *extensionsv1.SkinsRequest) (*extensionsv1.SkinsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &extensionsv1.SkinsResponse{}
	for _, style := range s.host.Styles(cfg) {
		response.Skins = append(response.Skins, &extensionsv1.Skin{Extension: style.Extension, Name: style.Name, Data: string(style.Data)})
	}
	return response, nil
}
