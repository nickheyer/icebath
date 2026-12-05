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

// What a program learns of what the profile offers the agent, and of how this icebath stands
func (a *API) offers() []Route {
	return []Route{
		{Name: "skills", Method: http.MethodGet, Path: "/v1/skills", Handle: a.listSkills},
		{Name: "toolsets", Method: http.MethodGet, Path: "/v1/toolsets", Handle: a.listToolsets},
		{Name: "model_options", Method: http.MethodGet, Path: "/api/model/options", Handle: a.modelOptions},
		{Name: "health_detailed", Method: http.MethodGet, Path: "/health/detailed", Handle: a.healthDetailed},
	}
}

// Lists the skills of the profile, each with whether the agent of the API is offered it
func (a *API) listSkills(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	data := []any{}
	if a.skills != nil {
		scope := a.skills.Scope(cfg, "")
		if err := scope.Seed(r.Context()); err != nil {
			return err
		}
		// How the skills stand is read from the settings once for the listing, not once for each skill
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

// Lists the toolsets of the profile: the tools of each, whether any of them is on for the API's sessions, and whether those that are on
// have what they need. Then the composites, each with what it is made of and the tools it comes to
func (a *API) listToolsets(w http.ResponseWriter, _ *http.Request, cfg *config.Config) error {
	data := []any{}
	if a.tools != nil {
		defs, lacking := a.tools.Lacks(cfg)
		headings, disabled := tools.Groups(defs), cfg.GetStringSlice(toolsconfig.Disabled)
		// What the sessions of the API get, as the tools host gives every place its tools
		place := a.tools.Select(cfg, Source)
		sets, lacked := map[string][]tools.Def{}, map[string]string{}
		for i, def := range defs {
			// The tools of tool search are no tool of a toolset, as the tools host makes its toolsets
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

// The providers of the profile as a program is told them, each with the models it offers: those that are ready, and those that are
// not when every one is asked for, each of which says what it needs. And the provider and the model the agent of the profile answers
// with. What it failed for where nothing lists the providers of this icebath, or the listing failed
func (a *API) offered(ctx context.Context, cfg *config.Config, refresh, every bool) ([]map[string]any, string, string, error) {
	listing := a.listing
	if listing == nil {
		return nil, "", "", &failure{Status: http.StatusInternalServerError, Kind: serverError, Code: "model_options_failed",
			Message: "Providers are unavailable in this icebath, so no models are listed."}
	}
	listed, err := listing.List(ctx, &providerv1.ListRequest{Profile: cfg.Profile()})
	if err != nil {
		log.Error().Str("profile", cfg.Profile()).Err(err).Msg("The providers could not be listed for the API")
		return nil, "", "", &failure{Status: http.StatusInternalServerError, Kind: serverError, Code: "model_options_failed",
			Message: "The providers could not be listed. " + strs.Full(err.Error())}
	}
	var current, main string
	if agent, ok := capability[Agent](&a.Registry); ok {
		current, main = agent.Main(cfg)
	}
	// The providers that are ready are asked for their models side by side, as each may have to ask over the network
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
			// Models the provider could not list are the models.dev registry's models for the kind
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

// Lists the providers of the profile with the models each offers, for a program that lets a person pick one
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

// Tells how this icebath stands for the profile: the chat apps it keeps, what the API does now, and the runs that go on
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
				problems = append(problems, status.Platform.Title+" is not connected: "+strs.Filled(status.Problem, "the last try failed")+".")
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
	// A run an icebath left cut off waits to be taken up and is no agent at work
	live := slices.DeleteFunc(a.runner.Live(profile), func(record runner.Record) bool { return record.State == runner.Left })
	sources := map[string]int{}
	for _, record := range live {
		sources[record.Source]++
	}
	// The services this icebath keeps going, each that is not well a problem of its readiness
	services := []any{}
	for _, standing := range a.runner.Here() {
		service := map[string]any{"name": standing.Name, "title": standing.Title, "wanted": standing.Wanted, "up": standing.Up,
			"ready": standing.Ready, "state": standing.Said(), "starts": standing.Starts, "deaths": standing.Deaths}
		if why := standing.Unwell(); why != "" {
			service["problem"] = why
			problems = append(problems, standing.Title+" is not well: "+why)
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

// The name of a chat app as an address spells it, where the marks between the words of a name do not count
func spelled(name string) string {
	return strings.ToLower(strings.NewReplacer("_", "", "-", "", " ", "").Replace(strings.TrimSpace(name)))
}

// What chat apps post to the API: the route takes any app that posts what happens to it over HTTP, for the profile the address names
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

// Hands what a chat app posted to the connection the profile keeps to the app, which checks itself that the post is the app's: the key
// of the API is nothing an app can carry, so the route asks for none
func (a *API) posted(w http.ResponseWriter, r *http.Request, cfg *config.Config) error {
	name := r.PathValue("platform")
	unknown := &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_platform",
		Message: "There is no chat app named " + name + " in this icebath."}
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
			Message: "The profile is not connected to " + app.Title + " in this icebath. " + strs.Full(err.Error())}
	}
	taking, ok := conn.(gateway.Webhook)
	if !ok {
		return &failure{Status: http.StatusServiceUnavailable, Kind: serverError, Code: "platform_http_events_unsupported",
			Message: app.Title + " does not accept HTTP posts, so the post was dropped."}
	}
	taking.Posted(w, r)
	return nil
}
