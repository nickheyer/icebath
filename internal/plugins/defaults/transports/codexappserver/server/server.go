package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/appserver"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
	codexapptransport "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	codexappserverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/codexappserver/v1/codexappserverv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config    *config.Config
	codex     *codexapptransport.Codex
	providers *provider.Registry
	// Answers of the Use and SignIn requests that carried a request ID
	used   server.Receipts[*codexappserverv1.UseResponse]
	signed server.Receipts[*codexappserverv1.SignInResponse]
}

func Register(registry *server.Registry, cfg *config.Config, codex *codexapptransport.Codex, providers *provider.Registry) {
	registry.Register(&service{config: cfg, codex: codex, providers: providers})
}

func (s *service) Mount(services *connect.Server) {
	codexappserverv1connect.RegisterCodexAppServiceHandler(services, s)
}

// Guards keeps to the user installing the Codex program, which runs it for the agent, and signing in to Codex, which saves the account's
// tokens, as LspService.Install and ProviderService.StartSignIn are kept. Turning the Codex app on is held in Use itself (server.Demand),
// since turning it off, back to icebath's own approvals, takes nothing away.
func (s *service) Guards() map[string]string {
	return map[string]string{
		codexappserverv1connect.CodexAppServiceInstallProcedure: server.CanLower,
		codexappserverv1connect.CodexAppServiceSignInProcedure:  server.CanLower,
	}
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
	// Turning the Codex app on hands command execution and approvals to its own sandbox, which /codex on refuses a guarded sender
	// (tools.GuardOf) and a ConfigService write of the same setting needs CanLower for.
	if request.GetOn() {
		if err := server.Demand(ctx, server.CanLower, "Turning the Codex app on"); err != nil {
			return nil, err
		}
	}
	id := request.GetRequestId()
	scope := strings.Join([]string{cfg.Profile(), request.GetProvider(), request.GetSession()}, "\x00")
	return s.used.Once(ctx, scope, id, func() (*codexappserverv1.UseResponse, error) {
		ctx := ctx
		if id != "" {
			// The first request finishes the switch it started when its caller goes away, so a repeat reads its answer.
			ctx = context.WithoutCancel(ctx)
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
	})
}

// Switched describes the result of toggling a provider between the Codex app and the built-in agent.
type Switched struct {
	Title, Where     string
	On, Already      bool
	Program, Version string
	// Option titles for the resolved sandbox and approval settings.
	Sandbox, Asks string
	// Thread handover summary, or nil when disabling the Codex app.
	Handover *codexapptransport.Handover
	// User-facing summary lines for /codex and UseResponse.lines.
	Lines []string
}

// Use switches a provider onto or off the Codex app for a profile or session and returns a summary report.
// Enabling validates endpoint compatibility and Codex binary availability before writing configuration.
func Use(ctx context.Context, codex *codexapptransport.Codex, providers *provider.Registry, cfg *config.Config, name, session string,
	on bool) (Switched, error) {
	instance, ok := providers.Instance(cfg, name)
	if !ok {
		return Switched{}, fmt.Errorf("Profile has no provider named %s. Check configured providers in /providers.", name)
	}
	switched := Switched{Title: instance.Label(), Where: "for all sessions in this profile", On: on}
	if session != "" {
		switched.Where = "for this session"
	}
	if !on {
		changed, err := codex.Use(ctx, cfg, instance.ID, session, false)
		if err != nil {
			return Switched{}, err
		}
		switched.Already = !changed
		if switched.Already {
			switched.Lines = []string{fmt.Sprintf("%s already uses the built-in icebath agent %s.", switched.Title, switched.Where)}
			return switched, nil
		}
		switched.Lines = []string{fmt.Sprintf("%s will use the built-in icebath agent %s starting with the next message.", switched.Title, switched.Where),
			restarted(session)}
		return switched, nil
	}
	// Session switches evaluate session-level config overrides and workspace directory; profile switches use profile defaults.
	settings, folder, commands := cfg, "", false
	if session != "" {
		seated, err := codex.Session(ctx, cfg, session)
		if err != nil {
			return Switched{}, err
		}
		settings, folder, commands = seated.Config, seated.Folder, seated.Commands
	}
	claim := providers.Claim(instance.Spec.BaseURL)
	var kind provider.APIMode
	if claim.Claimed {
		kind = claim.Mode
	} else if spec, known := providers.Spec(instance.Spec.Name); known {
		kind = spec.Mode
	}
	own := settings.GetString(codexappconfig.SignIn) == codexappconfig.ByCodex
	if format, refused := codexapptransport.Unreachable(kind); refused && !own {
		return Switched{}, fmt.Errorf("Codex only supports the OpenAI Responses API, while %s uses %s, so the Codex app cannot use the provider account. "+
			"Set /settings codex_app.signin to Codex account to connect to OpenAI directly.",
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
	// Reset previously reclaimed MCP servers so Codex retries them with the refreshed configuration.
	codex.HandAgain(cfg.Profile(), session)
	switched.Already = !changed
	switched.Program, switched.Version = standing.Program, standing.Version
	head := fmt.Sprintf("%s will use the Codex app %s starting with the next message.", switched.Title, switched.Where)
	if switched.Already {
		head = fmt.Sprintf("%s already uses the Codex app %s. Its setup was checked again.", switched.Title, switched.Where)
	}
	lines := []string{head, fmt.Sprintf("Codex %s at %s.", switched.Version, switched.Program)}
	handover := Handover(ctx, codex, settings, session, folder)
	switched.Handover = &handover
	lines = append(lines, HandoverLines(settings, handover)...)
	sandbox, asks := settings.GetString(codexappconfig.Sandbox), settings.GetString(codexappconfig.Asks)
	// Sessions without shell-execution tools clamp Codex commands to read-only and require per-command approval.
	if session != "" && !commands {
		sandbox, asks = codexappconfig.ReadOnly, codexappconfig.Untrusted
	}
	switched.Sandbox, switched.Asks = optionTitle(settings, codexappconfig.Sandbox, sandbox), optionTitle(settings, codexappconfig.Asks, asks)
	lines = append(lines, fmt.Sprintf("Codex runs commands in the %s sandbox and %s.", switched.Sandbox, asking(asks)))
	switch {
	case session != "" && !commands:
		lines = append(lines, "This session excludes command execution tools, so Codex only reads files and asks before each command.")
	case session == "":
		lines = append(lines, "In sessions without command execution tools, Codex only reads files and asks before each command.")
	}
	lines = append(lines, offering(settings.GetString(codexappconfig.Tools)), "Codex stores threads and settings in "+codex.Folder(settings)+".")
	if kind == provider.ModeChatCompletions && !own {
		lines = append(lines, fmt.Sprintf("Codex connects to %s over the OpenAI Responses API, which %s must support at its configured URL.", switched.Title,
			switched.Title))
	}
	if changed {
		lines = append(lines, restarted(session))
	}
	switched.Lines = lines
	return switched, nil
}

// restarted explains how switching runtimes affects conversation history and prompt caching.
func restarted(session string) string {
	if session != "" {
		return "Earlier conversation history will be passed to the new runtime, and the model prompt cache will reset."
	}
	return "Each session's earlier conversation history will be passed to the new runtime on its next message, and the model prompt cache will reset."
}

// optionTitle returns the display title for a setting value, falling back to the raw value.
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

// asking formats the approval policy description clause.
func asking(asks string) string {
	switch asks {
	case codexappconfig.OnRequest:
		return "asks for approval before acting outside the sandbox"
	case codexappconfig.Untrusted:
		return "asks for approval before each untrusted command"
	case codexappconfig.Never:
		return "never asks for approval, failing actions blocked by the sandbox"
	}
	return "follows the approval policy of codex_app.asks"
}

// offering formats a sentence describing which icebath tools are exposed to Codex.
func offering(which string) string {
	switch which {
	case codexappconfig.None:
		return "No icebath tools are exposed to Codex, as codex_app.tools says."
	case codexappconfig.All:
		return "All session tools are exposed alongside Codex built-in tools, as codex_app.tools says."
	}
	return "icebath tools except shell and file tools are exposed alongside Codex built-in tools, as codex_app.tools says."
}

// Handover reads the MCP server delegation and Codex plugin status for the given settings, session, and directory.
func Handover(ctx context.Context, codex *codexapptransport.Codex, cfg *config.Config, session, folder string) codexapptransport.Handover {
	handover, err := codex.Handover(ctx, cfg, session, folder)
	if err != nil {
		handover.Problem = strings.TrimSpace(strs.Full(handover.Problem) + " " + strs.Full(err.Error()))
	}
	return handover
}

// HandoverLines formats the MCP server handover and Codex plugin state as human-readable sentences.
func HandoverLines(cfg *config.Config, handover codexapptransport.Handover) []string {
	var lines []string
	offered := cfg.GetString(codexappconfig.Tools) != codexappconfig.None
	switch cfg.GetString(codexappconfig.Servers) {
	case codexappconfig.ServersIcebath:
		if offered {
			lines = append(lines, "icebath runs profile MCP servers and exposes their tools to Codex.")
		} else {
			lines = append(lines, "icebath runs profile MCP servers, though their tools are not exposed to Codex, as codex_app.tools says.")
		}
	case codexappconfig.ServersOff:
		lines = append(lines, "Profile MCP servers are not passed to Codex and their tools are disabled.")
	default:
		if len(handover.Handed)+len(handover.Kept)+len(handover.Owned) == 0 {
			lines = append(lines, "No MCP servers are configured in this profile.")
		}
		if len(handover.Handed) > 0 {
			names := make([]string, len(handover.Handed))
			for i, handed := range handover.Handed {
				names[i] = HandedName(handed)
			}
			lines = append(lines, fmt.Sprintf("Codex runs %s directly: %s.", strs.Count(len(names), "MCP server"), strs.And(names)))
		}
		if len(handover.Kept) > 0 {
			names := make([]string, len(handover.Kept))
			for i, kept := range handover.Kept {
				names[i] = kept.Name + " (" + kept.Reason + ")"
			}
			if offered {
				lines = append(lines, "icebath continues managing "+strs.And(names)+" and exposes their tools to Codex.")
			} else {
				lines = append(lines, "icebath continues managing "+strs.And(names)+", with tools hidden as codex_app.tools says.")
			}
		}
		if len(handover.Owned) > 0 {
			lines = append(lines, "Codex configures "+strs.And(handover.Owned)+" in its own settings and runs them directly.")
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
		lines = append(lines, "Codex plugins disabled because they are unavailable: "+strs.And(names)+".")
	}
	if handover.Problem != "" {
		lines = append(lines, "Failed to read all Codex plugins or settings: "+strs.Sentence(strs.Lower(handover.Problem)))
	}
	return lines
}

// HandedName formats a delegated MCP server name with any Codex alias and omitted options.
func HandedName(handed codexapptransport.HandedServer) string {
	name := handed.Name
	if handed.Codex != "" && handed.Codex != handed.Name {
		name += " as " + handed.Codex
	}
	if len(handed.Dropped) > 0 {
		name += " (omitted: " + strings.Join(handed.Dropped, ", ") + ")"
	}
	return name
}

// PluginID returns the marketplace-qualified Codex plugin identifier.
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
	return &codexappserverv1.Plugin{Name: plugin.Name, Marketplace: plugin.Marketplace, Enabled: plugin.Enabled, Availability: plugin.Available,
		Usable: plugin.Usable(), Id: PluginID(plugin)}
}

// AccountLines words Codex's own account: how Codex is signed in, and how much of each rate-limit window its plan has used.
func AccountLines(account codexapptransport.Account) []string {
	if !account.Signed {
		return []string{"Codex is not signed in. Run /codex signin."}
	}
	var lines []string
	switch account.Kind {
	case "":
		return []string{"Codex does not need a separate sign-in, because its configured provider does not ask for an OpenAI login."}
	case appserver.AccountAPIKey:
		lines = []string{"Signed in with an API key."}
	case appserver.AccountChatGPT:
		lines = []string{strings.TrimSpace("Signed in to ChatGPT "+account.Plan) + "."}
	case appserver.AccountBedrock:
		lines = []string{"Signed in to Amazon Bedrock."}
	case appserver.AccountGoogleGCP:
		lines = []string{"Signed in to Google Cloud."}
	default:
		lines = []string{"Signed in with " + account.Kind + "."}
	}
	if account.Email != "" {
		lines = append(lines, "Email: "+account.Email+".")
	}
	if limits := account.Limits; limits != nil {
		for _, window := range []*appserver.RateLimitWindow{limits.Primary, limits.Secondary} {
			if window == nil {
				continue
			}
			line := fmt.Sprintf("%d%% of the limit used", window.UsedPercent)
			if window.Minutes != nil && *window.Minutes > 0 {
				line = fmt.Sprintf("%d%% of the %s limit used", window.UsedPercent, strs.Span(time.Duration(*window.Minutes)*time.Minute))
			}
			if window.ResetsAt != nil {
				line += ", resets " + time.Unix(*window.ResetsAt, 0).Local().Format("Jan 2 15:04 MST")
			}
			lines = append(lines, line+".")
		}
	}
	return lines
}

// ExtrasLines words the plugins and MCP servers set up in Codex itself, separate from icebath's tools, one line each, ending with the
// reason the list may be partial.
func ExtrasLines(extras codexapptransport.Extras, problem error) []string {
	var lines []string
	for _, plugin := range extras.Plugins {
		state := "off"
		switch {
		case !plugin.Usable():
			state = "unavailable (Codex reports " + plugin.Available + "), so Codex app sessions leave it disabled"
		case plugin.Enabled:
			state = "on"
		}
		lines = append(lines, "Plugin "+PluginID(plugin)+": "+state+".")
	}
	for _, server := range extras.Servers {
		state := strs.Filled(server.State, server.Auth)
		about := "MCP server " + server.Name + ": " + strs.Count(server.Tools, "tool")
		switch {
		case server.Failure != "":
			about += ", failed: " + strs.Sentence(server.Failure)
		case state != "":
			about += ", " + state + "."
		default:
			about += "."
		}
		lines = append(lines, about)
	}
	if len(lines) == 0 {
		lines = append(lines, "There are no plugins or MCP servers set up in Codex itself.")
	}
	if problem != nil {
		lines = append(lines, "Failed to read all of them: "+strs.Sentence(strs.Lower(strs.Full(problem.Error()))))
	}
	return lines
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
	response := &codexappserverv1.AccountResponse{Signed: account.Signed, Kind: account.Kind, Email: account.Email, Plan: account.Plan,
		Said: account.Said(), Lines: AccountLines(account)}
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
	// Local browser OAuth redirects to localhost, so a caller nothing shows to be on this computer uses device code login.
	device := request.GetDevice() || server.Elsewhere(ctx)
	id := request.GetRequestId()
	return s.signed.Once(ctx, signedScope(cfg.Profile(), device), id, func() (*codexappserverv1.SignInResponse, error) {
		ctx := ctx
		if id != "" {
			// The first request finishes starting the sign-in when its caller goes away, so a repeat reads its address.
			ctx = context.WithoutCancel(ctx)
		}
		signing, err := s.codex.SignIn(ctx, cfg, device)
		if err != nil {
			return nil, refuse(err)
		}
		return &codexappserverv1.SignInResponse{Url: signing.URL, Code: signing.Code}, nil
	})
}

// signedScope names the profile a sign-in request acts for and how the person signs in, the scope its request ID is kept under.
func signedScope(profile string, device bool) string {
	if device {
		return profile + "\x00device"
	}
	return profile + "\x00browser"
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
	response := &codexappserverv1.ExtrasResponse{Lines: ExtrasLines(extras, err)}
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
