package api

import (
	"cmp"
	"context"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/toolsearch"
)

// offers returns discovery and health endpoints for skills, toolsets, model options, and detailed health.
func (a *API) offers() []Route {
	return []Route{
		{Name: "skills", Method: http.MethodGet, Path: "/v1/skills", Handle: a.listSkills},
		{Name: "toolsets", Method: http.MethodGet, Path: "/v1/toolsets", Handle: a.listToolsets},
		{Name: "model_options", Method: http.MethodGet, Path: "/api/model/options", Handle: a.modelOptions},
		{Name: "health_detailed", Method: http.MethodGet, Path: "/health/detailed", Handle: a.healthDetailed},
	}
}

// listSkills lists all available skills for the profile and whether each is enabled for API sessions.
func (a *API) listSkills(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	data := []any{}
	if a.skills != nil {
		scope := a.skills.Scope(cfg, "")
		if err := scope.Seed(r.Context()); err != nil {
			return err
		}
		// Compute skill availability once for the listing.
		standing := scope.Standing(Source)
		told := func(load, name, description, category string) {
			state := standing.State(load, name)
			var folder any
			if category != "" {
				folder = category
			}
			data = append(data, map[string]any{"name": load, "description": strs.Line(description), "category": folder,
				"enabled": state != skills.Off && state != skills.OffHere})
		}
		for _, entry := range scope.Loadable(true) {
			told(entry.Load, entry.Name, entry.Description, entry.Category)
		}
		for _, plugin := range scope.Plugins() {
			if skills.Supported(plugin.Frontmatter) {
				told(plugin.Qualified(), plugin.Qualified(), plugin.Description, "plugin")
			}
		}
	}
	Write(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	return nil
}

// listToolsets lists profile toolsets and composite toolsets with availability and configuration status.
func (a *API) listToolsets(w http.ResponseWriter, _ *http.Request, cfg *config.Config) error {
	data := []any{}
	if a.tools != nil {
		defs, lacking := a.tools.Lacks(cfg)
		headings, disabled := tools.Groups(defs), cfg.GetStringSlice(toolsconfig.Disabled)
		// Determine which tools are enabled for API sessions.
		place := a.tools.Select(cfg, Source)
		sets, lacked := map[string][]tools.Def{}, map[string]string{}
		for i, def := range defs {
			// Exclude tool-search bridge tools from normal toolset listings.
			if toolsearch.Bridge(def.Name) {
				continue
			}
			sets[def.Toolset] = append(sets[def.Toolset], def)
			if _, seen := lacked[def.Name]; !seen {
				lacked[def.Name] = lacking[i]
			}
		}
		names := make([]string, 0, len(sets))
		for name := range sets {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			held := sets[name]
			slices.SortFunc(held, func(x, y tools.Def) int { return cmp.Compare(x.Name, y.Name) })
			enabled, configured := false, true
			listed, details, does := make([]string, 0, len(held)), make([]any, 0, len(held)), make([]string, 0, len(held))
			for _, def := range held {
				on, lacks := !slices.Contains(disabled, def.Name) && place.Holds(def.Name), lacked[def.Name]
				enabled, configured = enabled || on, configured && (!on || lacks == "")
				listed = append(listed, def.Name)
				details = append(details, map[string]any{"name": def.Name, "title": def.Label(), "description": def.About, "enabled": on,
					"available": lacks == "", "lacks": lacks})
				if def.About != "" {
					does = append(does, def.About)
				}
			}
			data = append(data, map[string]any{"name": name, "label": headings[name], "description": strings.Join(does, ". "),
				"enabled": enabled, "configured": configured, "tools": listed, "details": details})
		}
		for _, set := range a.tools.Sets(cfg).List() {
			if len(set.Members) == 0 {
				continue
			}
			resolved := slices.Sorted(maps.Keys(set.Tools))
			enabled := slices.ContainsFunc(resolved, func(name string) bool { return !slices.Contains(disabled, name) && place.Holds(name) })
			problems := append(slices.Clone(set.Missing), set.Cycle)
			data = append(data, map[string]any{"name": set.Name, "label": set.Title, "description": set.About, "enabled": enabled,
				"configured": set.Cycle == "" && len(set.Missing) == 0, "tools": resolved, "composite": true, "members": set.Members,
				"own": set.Own, "problems": slices.DeleteFunc(problems, func(text string) bool { return text == "" })})
		}
	}
	Write(w, http.StatusOK, map[string]any{"object": "list", "data": data})
	return nil
}

// offered queries configured providers and their models concurrently, returning provider rows and the profile's default provider/model.
func (a *API) offered(ctx context.Context, cfg *config.Config, refresh, every bool) ([]map[string]any, string, string, error) {
	listing := a.listing
	if listing == nil {
		return nil, "", "", &failure{Status: http.StatusInternalServerError, Kind: serverError, Code: "model_options_failed",
			Message: "Provider listing is unavailable, so no models can be returned."}
	}
	listed, err := listing.List(ctx, &providerv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		log.Error().Str("profile", cfg.Profile()).Err(err).Msg("Failed to list providers for API")
		return nil, "", "", &failure{Status: http.StatusInternalServerError, Kind: serverError, Code: "model_options_failed",
			Message: "Failed to list providers. " + strs.Full(err.Error())}
	}
	var current, main string
	if agent, ok := capability[Agent](&a.Registry); ok {
		current, main = agent.Main(cfg)
	}
	// Query ready providers concurrently since model discovery may make network requests.
	var rows []map[string]any
	var asking sync.WaitGroup
	for _, one := range listed.GetProviders() {
		if !one.GetReady() && !every || one.GetHidden() {
			continue
		}
		row := map[string]any{"slug": one.GetName(), "name": one.GetDisplayName(), "kind": one.GetSpec(), "description": one.GetDescription(),
			"is_current": one.GetName() == current, "is_user_defined": !one.GetKnown(), "authenticated": one.GetReady(), "state": one.GetState(),
			"api_url": one.GetBaseUrl(), "api_mode": one.GetApiMode(), "default_model": one.GetDefaultModel(), "local": one.GetLocal(),
			"aggregator": one.GetAggregator(), "key_env": append([]string{}, one.GetKeyEnv()...), "aliases": append([]string{}, one.GetAliases()...),
			"models": []string{}, "total_models": 0, "source": "provider", "warning": nil}
		rows = append(rows, row)
		if !one.GetReady() {
			row["warning"], row["source"] = one.GetWhy(), "unconfigured"
			continue
		}
		asking.Go(func() {
			offered, err := listing.Models(ctx, &providerv1.ModelsRequest{Provider: one.GetName(), Profile: cfg.Profile(), Refresh: refresh})
			if err != nil {
				row["warning"] = strs.Full(err.Error())
				return
			}
			row["models"], row["total_models"] = append([]string{}, offered.GetModels()...), len(offered.GetModels())
			// Mark fallback listings from models.dev when the provider did not return live models.
			if offered.GetFallback() {
				row["source"] = "models.dev"
			}
			if offered.GetUnlisted() != "" {
				row["warning"] = offered.GetUnlisted()
			}
			capabilities, pricing, notes := map[string]any{}, map[string]any{}, map[string]any{}
			for _, model := range offered.GetDetails() {
				known := map[string]any{"context": model.GetContext(), "max_output": model.GetMaxOutput(), "abilities": model.GetAbilities(),
					"efforts": append([]string{}, model.GetEfforts()...), "mandatory_reasoning": model.GetMandatoryReasoning()}
				if model.Reasoning != nil {
					known["reasoning"] = model.GetReasoning()
				}
				capabilities[model.GetId()] = known
				if model.GetInputPrice() != "" || model.GetOutputPrice() != "" {
					pricing[model.GetId()] = map[string]any{"input": model.GetInputPrice(), "output": model.GetOutputPrice(),
						"cache": model.GetCacheReadPrice()}
				}
				if model.GetNote() != "" {
					notes[model.GetId()] = model.GetNote()
				}
			}
			row["capabilities"], row["pricing"], row["notes"] = capabilities, pricing, notes
		})
	}
	asking.Wait()
	return rows, current, main, nil
}

// modelOptions lists configured providers, models, and aliases for model selection UIs.
func (a *API) modelOptions(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	query := r.URL.Query()
	rows, current, main, err := a.offered(r.Context(), cfg, Flag(query.Get("refresh"), false), Flag(query.Get("include_unconfigured"), true))
	if err != nil {
		return err
	}
	providers := make([]any, 0, len(rows))
	for _, row := range rows {
		providers = append(providers, row)
	}
	names, routes := shownRoutes(cfg)
	named := make([]any, 0, len(names))
	for _, name := range names {
		named = append(named, map[string]any{"name": name, "provider": routes[name].Provider, "model": routes[name].Model,
			"reasoning_effort": routes[name].Effort, "service_tier": routes[name].Speed})
	}
	Write(w, http.StatusOK, map[string]any{"object": "icebath.model_options", "provider": current, "model": main, "providers": providers,
		"agent": modelName(cfg), "routes": named, "direct_model_requests": cfg.GetBool(apiconfig.DirectModels)})
	return nil
}

// healthDetailed returns profile readiness, gateway connection status, active runs, and service health.
func (a *API) healthDetailed(w http.ResponseWriter, _ *http.Request, cfg *config.Config) error {
	profile := cfg.Profile()
	platforms, problems := map[string]any{}, []string{}
	if a.apps != nil {
		for _, status := range a.apps.Statuses(profile) {
			if !status.Wanted {
				continue
			}
			state := status.State
			switch {
			case !status.Here:
				state = "elsewhere"
			case state == "":
				state = "disconnected"
			}
			app := map[string]any{"title": status.Platform.Title, "state": state}
			if !status.Since.IsZero() {
				app["updated_at"] = status.Since.UTC().Format(time.RFC3339)
			}
			if status.Problem != "" {
				app["error_message"] = status.Problem
			}
			if status.Note != "" {
				app["note"] = status.Note
			}
			if !status.Next.IsZero() {
				app["retry_at"] = status.Next.UTC().Format(time.RFC3339)
			}
			if status.Identity.ID != "" || status.Identity.Name != "" {
				app["identity"] = map[string]any{"id": status.Identity.ID, "name": status.Identity.Name}
			}
			if state == gateway.Failed {
				problems = append(problems, status.Platform.Title+" is not connected: "+strs.Filled(status.Problem, "the last connection attempt failed")+".")
			}
			platforms[status.Platform.Name] = app
		}
	}
	a.mu.Lock()
	answering, tracked := a.answering[profile], 0
	for _, run := range a.live {
		if run.profile == profile {
			tracked++
		}
	}
	a.mu.Unlock()
	limit := cfg.GetInt(apiconfig.MaxRuns)
	served := map[string]any{"state": "connected", "enabled": cfg.GetBool(apiconfig.Enabled), "active_runs": answering, "max_runs": limit,
		"tracked_runs": tracked, "model": modelName(cfg), "started_at": a.started.UTC().Format(time.RFC3339),
		"uptime_seconds": int64(time.Since(a.started).Seconds())}
	platforms[Source] = map[string]any{"title": "API", "state": "connected", "metrics": served}
	// Exclude abandoned runs left by exited processes; they are waiting for recovery rather than actively running.
	live := slices.DeleteFunc(a.runner.Live(profile), func(record runner.Record) bool { return record.State == runner.Left })
	sources := map[string]int{}
	for _, record := range live {
		sources[record.Source]++
	}
	// Collect service statuses and flag any unhealthy services in readiness problems.
	services := []any{}
	for _, standing := range a.runner.Here() {
		service := map[string]any{"name": standing.Name, "title": standing.Title, "wanted": standing.Wanted, "up": standing.Up,
			"ready": standing.Ready, "state": standing.Said(), "starts": standing.Starts, "deaths": standing.Deaths}
		if why := standing.Unwell(); why != "" {
			service["problem"] = why
			problems = append(problems, standing.Title+" is unhealthy: "+why)
		}
		services = append(services, service)
	}
	status := "ok"
	if len(problems) > 0 {
		status = "degraded"
	}
	scheduling := a.runner.Scheduling(profile)
	Write(w, http.StatusOK, map[string]any{"status": status, "readiness": map[string]any{"status": status, "problems": problems},
		"platform": product, "version": provider.Version(), "profile": profile, "gateway_state": map[bool]string{true: "running", false: "elsewhere"}[scheduling],
		"platforms": platforms, "api_server": served, "active_agents": len(live), "active_by_source": sources, "gateway_busy": len(live) > 0,
		"gateway_drainable": scheduling, "services": services, "updated_at": time.Now().UTC().Format(time.RFC3339), "pid": os.Getpid()})
	return nil
}

// spelled normalizes platform names for URL matching by removing punctuation and spaces.
func spelled(name string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.TrimSpace(name)))
}

// posts returns unauthenticated webhook routes for external messaging platforms.
func (a *API) posts() []Route {
	var out []Route
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		verb := strings.ToLower(method)
		out = append(out,
			Route{Name: "platform_events_" + verb, Method: method, Path: "/api/platforms/{platform}/events", Handle: a.posted, Open: true},
			Route{Name: "platform_files_" + verb, Method: method, Path: "/api/platforms/{platform}/events/{rest...}", Handle: a.posted, Open: true})
	}
	return out
}

// posted forwards incoming platform webhook requests to the matching gateway connection, which verifies signatures directly.
func (a *API) posted(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	name := r.PathValue("platform")
	unknown := &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_platform",
		Message: "Unknown platform " + name + "."}
	wanted := spelled(name)
	if wanted == "" || a.apps == nil {
		return unknown
	}
	var app *gateway.Platform
	for _, known := range a.apps.Platforms(cfg) {
		if spelled(known.Name) == wanted {
			app = &known
			break
		}
	}
	if app == nil {
		return unknown
	}
	conn, err := a.apps.Connection(cfg.Profile(), app.Name)
	if err != nil {
		return &failure{Status: http.StatusServiceUnavailable, Kind: serverError, Code: "platform_unavailable",
			Message: "Profile is not connected to " + app.Title + ". " + strs.Full(err.Error())}
	}
	taking, ok := conn.(gateway.Webhook)
	if !ok {
		return &failure{Status: http.StatusServiceUnavailable, Kind: serverError, Code: "platform_http_events_unsupported",
			Message: app.Title + " does not accept HTTP webhook events."}
	}
	taking.Posted(w, r)
	return nil
}
