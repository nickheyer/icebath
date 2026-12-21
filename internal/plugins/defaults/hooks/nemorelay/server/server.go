package server

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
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

// switchLimit is the maximum time allowed for enabling or installing the runtime, including source builds.
const switchLimit = 90 * time.Minute

type service struct {
	config   *config.Config
	runtimes *runtimes.Runtimes
}

// Register mounts the NeMo Relay RPC service and guards config writes that toggle or reload the runtime.
func Register(registry *server.Registry, cfg *config.Config, rt *runtimes.Runtimes) {
	s := &service{config: cfg, runtimes: rt}
	registry.Register(s)
	cfg.Guard(nemorelayconfig.Enabled, config.Guard{Write: s.guard})
	cfg.Guard(nemorelayconfig.Off, config.Guard{Write: s.applied})
	cfg.Guard(nemorelayconfig.PluginsFile, config.Guard{Write: s.applied})
}

// applied saves a plugin setting and restarts the profile's runtime asynchronously.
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

// Guards keeps reinstalling the NeMo Relay runtime, which downloads and runs its programs again, to the user. Turning the runtime on,
// saving the plugins file and letting a plugin run again are held in their handlers (server.Demand), since their opposites take away:
// plugins are third-party code that reads and changes every prompt, reply and tool call, and a ConfigService write of the settings they
// write needs CanLower.
func (s *service) Guards() map[string]string {
	return map[string]string{
		nemorelayv1connect.NemoRelayServiceReinstallProcedure: server.CanLower,
	}
}

// guard handles writes to Enabled by switching the runtime and preserving variable references.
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

// standings maps package standing values to protocol strings, built on first use.
var standings = sync.OnceValue(func() map[packages.Standing]string {
	return map[packages.Standing]string{packages.Absent: "absent", packages.Current: "current", packages.Outdated: "outdated",
		packages.Broken: "broken", packages.Unsupported: "unsupported"}
})

// Plugins converts bridge plugin states into protobuf Plugin messages.
func Plugins(held []bridge.Held, off []string) []*nemorelayv1.Plugin {
	var out []*nemorelayv1.Plugin
	for _, plugin := range held {
		out = append(out, &nemorelayv1.Plugin{Name: plugin.Name, Kind: plugin.Kind, Dynamic: plugin.Dynamic, Failure: plugin.Failure,
			State: plugin.State, On: plugin.State == bridge.HeldLoaded || plugin.State == bridge.HeldRefused,
			KeptOff: slices.Contains(off, plugin.Name)})
	}
	return out
}

// standing builds a Standing protobuf snapshot for cfg's profile.
func (s *service) standing(ctx context.Context, cfg *config.Config) *nemorelayv1.Standing {
	installed, unsupported := s.runtimes.Installed()
	out := &nemorelayv1.Standing{On: runtimes.On(cfg), Installed: standings()[installed], Unsupported: unsupported, PluginsFile: runtimes.PluginsFile(cfg),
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

// Switch toggles NeMo Relay for the profile and streams progress events.
func (s *service) Switch(ctx context.Context, request *nemorelayv1.SwitchRequest, out nemorelayv1connect.NemoRelayServiceSwitchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	if request.GetOn() {
		if err := server.Demand(ctx, server.CanLower, "Turning NeMo Relay on"); err != nil {
			return err
		}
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
		say("Reinstalled the NeMo Relay runtime.")
		return nil
	})
}

// steps streams progress lines during runtime work, ending with the final status.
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

// Plugins returns the profile's plugins file contents and validation results.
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

// read populates validation results and diagnostics on out.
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
	if err := server.Demand(ctx, server.CanLower, "Saving the NeMo Relay plugins file"); err != nil {
		return nil, err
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
	if !request.GetOff() {
		if err := server.Demand(ctx, server.CanLower, "Letting a NeMo Relay plugin run"); err != nil {
			return nil, err
		}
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
		return nil, refuse(errors.New("NeMo Relay is disabled for this profile. Enable it with /nemorelay on."))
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
