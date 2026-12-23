// Package hosted selects xAI models for requests using server-side tools such as web_search or x_search.
// Models come from the configured xAI provider catalog, and API refusals are persisted as learned model facts.
package hosted

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	xaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/webbackends/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

const (
	// Request field name for reasoning effort.
	effortField = "reasoning.effort"
	// Sentinel learned-refusal remedy indicating the field must be omitted.
	omit = "omit"
	// Maximum wait for the xAI model catalog when viewing settings without cached models.
	viewWait = 3 * time.Second
)

// ErrNoModel reports that no target model is configured and the xAI provider lists no chat models.
var ErrNoModel = errors.New("no xAI model is set or listed")

// Chooser selects target models for requests using an xAI server-side tool.
type Chooser struct {
	Providers *provider.Registry
	Creds     *credentials.Registry
	Models    *models.Registry
	// Tool is the server-side tool type in the request, such as web_search.
	Tool string
	// PreferKey checks the xAI API key before Grok OAuth when resolving credentials.
	PreferKey bool
}

// Ask specifies the target model and optional reasoning effort for an xAI request.
type Ask struct {
	Model  string
	Effort string
}

// Send executes a request against xAI. HTTP >= 400 responses are returned as non-nil responses with nil error.
type Send func(ask Ask) (*web.Response, error)

// field returns the learned-facts key for tool refusals.
func (c Chooser) field() string {
	return "tools." + c.Tool
}

// Do tries candidate models from Order until one succeeds or fails for a non-tool reason, persisting effort and tool refusals as learned facts.
// source identifies the credential provider kind. Returns the final response, request Ask, or ErrNoModel if no candidate model exists.
func (c Chooser) Do(ctx context.Context, cfg *config.Config, source, setting, effort string, send Send) (*web.Response, Ask, error) {
	route, _ := c.Creds.Kind(ctx, c.Providers, cfg, source)
	order := c.Order(ctx, cfg, route, setting)
	if len(order) == 0 {
		return nil, Ask{}, ErrNoModel
	}
	var response *web.Response
	var ask Ask
	for _, model := range order {
		at := route
		at.Model = model
		ask = Ask{Model: model, Effort: c.effort(ctx, cfg, at, effort)}
		var err error
		response, err = send(ask)
		if err != nil {
			return nil, ask, err
		}
		if response.Status < http.StatusBadRequest {
			c.ran(cfg, at)
			return response, ask, nil
		}
		refusal := listing.Read(response.Status, response.Text())
		if ask.Effort != "" && aboutEffort(refusal) {
			c.learnEffort(cfg, at, refusal)
			ask.Effort = c.effort(ctx, cfg, at, effort)
			if response, err = send(ask); err != nil {
				return nil, ask, err
			}
			if response.Status < http.StatusBadRequest {
				c.ran(cfg, at)
				return response, ask, nil
			}
			refusal = listing.Read(response.Status, response.Text())
		}
		if !c.aboutTool(refusal, model) {
			return response, ask, nil
		}
		c.learnTool(cfg, at, refusal)
	}
	return response, ask, nil
}

// Order returns candidate model IDs starting with setting, followed by ranked provider chat models that have no saved refusal for this tool.
// If every listed model has a saved tool refusal, the top-ranked model is included anyway to allow recovery.
func (c Chooser) Order(ctx context.Context, cfg *config.Config, route provider.Route, setting string) []string {
	var out []string
	add := func(id string) {
		if id = strings.TrimSpace(id); id != "" && !slices.ContainsFunc(out, func(have string) bool { return strings.EqualFold(have, id) }) {
			out = append(out, id)
		}
	}
	add(setting)
	host := c.Models.Host()
	if host == nil || route.Provider == "" {
		return out
	}
	var rows []provider.Facts
	for _, row := range host.Catalog(ctx, cfg, route, false).Rows {
		rows = append(rows, row.Facts)
	}
	instance, _ := c.Providers.Instance(cfg, route.Provider)
	ranked := Ranked(rows, append([]string{instance.Model.Read}, instance.Models...))
	open := false
	for _, id := range ranked {
		at := route
		at.Model = id
		if _, refused := host.Learned(cfg, at).Refused[c.field()]; !refused {
			add(id)
			open = true
		}
	}
	if !open && len(ranked) > 0 {
		add(ranked[0])
	}
	return out
}

// Ranked returns unique chat model IDs ordered by preferred, catalog default, rank, tool-capable release date, and remaining rows.
// Deprecated models and models without tool support are placed last.
func Ranked(rows []provider.Facts, preferred []string) []string {
	var out []string
	add := func(id string) {
		if id = strings.TrimSpace(id); id != "" && !slices.ContainsFunc(out, func(have string) bool { return strings.EqualFold(have, id) }) {
			out = append(out, id)
		}
	}
	for _, id := range preferred {
		add(id)
	}
	chat := slices.DeleteFunc(slices.Clone(rows), func(row provider.Facts) bool { return !row.Chat() || row.Hidden })
	current := slices.DeleteFunc(slices.Clone(chat), func(row provider.Facts) bool { return row.Deprecated || row.Tools == provider.No })
	for _, row := range current {
		if row.Default {
			add(row.ID)
		}
	}
	ranks := slices.DeleteFunc(slices.Clone(current), func(row provider.Facts) bool { return row.Rank <= 0 })
	slices.SortStableFunc(ranks, func(a, b provider.Facts) int { return cmp.Compare(a.Rank, b.Rank) })
	for _, row := range ranks {
		add(row.ID)
	}
	released := slices.DeleteFunc(slices.Clone(current), func(row provider.Facts) bool {
		return row.Tools != provider.Yes || row.Released.IsZero()
	})
	slices.SortStableFunc(released, func(a, b provider.Facts) int { return b.Released.Compare(a.Released) })
	for _, row := range released {
		add(row.ID)
	}
	for _, row := range current {
		add(row.ID)
	}
	for _, row := range chat {
		add(row.ID)
	}
	return out
}

// effort returns want unless learned refusals or model facts indicate the model rejects that reasoning effort.
// When no effort constraints are known, want is sent directly.
func (c Chooser) effort(ctx context.Context, cfg *config.Config, route provider.Route, want string) string {
	want = strings.TrimSpace(want)
	host := c.Models.Host()
	if want == "" || host == nil || route.Provider == "" {
		return want
	}
	accepted, stated := acceptedEfforts(host.Facts(ctx, cfg, route))
	if stated && !slices.ContainsFunc(accepted, func(effort string) bool { return strings.EqualFold(effort, want) }) {
		return ""
	}
	return want
}

// acceptedEfforts returns the model's supported reasoning efforts and whether those constraints are known.
// Saved effort refusals take precedence over static reasoning facts. An empty known list means reasoning effort is unsupported.
func acceptedEfforts(facts provider.Facts) ([]string, bool) {
	if remedy, ok := facts.Refused[effortField]; ok {
		if remedy == omit {
			return nil, true
		}
		return strings.Split(remedy, ","), true
	}
	if facts.Reasoning.Known && !facts.Reasoning.Takes {
		return nil, true
	}
	if len(facts.Reasoning.Efforts) > 0 {
		return facts.Reasoning.Efforts, true
	}
	return nil, false
}

// aboutEffort reports whether a refusal is about the reasoning effort.
func aboutEffort(refusal listing.Refusal) bool {
	return refusal.Names(effortField) || refusal.Names("reasoning") || refusal.Names("effort") || refusal.Names("reasoning_effort")
}

// aboutTool reports whether a 4xx refusal indicates the model does not support the requested tool or model.
func (c Chooser) aboutTool(refusal listing.Refusal, model string) bool {
	switch refusal.Status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
	default:
		return false
	}
	return refusal.Names(c.Tool) || strings.HasPrefix(strings.ToLower(refusal.Field), "tools") || refusal.Names("tools") ||
		refusal.Names("tool") || refusal.Names("model") || refusal.Names(model)
}

// learnEffort records supported reasoning efforts (or omission) from a refusal into learned model facts.
func (c Chooser) learnEffort(cfg *config.Config, route provider.Route, refusal listing.Refusal) {
	host := c.Models.Host()
	if host == nil || route.Provider == "" {
		return
	}
	remedy := omit
	if len(refusal.Accepted) > 0 {
		remedy = strings.Join(refusal.Accepted, ",")
	}
	host.Learn(cfg, route, func(learned *provider.Facts) {
		if learned.Refused == nil {
			learned.Refused = map[string]string{}
		}
		learned.Refused[effortField] = remedy
		learned.Reasoning.Known = true
		learned.Reasoning.Takes = len(refusal.Accepted) > 0
		learned.Reasoning.Efforts = slices.Clone(refusal.Accepted)
	})
	log.Info().Str("model", route.Model).Str("accepted", remedy).Str("refusal", refusal.Message).
		Msg("Saved xAI reasoning effort refusal and retried request")
}

// learnTool records a tool refusal for the model so subsequent attempts try the next candidate.
func (c Chooser) learnTool(cfg *config.Config, route provider.Route, refusal listing.Refusal) {
	log.Info().Str("model", route.Model).Str("tool", c.Tool).Str("refusal", refusal.Message).
		Msg("Saved xAI server-side tool refusal, trying next model")
	if host := c.Models.Host(); host != nil && route.Provider != "" {
		host.LearnRefusal(cfg, route, c.field(), omit)
	}
}

// ran clears any saved tool refusal once the model executes the tool successfully.
func (c Chooser) ran(cfg *config.Config, route provider.Route) {
	host := c.Models.Host()
	if host == nil || route.Provider == "" {
		return
	}
	if _, refused := host.Learned(cfg, route).Refused[c.field()]; !refused {
		return
	}
	host.Learn(cfg, route, func(learned *provider.Facts) { delete(learned.Refused, c.field()) })
}

// Efforts returns config options for the reasoning efforts supported by the first target xAI model.
// It returns nil if no xAI provider is configured or the model's supported efforts are unknown.
func (c Chooser) Efforts(cfg *config.Config, setting string) []config.Option {
	host := c.Models.Host()
	if host == nil {
		return nil
	}
	bearer, ok := web.ViewBorrowed(c.Providers, c.Creds, cfg, xaiconfig.Lender, c.PreferKey)
	if !ok {
		return nil
	}
	route, ok := c.Creds.KindView(c.Providers, cfg, bearer.Source)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), viewWait)
	defer cancel()
	order := c.Order(ctx, cfg, route, setting)
	if len(order) == 0 {
		return nil
	}
	route.Model = order[0]
	accepted, _ := acceptedEfforts(host.Facts(ctx, cfg, route))
	options := make([]config.Option, 0, len(accepted))
	for _, effort := range accepted {
		if effort = strings.TrimSpace(effort); effort != "" {
			options = append(options, config.Option{Value: effort, Title: provider.EffortTitle(effort)})
		}
	}
	return options
}
