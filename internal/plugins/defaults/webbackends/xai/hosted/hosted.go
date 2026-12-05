// Package hosted chooses the xAI model for a request that runs one of xAI's server-side tools, such as web_search or x_search. The
// models come from the account's xAI provider listing, and xAI's refusals teach which models run the tool and which reasoning efforts
// each model accepts. The lessons are saved with the model's other learned facts.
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech/listing"
	"github.com/nickheyer/icebath/v2/internal/web"
)

const (
	// effortField is the request field that asks for a reasoning effort.
	effortField = "reasoning.effort"
	// omit is the remedy for a refused field: the next request leaves the field out.
	omit = "omit"
	// viewWait is how long a settings page waits for the xAI listing when none is saved.
	viewWait = 3 * time.Second
)

// ErrNoModel is returned when the request does not have a target model: the setting is empty and the account's xAI provider does not
// list a text model.
var ErrNoModel = errors.New("no xAI model is set or listed")

// Chooser chooses the target models for a request with one of xAI's server-side tools.
type Chooser struct {
	Providers *provider.Registry
	Creds     *credentials.Registry
	Models    *models.Registry
	// Tool is the server-side tool's type in the request, such as web_search.
	Tool string
	// PreferKey reads the xAI API key before the Grok sign-in, the same order the request's bearer uses.
	PreferKey bool
}

// Ask is one request to xAI: its target model, and its requested reasoning effort. When Effort is empty, the model uses its own effort.
type Ask struct {
	Model  string
	Effort string
}

// Send sends one request and returns xAI's reply. A reply with a status of 400 or more is a refusal and is returned without an error.
type Send func(ask Ask) (*web.Response, error)

// field returns the learned-facts key that saves a model's tool refusal.
func (c Chooser) field() string {
	return "tools." + c.Tool
}

// Do sends the request to the models in Order's order, until one runs the tool. When xAI refuses the tool for a model, the refusal is
// saved and the request goes to the next model. When xAI refuses an effort for a model, the refusal is saved and the request is sent
// once more with an effort that the refusal allows, or without an effort. source is the provider kind of the request's bearer. The reply
// is xAI's last reply, with its request. ErrNoModel is returned when there is no model to try.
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

// Order returns a request's target models, in turn. The setting comes first. Then come the text models from the route's provider, in
// the selection rules' order: the provider's default model setting, the models picked for the provider, a row marked as the listing's
// default, the ranked rows by rank, the rows that call tools from the newest release, then the rest in the listing's order, with
// deprecated rows and rows that do not call tools last. A model with a saved tool refusal is left out. When xAI refused the tool
// for every listed model, the first model is tried again, so a model that gained the tool is found.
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

// Ranked returns the preferred ids, then the text rows' ids in the selection rules' order: a row marked as the listing's default, the
// ranked rows by rank, the rows that call tools from the newest release, the other rows in the listing's order, then deprecated rows
// and rows that a source states do not call tools. Each id appears once.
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

// effort returns the effort to request from the route's model. It is the wanted effort unless a source states that the model does not
// accept it: a saved refusal for the effort field, reasoning facts that say the model does not accept reasoning fields, or an effort
// list without it. When no source states anything, the wanted effort is sent and a refusal teaches the rest.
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

// acceptedEfforts returns the efforts that the facts say the model accepts, and whether a source states them. A saved refusal for the
// effort field comes first, then the reasoning facts. A stated empty list means that the model does not accept an effort.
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

// aboutTool reports whether a refusal says that the model can't run the tool: the request was refused, not the account, and the server
// did not fail, and the refusal mentions the tool, the tools field, or the model.
func (c Chooser) aboutTool(refusal listing.Refusal, model string) bool {
	switch refusal.Status {
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity:
	default:
		return false
	}
	return refusal.Names(c.Tool) || strings.HasPrefix(strings.ToLower(refusal.Field), "tools") || refusal.Names("tools") ||
		refusal.Names("tool") || refusal.Names("model") || refusal.Names(model)
}

// learnEffort saves the lesson from the effort's refusal for the route's model: the listed efforts, or that the model does not accept
// an effort.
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
		Msg("An xAI model's refused reasoning effort was saved, so the request was sent again")
}

// learnTool saves that xAI refused the tool for the route's model, so the next request goes to the next model.
func (c Chooser) learnTool(cfg *config.Config, route provider.Route, refusal listing.Refusal) {
	log.Info().Str("model", route.Model).Str("tool", c.Tool).Str("refusal", refusal.Message).
		Msg("An xAI model's server-side tool refusal was saved, so the request went to the next model")
	if host := c.Models.Host(); host != nil && route.Provider != "" {
		host.LearnRefusal(cfg, route, c.field(), omit)
	}
}

// ran forgets the route model's saved tool refusal after the model ran the tool.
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

// Efforts returns the reasoning efforts that a request's first target model accepts, from the model's sources, each with its title. It
// reads the saved xAI listing and waits briefly for xAI when no listing is saved. It is empty when no source states the model's efforts,
// or when the profile has no xAI provider.
func (c Chooser) Efforts(cfg *config.Config, setting string) []config.Option {
	host := c.Models.Host()
	if host == nil {
		return nil
	}
	bearer, ok := web.ViewXAIBearer(c.Providers, c.Creds, cfg, c.PreferKey)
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
