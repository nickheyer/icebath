package api

import (
	"cmp"
	"net/http"
	"slices"
	"time"

	"github.com/spf13/cast"

	apiconfig "github.com/lotekrelay/icebath/v2/internal/api/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Platform identifier reported in health and capabilities responses.
const product = "icebath-agent"

// Default profile name, which falls back to DefaultModelName when ModelName is unset.
const firstProfile = "default"

// basics returns health, model listing, and capabilities endpoints.
func (a *API) basics() []Route {
	return []Route{
		{Name: "health", Method: http.MethodGet, Path: "/health", Handle: a.health, Open: true},
		{Name: "health_v1", Method: http.MethodGet, Path: "/v1/health", Handle: a.health, Open: true},
		{Name: "models", Method: http.MethodGet, Path: "/v1/models", Handle: a.models},
		{Name: "capabilities", Method: http.MethodGet, Path: "/v1/capabilities", Handle: a.capabilities},
	}
}

// health returns server status and version metadata.
func (a *API) health(w http.ResponseWriter, _ *http.Request, _ *config.Config) error {
	Write(w, http.StatusOK, map[string]any{"status": "ok", "platform": product, "version": provider.Version()})
	return nil
}

// modelName returns the display model name for the profile, preserving unexpanded ${VAR} references.
func modelName(cfg *config.Config) string {
	if cfg.GetString(apiconfig.ModelName) != "" {
		return cast.ToString(cfg.Written(apiconfig.ModelName))
	}
	profile := cfg.Profile()
	if profile == firstProfile {
		profile = ""
	}
	return cmp.Or(profile, apiconfig.DefaultModelName)
}

// agentNamed reports whether model matches the profile's display or expanded agent model name.
func agentNamed(cfg *config.Config, model string) bool {
	return model == modelName(cfg) || model != "" && model == cfg.GetString(apiconfig.ModelName)
}

// modelRoute maps a configured model alias to its target provider, model, effort, and speed.
type modelRoute struct {
	Provider, Model, Effort, Speed string
}

// modelRoutes returns configured model aliases sorted by name with expanded env vars.
func modelRoutes(cfg *config.Config) (names []string, routes map[string]modelRoute) {
	return routesOf(cfg.Get(apiconfig.ModelRoutes))
}

// shownRoutes returns configured model aliases sorted by name with unexpanded ${VAR} references preserved.
func shownRoutes(cfg *config.Config) (names []string, routes map[string]modelRoute) {
	return routesOf(cfg.Written(apiconfig.ModelRoutes))
}

// routesOf extracts and sorts model routes from a raw config map.
func routesOf(table any) (names []string, routes map[string]modelRoute) {
	routes = map[string]modelRoute{}
	for name, value := range cast.ToStringMap(table) {
		fields := cast.ToStringMapString(value)
		routes[name] = modelRoute{Provider: fields[apiconfig.RouteProvider], Model: fields[apiconfig.RouteModel], Effort: fields[apiconfig.RouteEffort],
			Speed: fields[apiconfig.RouteSpeed]}
		names = append(names, name)
	}
	slices.Sort(names)
	return names, routes
}

// models lists the profile agent model, configured aliases, and (if direct requests are enabled) provider models.
func (a *API) models(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	now := time.Now().Unix()
	name := modelName(cfg)
	model := func(id, root string, parent any) map[string]any {
		return map[string]any{"id": id, "object": "model", "created": now, "owned_by": "icebath", "permission": []any{}, "root": root,
			"parent": parent}
	}
	data := []any{model(name, name, nil)}
	names, routes := shownRoutes(cfg)
	for _, other := range names {
		if other != name {
			data = append(data, model(other, cmp.Or(routes[other].Model, other), name))
		}
	}
	// Best-effort append of direct provider models. Profile models remain listed even if provider lookup fails.
	if cfg.GetBool(apiconfig.DirectModels) {
		rows, _, _, _ := a.offered(r.Context(), cfg, false, false)
		for _, row := range rows {
			for _, id := range row["models"].([]string) {
				direct := model(row["slug"].(string)+"/"+id, id, nil)
				direct["owned_by"] = row["slug"]
				data = append(data, direct)
			}
		}
	}
	Write(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	return nil
}

// capabilities returns supported API features and endpoint definitions for the profile.
func (a *API) capabilities(w http.ResponseWriter, _ *http.Request, cfg *config.Config) error {
	endpoints := map[string]any{}
	for _, served := range a.routes() {
		endpoints[served.Name] = map[string]any{"method": served.Method, "path": served.Path}
	}
	// Registrants that serve an endpoint of their own on the server's listener, such as the MCP endpoint, describe it too.
	for _, registrant := range a.all() {
		if advertiser, ok := registrant.(Advertiser); ok {
			for name, endpoint := range advertiser.Advertised(cfg) {
				endpoints[name] = endpoint
			}
		}
	}
	has := func(name string) bool { _, ok := endpoints[name]; return ok }
	_, bots := a.botChats()
	Write(w, http.StatusOK, map[string]any{
		"object": "icebath.api_server.capabilities", "platform": product, "version": provider.Version(), "model": modelName(cfg),
		"profile": cfg.Profile(),
		"auth":    map[string]any{"type": "bearer", "required": true},
		"runtime": map[string]any{"mode": "server_agent", "tool_execution": "server", "split_runtime": false,
			"description": "The API runs the profile's agent and tools on the server host."},
		"features": map[string]any{
			"chat_completions": has("chat_completions"), "chat_completions_streaming": has("chat_completions"),
			"responses_api": has("responses"), "responses_streaming": has("responses"), "conversation_history": has("responses"),
			"run_submission": has("runs"), "run_status": has("run_status"), "run_events_sse": has("run_events"), "run_stop": has("run_stop"),
			"run_steer": has("run_steer"), "run_approval_response": has("run_approval"), "run_clarify_response": has("run_clarify"),
			"run_unknown_resolution": has("run_unknown_resolution"),
			"runs_idempotency":       map[string]any{"supported": true, "durable": true, "retention_seconds": int64(replayKept.Seconds())},
			"approval_events":        true, "reasoning_streaming": true, "tool_progress_events": cfg.GetBool(apiconfig.ToolProgress),
			"sessions": has("sessions"), "session_resources": has("sessions"), "session_chat": has("session_chat"),
			"session_chat_streaming": has("session_chat_stream"), "session_fork": has("session_fork"),
			"session_model_lock": has("session_model_lock"), "model_options": has("model_options"), "skills_api": has("skills"),
			"toolsets_api": has("toolsets"), "jobs": has("jobs"), "jobs_admin": has("job_create"), "platform_events": has("platform_events_post"),
			"profile_prefix": true, "direct_model_requests": cfg.GetBool(apiconfig.DirectModels),
			"cors":            len(cfg.GetStringSlice(apiconfig.CORSOrigins)) > 0,
			"admin_config_rw": false, "memory_write_api": false, "audio_api": false, "realtime_voice": false,
			"session_continuity_header": sessionHeader, "session_key_header": keyHeader,
			"bot_chat_delivery": bots, "turn_author": true, "runs_owner_scope": true,
			"responses_idempotency": map[string]any{"supported": true, "durable": true, "retention_seconds": int64(replayKept.Seconds())},
		},
		"endpoints": endpoints,
	})
	return nil
}
