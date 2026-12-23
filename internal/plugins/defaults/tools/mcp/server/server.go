package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectproto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/connections"
	mcptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	mcpv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/mcp/v1/mcpv1connect"
)

type service struct {
	config   *config.Config
	manager  *mcptools.Servers
	sessions *sessions.Registry
	tools    *tools.Registry
	// Pending approval prompts exposed by the bridge.
	approvals *approvals.Approvals
	// Hook host whose Accept approves every hook when ServeTools asks for accept_hooks.
	hooks *hooks.Hooks
	// Chat gateway registry for listing targets and sending bridge messages.
	chats *gateway.Registry
	// MCP host, which says where the server listens.
	host *mcp.MCP
	// Sessions of the MCP endpoint on the server's listener.
	serving mcp.Serving
	mu      sync.Mutex
	// Per-profile messaging bridges.
	bridges map[string]*bridge
	// Answers of the requests that carried a request ID, kept per RPC so a request sent again gets its first answer
	gitInstalls  server.Receipts[*mcpv1.GitInstallResponse]
	callbacks    server.Receipts[*mcpv1.CallbackResponse]
	reloads      server.Receipts[*mcpv1.ReloadResponse]
	responses    server.Receipts[*mcpv1.RespondResponse]
	retries      server.Receipts[*mcpv1.RetryResponse]
	toolCalls    server.Receipts[*mcpv1.CallToolResponse]
	bridgeCalls  server.Receipts[*mcpv1.BridgeResponse]
	eventActions server.Receipts[*mcpv1.EventActionResponse]
}

// scoped names whose request a request ID belongs to and what the request acts on: the profile and the objects it names.
func scoped(profile string, names ...string) string {
	return strings.Join(append([]string{profile}, names...), "\x00")
}

// detached returns the context the work of a request runs under: when the request carries a request ID, one the caller's leaving does
// not end, so the first request finishes what it started and a repeat reads its answer, and ctx itself when it carries none.
func detached(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// Register mounts McpService and the MCP endpoint at /v1/mcp on registry, and returns what the service does for /mcp to do the same. hk
// approves a profile's hooks for a session that asks, chats sends the chat app tools' messages, and mc says where the server listens.
func Register(registry *server.Registry, cfg *config.Config, manager *mcptools.Servers, stores *sessions.Registry, toolset *tools.Registry,
	checks *approvals.Approvals, hk *hooks.Hooks, chats *gateway.Registry, mc *mcp.MCP) *Verbs {
	s := &service{config: cfg, manager: manager, sessions: stores, tools: toolset, approvals: checks, hooks: hk, chats: chats, host: mc,
		bridges: map[string]*bridge{}}
	registry.Register(s)
	return &Verbs{service: s}
}

// Verbs is what McpService does that the /mcp command does too.
type Verbs struct {
	service *service
}

// Endpoint says how another program reaches the MCP endpoint of cfg's profile, as McpService.Endpoint does. withheld, when not empty,
// keeps the key from the caller and says why.
func (v *Verbs) Endpoint(ctx context.Context, cfg *config.Config, withheld string) *mcpv1.EndpointResponse {
	return v.service.reached(ctx, cfg, withheld)
}

func (s *service) Mount(services *connect.Server) {
	mcpv1connect.RegisterMcpServiceHandler(services, s)
}

// Guards keeps adding and turning on tool servers, their credentials and their filters to the user. A probe runs the command of the
// server settings it is given, or of a saved server that is turned off, and a sign-in connects to the settings it is given and saves the
// tokens it gets, so both are kept to the user as well.
func (s *service) Guards() map[string]string {
	return map[string]string{
		mcpv1connect.McpServiceSaveProcedure:          server.CanLower,
		mcpv1connect.McpServiceEnableProcedure:        server.CanLower,
		mcpv1connect.McpServiceInstallConfigProcedure: server.CanLower,
		mcpv1connect.McpServiceGitInstallProcedure:    server.CanLower,
		mcpv1connect.McpServiceSaveBearerProcedure:    server.CanLower,
		mcpv1connect.McpServiceSaveKeyProcedure:       server.CanLower,
		mcpv1connect.McpServiceSetValueProcedure:      server.CanLower,
		mcpv1connect.McpServiceSetFilterProcedure:     server.CanLower,
		mcpv1connect.McpServiceProbeProcedure:         server.CanLower,
		mcpv1connect.McpServiceLoginProcedure:         server.CanLower,
		mcpv1connect.McpServiceAddProcedure:           server.CanLower,
		mcpv1connect.McpServiceSetToolsProcedure:      server.CanLower,
		mcpv1connect.McpServiceReconnectProcedure:     server.CanLower,
	}
}

// Close ends the sessions of the MCP endpoint and stops all active bridges and MCP server connections during shutdown.
func (s *service) Close() error {
	s.serving.Close()
	s.mu.Lock()
	for name, b := range s.bridges {
		b.stop()
		delete(s.bridges, name)
	}
	s.mu.Unlock()
	return s.manager.Close()
}

// scope resolves the requested profile config and verifies that session, if specified, belongs to that profile.
func (s *service) scope(ctx context.Context, profile, session string) (*config.Config, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil || session == "" {
		return cfg, err
	}
	store, err := s.sessions.Of(cfg)
	if err != nil {
		return nil, err
	}
	found, err := store.Get(ctx, session)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return nil, err
	case err != nil || found.GetProfile() != cfg.Profile():
		return nil, connect.NewError(connect.CodeNotFound, "Session "+session+" was not found in profile "+cfg.Profile()+". View sessions in /sessions.")
	}
	return cfg, nil
}

// own resolves the profile name for requests scoped to that profile's sign-ins and connections.
func (s *service) own(ctx context.Context, profile string) (string, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return "", err
	}
	return cfg.Profile(), nil
}

func table(text string) (map[string]any, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Invalid server settings JSON: "+err.Error()+".")
	}
	return m, nil
}

func encode(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func stringList(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, toString(item))
	}
	return out
}

func toString(v any) string {
	if v == nil {
		return ""
	}
	if text, ok := v.(string); ok {
		return text
	}
	data, _ := json.Marshal(v)
	return string(data)
}

func counts(m map[string]int) map[string]int32 {
	out := map[string]int32{}
	for k, v := range m {
		out[k] = int32(v)
	}
	return out
}

func (s *service) List(ctx context.Context, request *mcpv1.ListRequest) (*mcpv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	kept, statuses := s.manager.Listing(cfg)
	response := &mcpv1.ListResponse{Kept: kept, Rev: s.manager.Revision(cfg)}
	for _, status := range statuses {
		response.Servers = append(response.Servers, shown(cfg, status))
	}
	return response, nil
}

// shown converts a server's status to its wire form, preserving ${NAME} references while masking declared secrets (env vars, headers,
// OAuth client secrets, and key passphrases).
func shown(cfg *config.Config, status mcptools.Status) *mcpv1.Server {
	_, servers, _ := cfg.Setting(mcpconfig.Servers)
	raw, _ := config.Masked(servers, map[string]any{status.Name: status.Raw}).(map[string]any)[status.Name].(map[string]any)
	filter, _ := raw["tools"].(map[string]any)
	_, included := filter["include"].([]any)
	out := &mcpv1.Server{Name: status.Name, Transport: status.Transport, State: status.State, Error: status.Error, Tools: int32(status.Tools),
		Enabled: status.Enabled, Extension: status.Extension, Oauth: status.OAuth, SignedIn: status.SignedIn, Url: toString(raw["url"]),
		Command: toString(raw["command"]), Args: mcptools.Args(raw["args"]), Missing: status.Missing, Included: included, Include: stringList(filter["include"]),
		Exclude: stringList(filter["exclude"]), Auth: toString(raw["auth"]), Settings: encode(raw), Sampling: counts(status.Sampling),
		Elicitation: counts(status.Elicitation), Shown: status.Words(), Values: status.Reads, NeedsAuth: status.NeedsAuth}
	switch env := raw["env"].(type) {
	case []any:
		for _, item := range env {
			name, _, _ := strings.Cut(toString(item), "=")
			out.Env = append(out.Env, name)
		}
	case map[string]any:
		for name := range env {
			out.Env = append(out.Env, name)
		}
	}
	slices.Sort(out.Env)
	return out
}

func (s *service) Get(ctx context.Context, request *mcpv1.GetRequest) (*mcpv1.GetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	_, statuses := s.manager.Listing(cfg)
	at := slices.IndexFunc(statuses, func(status mcptools.Status) bool { return status.Name == request.GetName() })
	if at < 0 {
		return nil, connect.NewError(connect.CodeNotFound, "MCP server \""+request.GetName()+"\" not found. Send /mcp to list this profile's servers.")
	}
	response := &mcpv1.GetResponse{Server: redacted(shown(cfg, statuses[at]))}
	if request.GetProbe() {
		response.Probe = s.probe(ctx, cfg, request.GetName(), statuses[at].Raw, 0, nil)
	}
	return response, nil
}

// redacted masks the credentials a server's address, command and arguments may carry, in its fields and in its settings, for the
// single-server view. Declared secrets are already masked, and a key saved with SaveKey is only ever a ${NAME} reference there.
func redacted(out *mcpv1.Server) *mcpv1.Server {
	out.Url, out.Command = mcp.Redact(out.Url), mcp.Redact(out.Command)
	for i, arg := range out.Args {
		out.Args[i] = mcp.Redact(arg)
	}
	settings, err := table(out.Settings)
	if err != nil || settings == nil {
		return out
	}
	for _, key := range []string{"url", "command"} {
		if text, ok := settings[key].(string); ok {
			settings[key] = mcp.Redact(text)
		}
	}
	switch args := settings["args"].(type) {
	case string:
		settings["args"] = mcp.Redact(args)
	case []any:
		for i, arg := range args {
			args[i] = mcp.Redact(toString(arg))
		}
	}
	out.Settings = encode(settings)
	return out
}

func (s *service) Logout(ctx context.Context, request *mcpv1.LogoutRequest) (*mcpv1.LogoutResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	cleared, err := s.manager.Logout(cfg, request.GetName(), request.GetAll())
	if err != nil && len(cleared) == 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return &mcpv1.LogoutResponse{Cleared: cleared}, nil
}

func specs(list []mcp.EnvSpec) []*mcpv1.EnvSpec {
	out := make([]*mcpv1.EnvSpec, len(list))
	for i, spec := range list {
		out[i] = &mcpv1.EnvSpec{Name: spec.Name, Prompt: spec.Prompt, Required: spec.Required, Secret: spec.Secret, Default: spec.Default}
	}
	return out
}

func (s *service) Catalog(ctx context.Context, request *mcpv1.CatalogRequest) (*mcpv1.CatalogResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &mcpv1.CatalogResponse{}
	holding := s.manager.Holding(cfg)
	for _, entry := range s.manager.Catalog(cfg) {
		out := &mcpv1.Entry{Name: entry.Name, Description: entry.Description, Source: entry.Source, Transport: entry.Launch.Type, Url: entry.Launch.URL,
			Command: entry.Launch.Command, Args: entry.Launch.Args, Auth: entry.Auth.Type, Provider: entry.Auth.Provider, Requires: specs(entry.Auth.Env),
			PostInstall: entry.PostInstall, ConnectorSlug: entry.ConnectorSlug, FromSource: entry.Install != nil, DefaultEnabled: entry.Tools.Enabled,
			DefaultExcluded: entry.Tools.Excluded, HasOauthClient: entry.Auth.OAuth["client_id"] != nil, Problem: entry.Problem, Future: entry.Future,
			Manifest: entry.Manifest}
		if entry.Problem == "" {
			out.Missing = specs(holding.Missing(entry))
		}
		if stored := holding.Stored(entry.Name); stored != nil {
			out.Installed = true
			enabled, set := stored["enabled"]
			out.Enabled = !set || enabled == true || toString(enabled) == "true"
		}
		response.Entries = append(response.Entries, out)
	}
	return response, nil
}

func (s *service) Save(ctx context.Context, request *mcpv1.SaveRequest) (*mcpv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	settings, err := table(request.GetSettings())
	if err != nil {
		return nil, err
	}
	issues, err := s.manager.Save(cfg, request.GetName(), settings)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &mcpv1.SaveResponse{Issues: issues}, nil
}

func (s *service) Check(_ context.Context, request *mcpv1.CheckRequest) (*mcpv1.CheckResponse, error) {
	settings, err := table(request.GetSettings())
	if err != nil {
		return nil, err
	}
	return &mcpv1.CheckResponse{Issues: s.manager.Check(request.GetName(), settings)}, nil
}

func (s *service) Remove(ctx context.Context, request *mcpv1.RemoveRequest) (*mcpv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	var removed bool
	if request.GetPurge() {
		removed, err = s.manager.Uninstall(cfg, request.GetName())
	} else {
		removed, err = s.manager.Remove(cfg, request.GetName())
	}
	if err != nil {
		return nil, err
	}
	return &mcpv1.RemoveResponse{Removed: removed}, nil
}

func (s *service) Enable(ctx context.Context, request *mcpv1.EnableRequest) (*mcpv1.EnableResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := request.GetName()
	err = s.manager.Enable(cfg, name, request.GetEnabled())
	if err == nil {
		return &mcpv1.EnableResponse{}, nil
	}
	if !request.GetEnabled() || s.defines(cfg, name) {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	if err := s.adopt(ctx, cfg, name); err != nil {
		return nil, err
	}
	if err := s.manager.Enable(cfg, name, true); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	return &mcpv1.EnableResponse{}, nil
}

// defines reports whether the profile of cfg has an MCP server called name, saved in its settings or brought by an extension.
func (s *service) defines(cfg *config.Config, name string) bool {
	_, statuses := s.manager.Listing(cfg)
	return slices.ContainsFunc(statuses, func(status mcptools.Status) bool { return status.Name == name })
}

// adopt copies the MCP server name, which the profile of cfg does not define, from the profile the requesting window runs in, so a
// client editing another profile's tools can switch on a server it already set up. The entry is copied as written in that profile's
// settings: ${NAME} references stay references, and keys, sign-ins and values stay where they are, including a secret written into
// the entry itself (keyless). It goes through the same checks as Save, whose refusals it returns.
func (s *service) adopt(ctx context.Context, cfg *config.Config, name string) error {
	launch, err := server.Profile(ctx, s.config, "")
	if err != nil {
		return err
	}
	raw := s.manager.Stored(launch, name)
	if raw == nil || launch.Profile() == cfg.Profile() {
		return connect.NewError(connect.CodeNotFound, "MCP server "+name+" is not defined in profile "+cfg.Profile()+" or in profile "+
			launch.Profile()+". Add it first with /mcp add or /mcp install <entry>.")
	}
	if _, servers, ok := launch.Setting(mcpconfig.Servers); ok {
		shown, _ := config.Masked(servers, map[string]any{name: raw}).(map[string]any)
		raw, _ = keyless(raw, shown[name]).(map[string]any)
	}
	issues, err := s.manager.Save(cfg, name, raw)
	switch {
	case err != nil:
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	case len(issues) > 0:
		return connect.NewError(connect.CodeFailedPrecondition, strings.Join(issues, " "))
	}
	return nil
}

// keyless returns raw without the secret values written into it, given shown, the same value with its declared secrets masked. A
// secret that refers to a saved value (${NAME}, or "Bearer ${NAME}") stays, since the value it names stays in its own profile; a
// secret written out in full is left out, so the copy holds no key.
func keyless(raw, shown any) any {
	if shown == config.Hidden {
		if text, ok := raw.(string); ok && config.Referencing(text) {
			return raw
		}
		return nil
	}
	switch held := raw.(type) {
	case map[string]any:
		masked, _ := shown.(map[string]any)
		out := make(map[string]any, len(held))
		for key, value := range held {
			if kept := keyless(value, masked[key]); kept != nil {
				out[key] = kept
			}
		}
		return out
	case []any:
		masked, _ := shown.([]any)
		out := make([]any, 0, len(held))
		for i, value := range held {
			var mask any
			if i < len(masked) {
				mask = masked[i]
			}
			if kept := keyless(value, mask); kept != nil {
				out = append(out, kept)
			}
		}
		return out
	}
	return raw
}

func (s *service) Probe(ctx context.Context, request *mcpv1.ProbeRequest) (*mcpv1.ProbeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	settings, err := table(request.GetSettings())
	if err != nil {
		return nil, err
	}
	if settings == nil {
		if settings = s.manager.Settings(cfg, request.GetName()); settings == nil {
			return nil, connect.NewError(connect.CodeNotFound, "MCP server \""+request.GetName()+"\" not found. Send /mcp to list this profile's servers.")
		}
		if request.GetLive() {
			if live, ok := s.manager.Live(cfg, request.GetName()); ok {
				response := probed(live)
				response.Live = true
				s.signedIn(cfg, request.GetName(), settings, response)
				return response, nil
			}
		}
	}
	timeout := time.Duration(request.GetConnectTimeout() * float64(time.Second))
	return s.probe(ctx, cfg, request.GetName(), settings, timeout, request.GetValues()), nil
}

// probe connects to a server once and reports its tools, or the failure with its class and next step.
func (s *service) probe(ctx context.Context, cfg *config.Config, name string, settings map[string]any, timeout time.Duration, values map[string]string) *mcpv1.ProbeResponse {
	result, err := s.manager.Probe(ctx, cfg, name, settings, timeout, values)
	response := &mcpv1.ProbeResponse{Ok: err == nil, Initialized: result.Initialized, SchemaChars: counts(result.SchemaChars)}
	if err == nil {
		response = probed(result)
	} else {
		response.Error, response.NextStep = err.Error(), mcptools.NextStep(name, err)
		if failed, ok := errors.AsType[*mcptools.ProbeError](err); ok {
			response.Class = failed.Class
		}
	}
	s.signedIn(cfg, name, settings, response)
	return response
}

// signedIn marks whether the server signs in with OAuth and has saved tokens. A server that needs a sign-in it does not have is not ok,
// even when it answered without one, since its tool calls will be refused.
func (s *service) signedIn(cfg *config.Config, name string, settings map[string]any, response *mcpv1.ProbeResponse) {
	response.Oauth = toString(settings["auth"]) == "oauth"
	if !response.Oauth {
		return
	}
	response.SignedIn = s.manager.SignedIn(cfg, name)
	if response.Ok && !response.SignedIn {
		response.Ok, response.Class = false, "auth_required"
		response.Error = "MCP server " + name + " uses OAuth, but it is not signed in."
		response.NextStep = "Sign in with /mcp sign-in " + name + "."
	}
}

// probed converts a successful probe to its wire form.
func probed(result mcptools.Probe) *mcpv1.ProbeResponse {
	response := &mcpv1.ProbeResponse{Ok: true, Initialized: result.Initialized, SchemaChars: counts(result.SchemaChars), Tools: summaries(result.Tools)}
	if result.Prompts != nil {
		response.Prompts = new(int32(*result.Prompts))
	}
	if result.Resources != nil {
		response.Resources = new(int32(*result.Resources))
	}
	return response
}

// summaries converts probed tools to their wire form, with the behavior hints the server declares and whether its filter lets the
// agent use each.
func summaries(listed []mcptools.Summary) []*mcpv1.ToolSummary {
	var out []*mcpv1.ToolSummary
	for _, t := range listed {
		summary := &mcpv1.ToolSummary{Name: t.Name, Description: t.Description, Enabled: t.On}
		if h := t.Hints; h != nil && (h.ReadOnlyHint != nil || h.DestructiveHint != nil || h.IdempotentHint != nil || h.OpenWorldHint != nil) {
			summary.Hints = &mcpv1.ToolHints{ReadOnly: h.ReadOnlyHint, Destructive: h.DestructiveHint, Idempotent: h.IdempotentHint, OpenWorld: h.OpenWorldHint}
		}
		out = append(out, summary)
	}
	return out
}

func (s *service) SetFilter(ctx context.Context, request *mcpv1.SetFilterRequest) (*mcpv1.SetFilterResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	values := request.GetValues()
	if request.GetClear() {
		values = nil
	} else if values == nil {
		values = []string{}
	}
	if err := s.manager.SetFilter(cfg, request.GetName(), request.GetMode(), values); err != nil {
		return nil, connect.NewError(connect.CodeNotFound, err.Error())
	}
	return &mcpv1.SetFilterResponse{}, nil
}

func (s *service) SetValue(ctx context.Context, request *mcpv1.SetValueRequest) (*mcpv1.SetValueResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.manager.SetValue(cfg, request.GetName(), request.GetValue()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &mcpv1.SetValueResponse{}, nil
}

func (s *service) HasValue(ctx context.Context, request *mcpv1.HasValueRequest) (*mcpv1.HasValueResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &mcpv1.HasValueResponse{Set: s.manager.Value(cfg, request.GetName()) != ""}, nil
}

func (s *service) SaveBearer(ctx context.Context, request *mcpv1.SaveBearerRequest) (*mcpv1.SaveBearerResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	headers, err := s.manager.SaveBearer(cfg, request.GetName(), request.GetToken())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	return &mcpv1.SaveBearerResponse{Headers: encode(headers), Key: mcp.KeyEnv(request.GetName())}, nil
}

func (s *service) SaveKey(ctx context.Context, request *mcpv1.SaveKeyRequest) (*mcpv1.SaveKeyResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	variable, err := s.manager.SaveKey(cfg, request.GetName(), request.GetValue(), request.GetEnvVar())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	response := &mcpv1.SaveKeyResponse{EnvVar: variable}
	_, statuses := s.manager.Listing(cfg)
	if at := slices.IndexFunc(statuses, func(status mcptools.Status) bool { return status.Name == request.GetName() }); at >= 0 {
		response.Server = redacted(shown(cfg, statuses[at]))
	}
	return response, nil
}

func (s *service) InstallConfig(ctx context.Context, request *mcpv1.InstallConfigRequest) (*mcpv1.InstallConfigResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	entry, ok := s.manager.Entry(cfg, request.GetEntry())
	if !ok {
		return nil, connect.NewError(connect.CodeNotFound, "Catalog entry \""+request.GetEntry()+"\" not found. Send /mcp catalog for the entries.")
	}
	return &mcpv1.InstallConfigResponse{Settings: encode(s.manager.InstallConfig(cfg, entry, request.GetInstallDir(), request.GetValues()))}, nil
}

// GitInstall clones a catalog entry and runs its setup steps once per request ID.
func (s *service) GitInstall(ctx context.Context, request *mcpv1.GitInstallRequest) (*mcpv1.GitInstallResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.gitInstalls.Once(ctx, scoped(cfg.Profile(), request.GetEntry()), id, func() (*mcpv1.GitInstallResponse, error) {
		entry, ok := s.manager.Entry(cfg, request.GetEntry())
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, "Catalog entry \""+request.GetEntry()+"\" not found.")
		}
		var out bytes.Buffer
		dir, err := s.manager.GitInstall(detached(ctx, id), cfg, entry, &out)
		response := &mcpv1.GitInstallResponse{Dir: dir, Output: out.String()}
		if err != nil {
			response.Error = err.Error()
			if failed, ok := errors.AsType[*mcptools.InstallError](err); ok {
				response.Class = failed.Class
			}
		}
		return response, nil
	})
}

func (s *service) Login(ctx context.Context, request *mcpv1.LoginRequest, stream mcpv1connect.McpServiceLoginServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	settings, err := table(request.GetSettings())
	if err != nil {
		return err
	}
	var signin *mcptools.Signin
	if settings != nil {
		signin, err = s.manager.LoginWith(cfg, request.GetName(), settings, request.GetFlow(), request.GetClientRedirect())
	} else {
		signin, err = s.manager.Login(cfg, request.GetName(), request.GetFlow(), request.GetClientRedirect())
	}
	if err != nil {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	if err := stream.Send(&mcpv1.LoginEvent{Id: signin.ID}); err != nil {
		signin.Cancel(err)
		return err
	}
	link, code, err := signin.Prepared(ctx)
	if err == nil && link != "" {
		if err := stream.Send(&mcpv1.LoginEvent{Id: signin.ID, Link: link, Code: code, Redirect: signin.Login.Redirect(), Note: signin.Login.Note()}); err != nil {
			signin.Cancel(err)
			return err
		}
	}
	select {
	case <-signin.Done:
	case <-ctx.Done():
		signin.Cancel(errors.New("Sign-in canceled."))
		<-signin.Done
	}
	event := &mcpv1.LoginEvent{Id: signin.ID, Done: true, Tools: int32(signin.Tools), NoToken: signin.NoToken, Listed: summaries(signin.Listed),
		DiscoveryError: signin.Discovery}
	if signin.Err != nil {
		event.Error = signin.Reason()
	}
	return stream.Send(event)
}

// Callback hands the address the browser was sent back to over to a sign-in once per request ID.
func (s *service) Callback(ctx context.Context, request *mcpv1.CallbackRequest) (*mcpv1.CallbackResponse, error) {
	profile, err := s.own(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.callbacks.Once(ctx, scoped(profile, request.GetId()), request.GetRequestId(), func() (*mcpv1.CallbackResponse, error) {
		signin, ok := s.manager.Signin(profile, request.GetId())
		if !ok {
			return nil, connect.NewError(connect.CodeNotFound, "Sign-in session has expired or finished.")
		}
		if err := signin.Login.Deliver(request.GetPasted()); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		return &mcpv1.CallbackResponse{}, nil
	})
}

func (s *service) CancelLogin(ctx context.Context, request *mcpv1.CancelLoginRequest) (*mcpv1.CancelLoginResponse, error) {
	profile, err := s.own(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if signin, ok := s.manager.Signin(profile, request.GetId()); ok {
		signin.Cancel(errors.New("Sign-in canceled by user."))
	}
	return &mcpv1.CancelLoginResponse{}, nil
}

// Reload reconnects the profile's MCP servers once per request ID.
func (s *service) Reload(ctx context.Context, request *mcpv1.ReloadRequest) (*mcpv1.ReloadResponse, error) {
	cfg, err := s.scope(ctx, request.GetProfile(), request.GetSession())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.reloads.Once(ctx, scoped(cfg.Profile(), request.GetSession()), id, func() (*mcpv1.ReloadResponse, error) {
		switch {
		case request.GetAlways():
			if err := cfg.In(cfg.Profile()).Set(mcpconfig.ReloadConfirm, false); err != nil {
				return nil, err
			}
		case request.GetAsk() && cfg.GetBool(mcpconfig.ReloadConfirm):
			return &mcpv1.ReloadResponse{ConfirmRequired: true, Message: mcptools.ReloadWarning}, nil
		}
		ctx := detached(ctx, id)
		r := s.manager.Reload(ctx, cfg, request.GetRev())
		response := &mcpv1.ReloadResponse{Reconnected: r.Reconnected, Added: r.Added, Removed: r.Removed, Failed: r.Failed,
			Tools: int32(r.Tools), Servers: int32(r.Servers), LoadedRev: r.Rev, Coalesced: r.Coalesced}
		if session := request.GetSession(); session != "" {
			response.SessionServers = s.sessionServers(ctx, cfg, session, r.Live)
		}
		return response, nil
	})
}

// sessionServers returns the connected servers whose tools the session's tool selection holds.
func (s *service) sessionServers(ctx context.Context, cfg *config.Config, session string, connected []string) []string {
	store, err := s.sessions.Of(cfg)
	if err != nil {
		return nil
	}
	found, err := store.Get(ctx, session)
	if err != nil {
		return nil
	}
	held := s.tools.Select(cfg, found.GetSurface()).Tools
	var out []string
	for _, name := range connected {
		if slices.ContainsFunc(s.manager.ServerTools(cfg, name), func(tool string) bool { _, ok := held[tool]; return ok }) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// operation converts a frame or snapshot of a connection operation to its wire form, and the mark after a watch's opening snapshots to a
// frame with listed alone.
func operation(op *connections.Operation) *mcpv1.Operation {
	if op.Listed {
		return &mcpv1.Operation{Listed: true}
	}
	out := &mcpv1.Operation{Id: op.ID, Session: op.Session, Action: op.Action, Settled: string(op.Settled), Seq: int32(op.Seq), ToolCall: op.ToolCall,
		TimeoutSeconds: connections.Lifetime.Seconds()}
	if !op.Deadline.IsZero() {
		out.Deadline = timestamppb.New(op.Deadline)
	}
	if !op.SettledAt.IsZero() {
		out.SettledAt = timestamppb.New(op.SettledAt)
	}
	if op.Display != nil {
		out.Display = &mcpv1.Display{Suggested: op.Display.Suggested}
	}
	if c := op.Change; c != nil {
		out.Change = &mcpv1.Change{Target: c.Target, From: string(c.From), To: string(c.To), Actor: string(c.Actor), Detail: c.Detail}
	}
	for _, t := range op.Targets {
		target := &mcpv1.Target{Name: t.Name, Action: t.Action, State: string(t.State), Detail: t.Detail, Instructions: t.Instructions,
			ConnectUrl: t.ConnectURL, Required: specs(t.Required), Tools: t.Tools, DiscoveryError: t.DiscoveryError, Signin: t.Signin,
			Kind: string(t.Kind), Resolved: t.Resolved()}
		if t.State == connections.Initiated {
			target.Phase = t.Phase
		}
		if l := t.Launch; l != nil {
			target.Launch = &mcpv1.Launch{Kind: l.Kind, Target: l.Target, Env: l.Env, Cwd: l.Cwd}
		}
		out.Targets = append(out.Targets, target)
	}
	return out
}

// refused converts an operation refusal to an RPC error carrying its reason as a Refusal detail.
func refused(err error) error {
	refusal, ok := errors.AsType[*connections.Refusal](err)
	if !ok {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	code := connect.CodeFailedPrecondition
	switch refusal.Reason {
	case connections.InvalidParams, connections.InvalidAnswer:
		code = connect.CodeInvalidArgument
	case connections.UnknownOperation, connections.UnknownTarget:
		code = connect.CodeNotFound
	case connections.ConnectorsUnavailable:
		code = connect.CodePermissionDenied
	}
	out := connect.NewError(code, refusal.Message)
	if detail, err := connectproto.NewErrorDetail(&mcpv1.Refusal{Reason: refusal.Reason}); err == nil {
		out = out.WithDetail(detail)
	}
	return out
}

// find resolves the operation a prompt request names. A session limits the lookup to that session's own operation once the session is known
// to belong to the profile; with no session the id is found in any session of the profile. It also returns the profile config the
// operation runs under.
func (s *service) find(ctx context.Context, profile, session, id string) (*config.Config, *connections.Operation, error) {
	cfg, err := s.scope(ctx, profile, session)
	if err != nil {
		return nil, nil, err
	}
	live := s.manager.Operations()
	var op *connections.Operation
	if session != "" {
		op = live.Get(cfg.Profile(), session, id)
	} else {
		op = live.ByID(cfg.Profile(), id)
	}
	if op == nil {
		return nil, nil, refused(&connections.Refusal{Reason: connections.UnknownOperation, Message: "No open connection operation has that id."})
	}
	return cfg, op, nil
}

func (s *service) Watch(ctx context.Context, request *mcpv1.WatchRequest, stream mcpv1connect.McpServiceWatchServerStream) error {
	cfg, err := s.scope(ctx, request.GetProfile(), request.GetSession())
	if err != nil {
		return err
	}
	s.manager.Start(cfg)
	for op := range s.manager.Operations().Watch(ctx, cfg.Profile(), request.GetSession()) {
		if err := stream.Send(operation(op)); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *service) Snapshot(ctx context.Context, request *mcpv1.SnapshotRequest) (*mcpv1.Operation, error) {
	_, op, err := s.find(ctx, request.GetProfile(), request.GetSession(), request.GetId())
	if err != nil {
		return nil, err
	}
	return operation(op.Snapshot()), nil
}

// Respond answers a connection prompt once per request ID. The prompt is looked up inside the request ID's record, so a repeat of an
// answer that ended the prompt gets that answer rather than a prompt that is gone.
func (s *service) Respond(ctx context.Context, request *mcpv1.RespondRequest) (*mcpv1.RespondResponse, error) {
	profile, err := s.own(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(profile, request.GetSession(), request.GetId())
	return s.responses.Once(ctx, scope, request.GetRequestId(), func() (*mcpv1.RespondResponse, error) {
		_, op, err := s.find(ctx, request.GetProfile(), request.GetSession(), request.GetId())
		if err != nil {
			return nil, err
		}
		answer := connections.Answer{Continue: request.GetSettle(), Said: request.GetSaid()}
		for _, a := range request.GetAnswers() {
			status := strings.ToLower(strings.TrimSpace(a.GetStatus()))
			if status != connections.Approved && status != connections.Skip {
				return nil, refused(&connections.Refusal{Reason: connections.InvalidAnswer, Message: "A connection answer must approve or skip each target."})
			}
			answer.Targets = append(answer.Targets, connections.TargetAnswer{Name: a.GetName(), Status: status, Detail: a.GetDetail(), Env: a.GetEnv()})
		}
		settled, err := connections.Respond(op, answer)
		if err != nil {
			return nil, refused(err)
		}
		return &mcpv1.RespondResponse{Settled: settled}, nil
	})
}

func (s *service) Wake(ctx context.Context, request *mcpv1.WakeRequest) (*mcpv1.WakeResponse, error) {
	_, op, err := s.find(ctx, request.GetProfile(), request.GetSession(), request.GetId())
	if err != nil {
		return nil, err
	}
	op.Wake()
	return &mcpv1.WakeResponse{}, nil
}

// Retry runs failed targets of an operation again when the user asks to try them again, once per request ID. It needs
// manage_connections among the session's tools.
func (s *service) Retry(ctx context.Context, request *mcpv1.RetryRequest) (*mcpv1.RetryResponse, error) {
	profile, err := s.own(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(profile, request.GetSession(), request.GetId())
	return s.retries.Once(ctx, scope, request.GetRequestId(), func() (*mcpv1.RetryResponse, error) {
		cfg, op, err := s.find(ctx, request.GetProfile(), request.GetSession(), request.GetId())
		if err != nil {
			return nil, err
		}
		if err := s.connectable(ctx, cfg, op.Session); err != nil {
			return nil, err
		}
		if err := connections.Reissue(op, request.GetNames()); err != nil {
			return nil, refused(err)
		}
		return &mcpv1.RetryResponse{Operation: operation(op.Snapshot())}, nil
	})
}

// connectable refuses connection work where manage_connections is unavailable: safe mode, or a session whose tools leave it out.
func (s *service) connectable(ctx context.Context, cfg *config.Config, session string) error {
	unavailable := refused(&connections.Refusal{Reason: connections.ConnectorsUnavailable, Message: "Connections are not available in this session."})
	def, ok := s.tools.Def(mcptools.Manage)
	if !ok || (def.Check != nil && !def.Check(&tools.Env{Config: cfg})) {
		return unavailable
	}
	if session == "" {
		return nil
	}
	store, err := s.sessions.Of(cfg)
	if err != nil {
		return err
	}
	found, err := store.Get(ctx, session)
	if err != nil {
		return unavailable
	}
	if _, held := s.tools.Select(cfg, found.GetSurface()).Tools[mcptools.Manage]; !held {
		return unavailable
	}
	return nil
}
