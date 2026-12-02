package api

import (
	"cmp"
	"net/http"
	"slices"
	"time"

	"github.com/spf13/cast"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// What the API calls itself to the programs that ask
const product = "icebath-agent"

// Name of the profile every icebath starts with, which gives the agent no name of its own
const firstProfile = "default"

// What a program learns of the API without asking the agent anything
func (a *API) basics() []Route {
	return []Route{
		{Name: "health", Method: http.MethodGet, Path: "/health", Handle: a.health, Open: true},
		{Name: "health_v1", Method: http.MethodGet, Path: "/v1/health", Handle: a.health, Open: true},
		{Name: "models", Method: http.MethodGet, Path: "/v1/models", Handle: a.models},
		{Name: "capabilities", Method: http.MethodGet, Path: "/v1/capabilities", Handle: a.capabilities},
	}
}

// Says the server is up
func (a *API) health(w http.ResponseWriter, _ *http.Request, _ *config.Config) error {
	Write(w, http.StatusOK, map[string]any{"status": "ok", "platform": product, "version": provider.Version()})
	return nil
}

// Name the agent of the profile goes by among the models, as programs are told it: the one its settings give as the person wrote it,
// every ${NAME} kept, else the name of the profile unless it is the first one, else the name every icebath has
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

// Whether a program that asks for the model names the agent of the profile: by the name it is told, or by what the name its settings
// give reads as
func agentNamed(cfg *config.Config, model string) bool {
	return model == modelName(cfg) || model != "" && model == cfg.GetString(apiconfig.ModelName)
}

// A model another name of the profile's settings stands for, with how hard it thinks and how fast it answers under the name
type modelRoute struct {
	Provider, Model, Effort, Speed string
}

// The other names a program can ask for as its model, each with what answers under it as it is read for use, in the order of their names
func modelRoutes(cfg *config.Config) (names []string, routes map[string]modelRoute) {
	return routesOf(cfg.Get(apiconfig.ModelRoutes))
}

// The same names, each with what answers under it as the person wrote it, every ${NAME} kept: what programs are told of them
func shownRoutes(cfg *config.Config) (names []string, routes map[string]modelRoute) {
	return routesOf(cfg.Written(apiconfig.ModelRoutes))
}

// Names of the table of other model names, each with what answers under it, in the order of their names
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

// Lists the models a program can ask for: the agent under its name, each other name its settings give, and, where the profile lets
// programs name any model, every model of its providers that are ready, each as provider and model with a slash between them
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
	// A program is told the models of the providers it may name as far as they can be listed, the names of the profile's own still
	// listed when they can't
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

// Tells what the API can do and where each thing is asked for
func (a *API) capabilities(w http.ResponseWriter, _ *http.Request, cfg *config.Config) error {
	endpoints := map[string]any{}
	for _, served := range a.routes() {
		endpoints[served.Name] = map[string]any{"method": served.Method, "path": served.Path}
	}
	has := func(name string) bool { _, ok := endpoints[name]; return ok }
	Write(w, http.StatusOK, map[string]any{
		"object": "icebath.api_server.capabilities", "platform": product, "version": provider.Version(), "model": modelName(cfg),
		"profile": cfg.Profile(),
		"auth":    map[string]any{"type": "bearer", "required": true},
		"runtime": map[string]any{"mode": "server_agent", "tool_execution": "server", "split_runtime": false,
			"description": "The API runs the agent of the profile on the computer of the server, where its tools run too."},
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
		},
		"endpoints": endpoints,
	})
	return nil
}
