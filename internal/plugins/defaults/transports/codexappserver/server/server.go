package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	codexappserverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1/codexappserverv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	config    *config.Config
	codex     *codexapptransport.Codex
	providers *provider.Registry
}

func Register(registry *server.Registry, cfg *config.Config, codex *codexapptransport.Codex, providers *provider.Registry) {
	registry.Register(&service{config: cfg, codex: codex, providers: providers})
}

func (s *service) Mount(services *connect.Server) {
	codexappserverv1connect.RegisterCodexAppServiceHandler(services, s)
}

func refuse(err error) error {
	if _, ok := err.(*connect.Error); ok {
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func (s *service) Status(ctx context.Context, request *codexappserverv1.StatusRequest) (*codexappserverv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	standing := s.codex.Standing(ctx, cfg, request.GetLook())
	response := &codexappserverv1.StatusResponse{Program: standing.Program, Version: standing.Version, Problem: standing.Problem,
		Managed: standing.Managed, Folder: standing.Folder, SignIn: standing.SignIn, Least: appserver.Least.String()}
	for _, instance := range s.providers.Instances(cfg) {
		response.Providers = append(response.Providers, &codexappserverv1.Provider{Name: instance.ID, Title: instance.Label(),
			On: instance.Spec.Mode == provider.ModeCodexAppServer})
	}
	for _, live := range standing.Live {
		out := &codexappserverv1.Live{Session: live.Session, Thread: live.Thread, Model: live.Model, Pid: int32(live.PID), Working: live.Working,
			Compactions: int32(live.Compactions), Tokens: live.Tokens, Window: live.Window}
		if !live.Served.IsZero() {
			out.Served = timestamppb.New(live.Served)
		}
		response.Live = append(response.Live, out)
	}
	if request.GetLook() {
		response.Handover = handoverOf(Handover(ctx, s.codex, cfg, "", ""))
	}
	return response, nil
}

func (s *service) Use(ctx context.Context, request *codexappserverv1.UseRequest) (*codexappserverv1.UseResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	switched, err := Use(ctx, s.codex, s.providers, cfg, request.GetProvider(), request.GetSession(), request.GetOn())
	if err != nil {
		return nil, refuse(err)
	}
	response := &codexappserverv1.UseResponse{Already: switched.Already, Program: switched.Program, Version: switched.Version,
		Sandbox: switched.Sandbox, Asks: switched.Asks, Lines: switched.Lines}
	if len(switched.Lines) > 0 {
		response.Note = switched.Lines[0]
	}
	if switched.Handover != nil {
		response.Handover = handoverOf(*switched.Handover)
	}
	return response, nil
}

// What switching a provider onto the Codex app or off it did, as /codex and the RPC tell it
type Switched struct {
	Title, Where     string
	On, Already      bool
	Program, Version string
	// Sandbox and approvals the thread gets, by their option titles
	Sandbox, Asks string
	// What the thread is handed, nil when switching off
	Handover *codexapptransport.Handover
	// The report in sentences, as every client prints it
	Lines []string
}

// Has a provider of the profile run on the Codex app, or on its own request format again, for the profile or a session alone, and says
// what that means. The refusals and the program check come before anything is written: a provider whose kind Codex can't reach, and a
// Codex that can't run. A switch that finds the provider running that way already writes nothing: on, it checks the setup again and says
// so; off, it says only that. What the report could not read is a line of it, never an error
func Use(ctx context.Context, codex *codexapptransport.Codex, providers *provider.Registry, cfg *config.Config, name, session string,
	on bool) (Switched, error) {
	instance, ok := providers.Instance(cfg, name)
	if !ok {
		return Switched{}, fmt.Errorf("The profile has no provider named %s. Its providers are in /providers.", name)
	}
	switched := Switched{Title: instance.Label(), Where: "in every session of the profile", On: on}
	if session != "" {
		switched.Where = "in this session"
	}
	if !on {
		changed, err := codex.Use(ctx, cfg, instance.ID, session, false)
		if err != nil {
			return Switched{}, err
		}
		switched.Already = !changed
		if switched.Already {
			switched.Lines = []string{fmt.Sprintf("%s already runs on icebath's own agent %s.", switched.Title, switched.Where)}
			return switched, nil
		}
		switched.Lines = []string{fmt.Sprintf("%s runs on icebath's own agent %s from the next message.", switched.Title, switched.Where),
			restarted(session)}
		return switched, nil
	}
	// A session's thread starts with the session's own settings in its folder, and the profile's start in the profile's folder
	settings, folder, commands := cfg, "", false
	if session != "" {
		seated, err := codex.Session(ctx, cfg, session)
		if err != nil {
			return Switched{}, err
		}
		settings, folder, commands = seated.Config, seated.Folder, seated.Commands
	}
	kind := provider.ModeForURL(instance.Spec.BaseURL)
	if spec, known := providers.Spec(instance.Spec.Name); known && kind == "" {
		kind = spec.Mode
	}
	own := settings.GetString(codexappconfig.SignIn) == codexappconfig.ByCodex
	if format, refused := codexapptransport.Unreachable(kind); refused && !own {
		return Switched{}, fmt.Errorf("Codex reaches models over the OpenAI responses API alone, and %s takes %s, so the Codex app can't run it with "+
			"the provider's account. Set Sign-in in Codex app settings in /providers to Codex's own to have Codex reach OpenAI itself.",
			switched.Title, format)
	}
	standing := codex.Standing(ctx, settings, true)
	if standing.Problem != "" {
		return Switched{}, errors.New(strs.Full(standing.Problem))
	}
	changed, err := codex.Use(ctx, cfg, instance.ID, session, true)
	if err != nil {
		return Switched{}, err
	}
	// The setup checked again hands Codex the MCP servers it refused or did not start once more
	codex.HandAgain(cfg.Profile(), session)
	switched.Already = !changed
	switched.Program, switched.Version = standing.Program, standing.Version
	head := fmt.Sprintf("%s runs on the Codex app %s from the next message.", switched.Title, switched.Where)
	if switched.Already {
		head = fmt.Sprintf("%s already runs on the Codex app %s, so its setup was checked again.", switched.Title, switched.Where)
	}
	lines := []string{head, fmt.Sprintf("Codex %s at %s.", switched.Version, switched.Program)}
	handover := Handover(ctx, codex, settings, session, folder)
	switched.Handover = &handover
	lines = append(lines, HandoverLines(settings, handover)...)
	sandbox, asks := settings.GetString(codexappconfig.Sandbox), settings.GetString(codexappconfig.Asks)
	// A session offered no tool that runs commands has Codex's own commands kept to reading, each asked of the user, as its thread does
	if session != "" && !commands {
		sandbox, asks = codexappconfig.ReadOnly, codexappconfig.Untrusted
	}
	switched.Sandbox, switched.Asks = optionTitle(settings, codexappconfig.Sandbox, sandbox), optionTitle(settings, codexappconfig.Asks, asks)
	lines = append(lines, fmt.Sprintf("Codex runs commands in the %s sandbox and %s.", switched.Sandbox, asking(asks)))
	switch {
	case session != "" && !commands:
		lines = append(lines, "This session offers no tool that runs commands, so Codex only reads and asks before each command.")
	case session == "":
		lines = append(lines, "In a session offered no tool that runs commands, Codex only reads and asks before each command.")
	}
	lines = append(lines, offering(settings.GetString(codexappconfig.Tools)), "Codex keeps its threads and settings in "+codex.Folder(settings)+".")
	if kind == provider.ModeChatCompletions && !own {
		lines = append(lines, fmt.Sprintf("Codex reaches %s over the OpenAI responses API, which %s must serve at its address.", switched.Title,
			switched.Title))
	}
	if changed {
		lines = append(lines, restarted(session))
	}
	switched.Lines = lines
	return switched, nil
}

// What a change of runtime does to what came before, for the session or for every session of the profile
func restarted(session string) string {
	if session != "" {
		return "The session's earlier conversation is handed to the new runtime, and the model's prompt cache starts over."
	}
	return "Each session's earlier conversation is handed to the new runtime with its next message, and the model's prompt cache starts over."
}

// Title of the option of the setting that the value is, the value itself for one the setting does not offer
func optionTitle(cfg *config.Config, key, value string) string {
	if _, setting, ok := cfg.Setting(key); ok && setting.Options != nil {
		for _, option := range setting.Options() {
			if option.Value == value {
				return strs.Filled(option.Title, value)
			}
		}
	}
	return value
}

// When Codex asks for approval under the approval policy, as the end of a sentence
func asking(asks string) string {
	switch asks {
	case codexappconfig.OnRequest:
		return "asks for approval before it acts outside the sandbox"
	case codexappconfig.Untrusted:
		return "asks for approval before each command not known to be safe"
	case codexappconfig.Never:
		return "never asks for approval, so what the sandbox blocks fails"
	}
	return "asks for approval as Approvals in Codex app settings in /providers says"
}

// Which of icebath's tools Codex is offered under the Available tools setting, in a sentence
func offering(which string) string {
	switch which {
	case codexappconfig.None:
		return "Codex is offered none of icebath's tools, as Available tools in Codex app settings in /providers says."
	case codexappconfig.All:
		return "Every tool of the session is offered beside Codex's own, as Available tools in Codex app settings in /providers says."
	}
	return "icebath's tools are offered beside Codex's own, but for those that run commands or work on files, as Available tools in Codex app " +
		"settings in /providers says."
}

// What a Codex thread of the settings, working in the folder, is handed of the profile's MCP servers and of Codex's plugins: the session's,
// with the servers it took back from Codex among those icebath keeps. Empty session and folder for the profile's own. What could not be
// read of it is said in its Problem
func Handover(ctx context.Context, codex *codexapptransport.Codex, cfg *config.Config, session, folder string) codexapptransport.Handover {
	handover, err := codex.Handover(ctx, cfg, session, folder)
	if err != nil {
		handover.Problem = strings.TrimSpace(strs.Full(handover.Problem) + " " + strs.Full(err.Error()))
	}
	return handover
}

// The hand-over in sentences: under the MCP servers setting, which servers Codex runs itself, which icebath keeps running and why, and
// the names Codex's own settings take; then the plugins Codex has ready, those it leaves off and what could not be read
func HandoverLines(cfg *config.Config, handover codexapptransport.Handover) []string {
	var lines []string
	offered := cfg.GetString(codexappconfig.Tools) != codexappconfig.None
	switch cfg.GetString(codexappconfig.Servers) {
	case codexappconfig.ServersIcebath:
		if offered {
			lines = append(lines, "icebath runs the profile's MCP servers and offers their tools to Codex with the rest.")
		} else {
			lines = append(lines, "icebath runs the profile's MCP servers, and Codex is offered none of their tools, as Available tools in Codex app "+
				"settings in /providers says.")
		}
	case codexappconfig.ServersOff:
		lines = append(lines, "Codex is handed none of the profile's MCP servers and is offered none of their tools.")
	default:
		if len(handover.Handed)+len(handover.Kept)+len(handover.Owned) == 0 {
			lines = append(lines, "No MCP servers are set up in this profile.")
		}
		if len(handover.Handed) > 0 {
			names := make([]string, len(handover.Handed))
			for i, handed := range handover.Handed {
				names[i] = HandedName(handed)
			}
			lines = append(lines, fmt.Sprintf("Codex runs %s itself: %s.", strs.Count(len(names), "MCP server"), strs.And(names)))
		}
		if len(handover.Kept) > 0 {
			names := make([]string, len(handover.Kept))
			for i, kept := range handover.Kept {
				names[i] = kept.Name + " (" + kept.Reason + ")"
			}
			if offered {
				lines = append(lines, "icebath keeps running "+strs.And(names)+", and offers their tools to Codex with its own.")
			} else {
				lines = append(lines, "icebath keeps running "+strs.And(names)+", whose tools Codex is not offered, as Available tools in Codex app "+
					"settings in /providers says.")
			}
		}
		if len(handover.Owned) > 0 {
			lines = append(lines, "Codex's own settings name "+strs.And(handover.Owned)+", so Codex runs its own servers of those names.")
		}
	}
	if len(handover.Ready) > 0 {
		lines = append(lines, "Codex plugins ready: "+strs.And(handover.Ready)+".")
	}
	if len(handover.Off) > 0 {
		names := make([]string, len(handover.Off))
		for i, plugin := range handover.Off {
			names[i] = PluginID(plugin) + " (" + plugin.Available + ")"
		}
		lines = append(lines, "Codex plugins left off, as Codex says they can't be used: "+strs.And(names)+".")
	}
	if handover.Problem != "" {
		lines = append(lines, "Codex's plugins or settings could not all be read: "+strs.Sentence(strs.Lower(handover.Problem)))
	}
	return lines
}

// A server Codex runs, by its name in the profile, the name Codex runs it under where that differs, and the settings Codex has no
// counterpart for
func HandedName(handed codexapptransport.HandedServer) string {
	name := handed.Name
	if handed.Codex != "" && handed.Codex != handed.Name {
		name += " as " + handed.Codex
	}
	if len(handed.Dropped) > 0 {
		name += " (left out: " + strings.Join(handed.Dropped, ", ") + ")"
	}
	return name
}

// A plugin of Codex by the id Codex knows it by, its name at its marketplace
func PluginID(plugin codexapptransport.Plugin) string {
	if plugin.Marketplace == "" {
		return plugin.Name
	}
	return plugin.Name + "@" + plugin.Marketplace
}

func handoverOf(handover codexapptransport.Handover) *codexappserverv1.Handover {
	out := &codexappserverv1.Handover{Owned: handover.Owned, Ready: handover.Ready, Problem: handover.Problem}
	for _, handed := range handover.Handed {
		out.Handed = append(out.Handed, &codexappserverv1.HandedServer{Name: handed.Name, CodexName: handed.Codex, Dropped: handed.Dropped})
	}
	for _, kept := range handover.Kept {
		out.Kept = append(out.Kept, &codexappserverv1.KeptServer{Name: kept.Name, Reason: kept.Reason})
	}
	for _, plugin := range handover.Off {
		out.Off = append(out.Off, pluginOf(plugin))
	}
	return out
}

func pluginOf(plugin codexapptransport.Plugin) *codexappserverv1.Plugin {
	return &codexappserverv1.Plugin{Name: plugin.Name, Marketplace: plugin.Marketplace, Enabled: plugin.Enabled, Availability: plugin.Available}
}

func (s *service) Install(ctx context.Context, request *codexappserverv1.InstallRequest) (*codexappserverv1.InstallResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	program, err := s.codex.Install(ctx, cfg)
	if err != nil {
		return nil, refuse(err)
	}
	standing := s.codex.Standing(ctx, cfg, true)
	return &codexappserverv1.InstallResponse{Program: program, Version: standing.Version}, nil
}

func (s *service) Account(ctx context.Context, request *codexappserverv1.AccountRequest) (*codexappserverv1.AccountResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	account, err := s.codex.Account(ctx, cfg)
	if err != nil {
		return nil, refuse(err)
	}
	response := &codexappserverv1.AccountResponse{Signed: account.Signed, Kind: account.Kind, Email: account.Email, Plan: account.Plan}
	if limits := account.Limits; limits != nil {
		for _, window := range []*appserver.RateLimitWindow{limits.Primary, limits.Secondary} {
			if window == nil {
				continue
			}
			limit := &codexappserverv1.Limit{Used: int32(window.UsedPercent)}
			if window.Minutes != nil {
				limit.Minutes = *window.Minutes
			}
			if window.ResetsAt != nil {
				limit.Resets = timestamppb.New(time.Unix(*window.ResetsAt, 0))
			}
			response.Limits = append(response.Limits, limit)
		}
	}
	return response, nil
}

func (s *service) SignIn(ctx context.Context, request *codexappserverv1.SignInRequest) (*codexappserverv1.SignInResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// A browser sign-in ends at a page Codex serves on this computer, which a browser of another computer can't reach, so a window there signs
	// in by a code
	signing, err := s.codex.SignIn(ctx, cfg, request.GetDevice() || Elsewhere(ctx))
	if err != nil {
		return nil, refuse(err)
	}
	return &codexappserverv1.SignInResponse{Url: signing.URL, Code: signing.Code}, nil
}

// Whether the request came over the network from another computer: a peer address that is no loopback one. A request of this process, or
// over a local socket, is of this computer
func Elsewhere(ctx context.Context) bool {
	info, ok := connect.CallInfoForServerContext(ctx)
	if !ok || info.PeerAddr == "" {
		return false
	}
	host, _, err := net.SplitHostPort(info.PeerAddr)
	if err != nil {
		host = info.PeerAddr
	}
	ip := net.ParseIP(host)
	return ip != nil && !ip.IsLoopback()
}

func (s *service) SignOut(ctx context.Context, request *codexappserverv1.SignOutRequest) (*codexappserverv1.SignOutResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.codex.SignOut(ctx, cfg); err != nil {
		return nil, refuse(err)
	}
	return &codexappserverv1.SignOutResponse{}, nil
}

func (s *service) Extras(ctx context.Context, request *codexappserverv1.ExtrasRequest) (*codexappserverv1.ExtrasResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	extras, err := s.codex.Extras(ctx, cfg)
	response := &codexappserverv1.ExtrasResponse{}
	if err != nil {
		response.Problem = strs.Full(err.Error())
	}
	for _, plugin := range extras.Plugins {
		response.Plugins = append(response.Plugins, pluginOf(plugin))
	}
	for _, server := range extras.Servers {
		response.Servers = append(response.Servers, &codexappserverv1.Server{Name: server.Name, Tools: int32(server.Tools), Auth: server.Auth,
			State: server.State, Failure: server.Failure})
	}
	return response, nil
}
