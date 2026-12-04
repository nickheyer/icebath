package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/nickheyer/icebath/v2/internal/server"
	nemorelayv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
)

// Longest a switch or an install of the runtime may take, a source build on a slow machine included
const switchLimit = 90 * time.Minute

type service struct {
	config   *config.Config
	runtimes *runtimes.Runtimes
}

// The NeMo Relay service, the guard that runs a switch of it written in the settings as /nemorelay runs it, and those that start the
// runtime of a profile again once the plugins it reads changed, so a plugin kept off leaves at once
func Register(registry *server.Registry, cfg *config.Config, rt *runtimes.Runtimes) {
	s := &service{config: cfg, runtimes: rt}
	registry.Register(s)
	cfg.Guard(nemorelayconfig.Enabled, config.Guard{Write: s.guard})
	cfg.Guard(nemorelayconfig.Off, config.Guard{Write: s.applied})
	cfg.Guard(nemorelayconfig.PluginsFile, config.Guard{Write: s.applied})
}

// Writes a setting the plugins are read by, then starts the runtime of the profile again with it when it runs
func (s *service) applied(cfg *config.Config, key string, value any) (bool, error) {
	if err := cfg.Set(key, value); err != nil {
		return true, err
	}
	go s.runtimes.Apply(context.Background(), cfg.In(cfg.Profile()))
	return true, nil
}

func (s *service) Mount(services *connect.Server) {
	nemorelayv1connect.RegisterNemoRelayServiceHandler(services, s)
}

// A switch written in the settings runs as /nemorelay on or off runs it, its runtime installed first. One written as a reference to a
// variable switches as the variable says and is kept as it is written
func (s *service) guard(cfg *config.Config, key string, value any) (bool, error) {
	on := cast.ToBool(cfg.Expanded(value))
	ctx, cancel := context.WithTimeout(context.Background(), switchLimit)
	defer cancel()
	if err := s.runtimes.Switch(ctx, cfg, on, nil); err != nil {
		return true, err
	}
	if text, ok := value.(string); ok && config.Referencing(text) {
		return true, cfg.Set(key, text)
	}
	return true, nil
}

func stamp(at time.Time) *timestamppb.Timestamp {
	if at.IsZero() {
		return nil
	}
	return timestamppb.New(at)
}

// Words of how the runtime's Python set stands
var standings = map[packages.Standing]string{packages.Absent: "absent", packages.Current: "current", packages.Outdated: "outdated",
	packages.Broken: "broken", packages.Unsupported: "unsupported"}

// The plugins of an activation or a reading of the file as the runtime holds them, each component by its kind and each dynamic plugin by
// its id, those kept off for the profile among them
func Plugins(held []bridge.Held, off []string) []*nemorelayv1.Plugin {
	var out []*nemorelayv1.Plugin
	for _, plugin := range held {
		out = append(out, &nemorelayv1.Plugin{Name: plugin.Name, Kind: plugin.Kind, Dynamic: plugin.Dynamic, Failure: plugin.Failure,
			State: plugin.State, On: plugin.State == bridge.HeldLoaded || plugin.State == bridge.HeldRefused,
			KeptOff: slices.Contains(off, plugin.Name)})
	}
	return out
}

// How NeMo Relay stands for the profile, as the screens show it
func (s *service) standing(ctx context.Context, cfg *config.Config) *nemorelayv1.Standing {
	installed, unsupported := s.runtimes.Installed()
	out := &nemorelayv1.Standing{On: runtimes.On(cfg), Installed: standings[installed], Unsupported: unsupported, PluginsFile: runtimes.PluginsFile(cfg),
		Phase: string(runtimes.Stopped)}
	h := s.runtimes.Host(cfg.Profile())
	if h == nil {
		return out
	}
	standing := h.Standing()
	counts := standing.Counts
	out.Phase, out.Why, out.Since, out.Pid = string(standing.Phase), standing.Why, stamp(standing.Since), int32(standing.PID)
	out.Relay, out.Python, out.Sessions, out.NextStart = standing.Relay, standing.Python, int32(standing.Sessions), stamp(standing.NextStart)
	out.PluginsState, out.PluginsSaid = standing.Plugins.State, runtimes.Plugged(standing.Plugins)
	out.Plugins = Plugins(standing.Plugins.Plugins, cfg.GetStringSlice(nemorelayconfig.Off))
	out.RestartNeeded = standing.Stale
	out.ConfigPaths = standing.Plugins.Report.Paths
	out.Counts = &nemorelayv1.Counts{Starts: int32(counts.Starts), Exits: int32(counts.Exits), Tools: int32(counts.Tools), Models: int32(counts.Models),
		Streams: int32(counts.Streams), Refusals: int32(counts.Refusals), Fallbacks: int32(counts.Fallbacks), Lost: int32(counts.Lost)}
	for _, failure := range standing.Failures {
		out.Failures = append(out.Failures, &nemorelayv1.Failure{At: stamp(failure.At), What: failure.What})
	}
	if seen, ok := s.runtimes.Seen(ctx, cfg); ok {
		out.EventCounts = map[string]int32{}
		for kind, count := range seen.Counts {
			out.EventCounts[kind] = int32(count)
		}
		for _, event := range seen.Events {
			out.Events = append(out.Events, &nemorelayv1.Event{Kind: event.Kind, Name: event.Name, Category: event.Category, At: event.At})
		}
	}
	return out
}

func refuse(err error) error {
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) Status(ctx context.Context, request *nemorelayv1.ProfileRequest) (*nemorelayv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &nemorelayv1.StatusResponse{Standing: s.standing(ctx, cfg)}, nil
}

// Each step of the switch said as it happens, the last event done with whether it went
func (s *service) Switch(ctx context.Context, request *nemorelayv1.SwitchRequest, out nemorelayv1connect.NemoRelayServiceSwitchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	return s.steps(ctx, cfg, out.Send, func(ctx context.Context, say func(line string)) error {
		return s.runtimes.Switch(ctx, cfg, request.GetOn(), say)
	})
}

func (s *service) Reinstall(ctx context.Context, request *nemorelayv1.ProfileRequest, out nemorelayv1connect.NemoRelayServiceReinstallServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	return s.steps(ctx, cfg, out.Send, func(ctx context.Context, say func(line string)) error {
		if err := s.runtimes.Reinstall(ctx, cfg, say); err != nil {
			return err
		}
		say("Installed the NeMo Relay runtime again.")
		return nil
	})
}

// Runs the work with each line it says sent as it is said, then the end with how NeMo Relay stands
func (s *service) steps(ctx context.Context, cfg *config.Config, send func(*nemorelayv1.SwitchEvent) error,
	work func(ctx context.Context, say func(line string)) error) error {
	ctx, cancel := context.WithTimeout(ctx, switchLimit)
	defer cancel()
	say := func(line string) {
		send(&nemorelayv1.SwitchEvent{Line: line})
	}
	err := work(ctx, say)
	end := &nemorelayv1.SwitchEvent{Done: true, Ok: err == nil, Standing: s.standing(ctx, cfg)}
	if err != nil {
		end.Line = err.Error()
	}
	return send(end)
}

// The profile's plugins file and what NeMo Relay found of it, read by the runtime while Relay is on
func (s *service) Plugins(ctx context.Context, request *nemorelayv1.ProfileRequest) (*nemorelayv1.PluginsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	text, err := runtimes.Text(cfg)
	out := &nemorelayv1.PluginsResponse{File: runtimes.PluginsFile(cfg), Text: text, Exists: err == nil && text != ""}
	if err != nil {
		out.Failure = err.Error()
		return out, nil
	}
	if !runtimes.On(cfg) {
		return out, nil
	}
	validated, err := s.runtimes.Validate(ctx, cfg, nil)
	if err != nil {
		out.Failure = err.Error()
		return out, nil
	}
	read(out, validated, cfg)
	return out, nil
}

// What NeMo Relay found of a reading of the plugins
func read(out *nemorelayv1.PluginsResponse, validated bridge.Validated, cfg *config.Config) {
	out.Managed = validated.Managed
	out.Plugins = Plugins(validated.Plugins, cfg.GetStringSlice(nemorelayconfig.Off))
	for _, d := range validated.Report.Config.Diagnostics {
		out.Diagnostics = append(out.Diagnostics, &nemorelayv1.Diagnostic{Level: d.Level, Code: d.Code, Message: d.Message, Component: d.Component,
			Field: d.Field})
	}
}

func (s *service) Save(ctx context.Context, request *nemorelayv1.SaveRequest) (*nemorelayv1.PluginsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	text := request.GetText()
	out := &nemorelayv1.PluginsResponse{File: runtimes.PluginsFile(cfg), Text: text, Exists: true}
	if request.GetCheck() {
		validated, err := s.runtimes.Validate(ctx, cfg, &text)
		if err != nil {
			out.Failure = err.Error()
			return out, nil
		}
		read(out, validated, cfg)
		return out, nil
	}
	validated, err := s.runtimes.Save(ctx, cfg, text)
	read(out, validated, cfg)
	if err != nil {
		out.Failure = err.Error()
		return out, nil
	}
	out.Saved = true
	return out, nil
}

func (s *service) Keep(ctx context.Context, request *nemorelayv1.KeepRequest) (*nemorelayv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := runtimes.Keep(cfg, request.GetKind(), request.GetOff()); err != nil {
		return nil, refuse(err)
	}
	return &nemorelayv1.StatusResponse{Standing: s.standing(ctx, cfg)}, nil
}

func (s *service) Restart(ctx context.Context, request *nemorelayv1.ProfileRequest) (*nemorelayv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	h := s.runtimes.Of(cfg)
	if h == nil {
		return nil, refuse(errors.New("NeMo Relay is off for this profile. Turn it on with /nemorelay on."))
	}
	if err := h.Restart(ctx); err != nil {
		return nil, refuse(err)
	}
	return &nemorelayv1.StatusResponse{Standing: s.standing(ctx, cfg)}, nil
}

func (s *service) Log(ctx context.Context, request *nemorelayv1.LogRequest) (*nemorelayv1.LogResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	lines := int(request.GetLines())
	if lines <= 0 {
		lines = 200
	}
	path, text, err := runtimes.Log(cfg, lines)
	if err != nil {
		return nil, refuse(err)
	}
	return &nemorelayv1.LogResponse{Path: path, Text: strings.TrimRight(text, "\n")}, nil
}
