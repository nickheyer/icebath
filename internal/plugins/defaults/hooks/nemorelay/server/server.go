package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	nemorelayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/runtimes"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	nemorelayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/nemorelay/v1/nemorelayv1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
)

// switchLimit is the maximum time allowed for enabling or installing the runtime, including source builds.
const switchLimit = 90 * time.Minute

// logged is the number of log lines Log returns when the request names none.
const logged = 200

type service struct {
	config   *config.Config
	runtimes *runtimes.Runtimes
	// Answers of Restart requests that carried a request ID
	restarted server.Receipts[*nemorelayv1.ChangeResponse]
}

// Register mounts the NeMo Relay RPC service and guards config writes that toggle or reload the runtime.
func Register(registry *server.Registry, cfg *config.Config, rt *runtimes.Runtimes) {
	s := &service{config: cfg, runtimes: rt}
	registry.Register(s)
	cfg.Guard(nemorelayconfig.Enabled, config.Guard{Write: s.guard})
	cfg.Guard(nemorelayconfig.Off, config.Guard{Write: s.applied})
	cfg.Guard(nemorelayconfig.PluginsFile, config.Guard{Write: s.applied})
}

// applied saves a plugin setting and restarts the profile's runtime in the background, within the runtimes' lifetime.
func (s *service) applied(cfg *config.Config, key string, value any) (bool, error) {
	if err := cfg.Set(key, value); err != nil {
		return true, err
	}
	go s.runtimes.Apply(s.runtimes.Context(), cfg.In(cfg.Profile()))
	return true, nil
}

func (s *service) Mount(services *connect.Server) {
	nemorelayv1connect.RegisterNemoRelayServiceHandler(services, s)
}

// Guards keeps reinstalling the NeMo Relay runtime, which downloads and runs its programs again, to the user. Turning the runtime on,
// saving the plugins file and letting a plugin run again are held in their handlers (server.Demand), since their opposites take away:
// plugins are third-party code that reads and changes every prompt, reply and tool call, and a ConfigService write of the settings they
// write needs CanLower. Status, Watch, Plugins and Log change nothing a person set.
func (s *service) Guards() map[string]string {
	return map[string]string{
		nemorelayv1connect.NemoRelayServiceReinstallProcedure: server.CanLower,
	}
}

// Reads opens to an agent process the procedures that only read the profile's NeMo Relay state and its runtime's log, which the user's
// account can read anyway. Plugins is left out, since validating starts the runtime.
func (s *service) Reads() []string {
	return []string{nemorelayv1connect.NemoRelayServiceStatusProcedure, nemorelayv1connect.NemoRelayServiceWatchProcedure,
		nemorelayv1connect.NemoRelayServiceLogProcedure}
}

// guard handles writes to Enabled by switching the runtime and preserving variable references.
func (s *service) guard(cfg *config.Config, key string, value any) (bool, error) {
	on := cast.ToBool(cfg.Expanded(value))
	ctx, cancel := context.WithTimeout(s.runtimes.Context(), switchLimit)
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

// marks maps status marks to their wire values, built on first use.
var marks = sync.OnceValue(func() map[status.Mark]statusv1.Mark {
	return map[status.Mark]statusv1.Mark{status.Plain: statusv1.Mark_MARK_UNSPECIFIED, status.Good: statusv1.Mark_MARK_GOOD,
		status.Off: statusv1.Mark_MARK_OFF, status.Warn: statusv1.Mark_MARK_WARN, status.Bad: statusv1.Mark_MARK_BAD}
})

// Plugins converts the plugins a runtime resolved into Plugin messages, where off is the profile's disabled list. Before a runtime
// resolved any plugin, each plugin of off is listed as disabled, so it can be let run again while no runtime runs.
func Plugins(held []bridge.Held, off []string) []*nemorelayv1.Plugin {
	var out []*nemorelayv1.Plugin
	for _, plugin := range runtimes.Listed(held, off) {
		out = append(out, &nemorelayv1.Plugin{Name: plugin.Name, Kind: plugin.Kind, Dynamic: plugin.Dynamic, Failure: plugin.Failure,
			State: plugin.State, On: plugin.State == bridge.HeldLoaded || plugin.State == bridge.HeldRefused, KeptOff: runtimes.KeptOut(plugin, off),
			Title: runtimes.Titled(plugin), Said: runtimes.HeldSaid(plugin)})
	}
	return out
}

// standing builds a Standing snapshot for cfg's profile.
func (s *service) standing(ctx context.Context, cfg *config.Config) *nemorelayv1.Standing {
	installed, unsupported := s.runtimes.Installed()
	on := runtimes.On(cfg)
	snapshot := s.runtimes.Snapshot(cfg.Profile())
	standing := runtimes.Standing{Phase: runtimes.Stopped}
	if snapshot != nil {
		standing = *snapshot
	}
	headline, mark := runtimes.Headline(on, standing)
	counts := standing.Counts
	out := &nemorelayv1.Standing{On: on, Phase: string(standing.Phase), Why: standing.Why, Since: stamp(standing.Since), Pid: int32(standing.PID),
		Relay: standing.Relay, Python: standing.Python, Installed: standings()[installed], Unsupported: unsupported,
		PluginsState: standing.Plugins.State, PluginsSaid: runtimes.Plugged(standing.Plugins),
		Plugins: Plugins(standing.Plugins.Plugins, cfg.GetStringSlice(nemorelayconfig.Off)), ConfigPaths: standing.Plugins.Report.Paths,
		PluginsFile: runtimes.PluginsFile(cfg), Sessions: int32(standing.Sessions), NextStart: stamp(standing.NextStart),
		RestartNeeded: standing.Stale, Headline: headline, Mark: marks()[mark], PhaseSaid: runtimes.PhaseSaid(standing.Phase),
		InstalledSaid: runtimes.InstalledSaid(installed), Warning: runtimes.Warning, Confirm: runtimes.Confirm(on),
		Said: runtimes.Said(cfg, snapshot)}
	out.Counts = &nemorelayv1.Counts{Starts: int32(counts.Starts), Exits: int32(counts.Exits), Tools: int32(counts.Tools), Models: int32(counts.Models),
		Streams: int32(counts.Streams), Refusals: int32(counts.Refusals), Fallbacks: int32(counts.Fallbacks), Lost: int32(counts.Lost)}
	if standing.Stale {
		out.RestartSaid = runtimes.Restarting
	}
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

// Watch streams the profile's standing at once and again whenever it differs from the last one sent. It hears the runtimes, the
// profile's settings and the plugins file, and builds the standing again once the changes settled for a second.
func (s *service) Watch(ctx context.Context, request *nemorelayv1.ProfileRequest, out nemorelayv1connect.NemoRelayServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	profile := cfg.Profile()
	moved := newChanges()
	defer moved.stop()
	ours := func(changed string) {
		if changed == "" || changed == profile {
			moved.heard()
		}
	}
	defer s.runtimes.Listen(ours)()
	defer cfg.Fresh(ours)()
	plugins := follow(runtimes.PluginsFile(cfg))
	defer plugins.close()
	var last *nemorelayv1.StatusResponse
	for {
		now := &nemorelayv1.StatusResponse{Standing: s.standing(ctx, cfg)}
		if !proto.Equal(now, last) {
			if err := out.Send(now); err != nil {
				return err
			}
			last = now
		}
		if !plugins.await(ctx, moved, runtimes.PluginsFile(cfg)) {
			return nil
		}
	}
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
		if err := s.runtimes.Switch(ctx, cfg, request.GetOn(), say); err != nil {
			return err
		}
		if !request.GetOn() {
			say(runtimes.SwitchedOff)
		}
		return nil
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

// steps streams progress lines during runtime work, ending with the final status. The last event carries the last line said on success,
// or the error.
func (s *service) steps(ctx context.Context, cfg *config.Config, send func(*nemorelayv1.SwitchEvent) error,
	work func(ctx context.Context, say func(line string)) error) error {
	ctx, cancel := context.WithTimeout(ctx, switchLimit)
	defer cancel()
	var sent error
	said := ""
	say := func(line string) {
		said = line
		if sent == nil {
			sent = send(&nemorelayv1.SwitchEvent{Line: line})
		}
	}
	err := work(ctx, say)
	if sent != nil {
		return sent
	}
	end := &nemorelayv1.SwitchEvent{Done: true, Ok: err == nil, Line: said, Standing: s.standing(ctx, cfg)}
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
		out.Message = "The plugins file at " + out.File + " could not be read. " + strings.TrimSpace(err.Error())
		return out, nil
	}
	if !runtimes.On(cfg) {
		out.Plugins = Plugins(nil, cfg.GetStringSlice(nemorelayconfig.Off))
		out.Message = "NeMo Relay is disabled for this profile, so its runtime did not validate the plugins file. Turn it on with " +
			"/nemorelay on to validate it."
		return out, nil
	}
	validated, err := s.runtimes.Validate(ctx, cfg, nil)
	if err != nil {
		out.Failure = err.Error()
		out.Message = runtimes.Checked(bridge.Validated{}, false, err)
		return out, nil
	}
	read(out, validated, cfg)
	out.Message = runtimes.Checked(validated, false, nil)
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
			out.Message = runtimes.Checked(bridge.Validated{}, false, err)
			return out, nil
		}
		read(out, validated, cfg)
		out.Message = runtimes.Checked(validated, false, nil)
		return out, nil
	}
	if err := server.Demand(ctx, server.CanLower, "Saving the NeMo Relay plugins file"); err != nil {
		return nil, err
	}
	validated, err := s.runtimes.Save(ctx, cfg, text)
	read(out, validated, cfg)
	if err != nil {
		out.Failure = err.Error()
		out.Message = runtimes.Checked(validated, false, err)
		return out, nil
	}
	out.Saved = true
	out.Message = runtimes.Checked(validated, true, nil)
	return out, nil
}

func (s *service) Keep(ctx context.Context, request *nemorelayv1.KeepRequest) (*nemorelayv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(request.GetName())
	if name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the plugin as Standing.plugins lists it: its component kind or its "+
			"dynamic plugin ID.")
	}
	var aliases []string
	if !request.GetOff() {
		if err := server.Demand(ctx, server.CanLower, "Letting a NeMo Relay plugin run"); err != nil {
			return nil, err
		}
		aliases = s.runtimes.Aliases(cfg.Profile(), name)
	}
	if err := runtimes.Keep(cfg, name, request.GetOff(), aliases...); err != nil {
		return nil, refuse(err)
	}
	return &nemorelayv1.ChangeResponse{Message: runtimes.Kept(name, request.GetOff()), Standing: s.standing(ctx, cfg)}, nil
}

// Restart restarts the profile's runtime and waits until it runs again. A request whose request ID an earlier one of the profile carried
// gets that one's answer without a second restart, and a restart that began finishes when its caller leaves, so that answer is what
// happened.
func (s *service) Restart(ctx context.Context, request *nemorelayv1.RestartRequest) (*nemorelayv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.restarted.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*nemorelayv1.ChangeResponse, error) {
		h := s.runtimes.Of(cfg)
		if h == nil {
			return nil, refuse(errors.New("NeMo Relay is disabled for this profile. Enable it with /nemorelay on."))
		}
		kept := context.WithoutCancel(ctx)
		if err := h.Restart(kept); err != nil {
			return nil, refuse(err)
		}
		return &nemorelayv1.ChangeResponse{Message: runtimes.Restarted(h.Standing()), Standing: s.standing(kept, cfg)}, nil
	})
}

func (s *service) Log(ctx context.Context, request *nemorelayv1.LogRequest) (*nemorelayv1.LogResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	lines := int(request.GetLines())
	if lines <= 0 {
		lines = logged
	}
	path, text, err := runtimes.Log(cfg, lines)
	if err != nil {
		return nil, refuse(err)
	}
	out := &nemorelayv1.LogResponse{Path: path, Text: strings.TrimRight(text, "\n")}
	if out.Text == "" {
		out.Message = runtimes.Unwritten(path)
	}
	return out, nil
}
