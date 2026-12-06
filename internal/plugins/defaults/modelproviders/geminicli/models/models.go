package models

import (
	"context"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/models"
	geminicliconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/config"
	geminiclicredentials "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/geminicli/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Sizes of every Gemini model Code Assist serves, as Gemini CLI holds them
const (
	window = 1_048_576
	output = 65_536
)

// What one model Gemini CLI offers is: its id as Code Assist takes it, its title, and how it thinks: the levels it takes weakest first with
// its default, or a budget in tokens
type known struct {
	id, title string
	levels    []string
	level     string
	budget    bool
}

// Models Gemini CLI offers a Google account, in the order they are offered, the default first
var offered = []known{
	{id: "gemini-3.1-pro-preview", title: "Gemini 3.1 Pro Preview", levels: []string{"low", "high"}, level: "high"},
	{id: "gemini-3-pro-preview", title: "Gemini 3 Pro Preview", levels: []string{"low", "high"}, level: "high"},
	{id: "gemini-2.5-pro", title: "Gemini 2.5 Pro", budget: true},
	{id: "gemini-3.8-flash", title: "Gemini 3.8 Flash", levels: []string{"low", "medium", "high"}, level: "high"},
	{id: "gemini-3-flash-preview", title: "Gemini 3 Flash Preview", levels: []string{"minimal", "low", "medium", "high"}, level: "high"},
	{id: "gemini-3-flash", title: "Gemini 3.5 Flash", levels: []string{"minimal", "low", "medium", "high"}, level: "high"},
	{id: "gemini-2.5-flash", title: "Gemini 2.5 Flash", budget: true},
	{id: "gemini-3.5-flash-lite", title: "Gemini 3.5 Flash-Lite", levels: []string{"minimal", "low", "medium", "high"}, level: "low"},
	{id: "gemini-3.1-flash-lite", title: "Gemini 3.1 Flash-Lite", levels: []string{"minimal", "low", "medium", "high"}, level: "low"},
	{id: "gemini-2.5-flash-lite", title: "Gemini 2.5 Flash-Lite", budget: true},
}

// Ids Gemini CLI takes that Code Assist serves under another, as Gemini CLI sends them
var aliases = map[string]string{"gemini-3.5-flash": "gemini-3-flash"}

// Wire returns the id Code Assist serves a model under, for one Gemini CLI names otherwise
func Wire(model string) string {
	bare := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if wire, ok := aliases[strings.ToLower(bare)]; ok {
		return wire
	}
	return bare
}

// Facts of a model Gemini CLI offers or Code Assist lists, those of an unknown one as Gemini's are
func Facts(id string, rank int) provider.Facts {
	facts := provider.Facts{ID: id, Kind: "chat", Vendor: "google", Window: window, MaxInput: window, MaxOutput: output, Rank: rank,
		Inputs: []string{"text", "image", "audio", "video", "pdf"}, Outputs: []string{"text"}, Tools: provider.Yes, Structured: provider.Yes}
	at := slices.IndexFunc(offered, func(k known) bool { return k.id == id })
	if at < 0 {
		facts.Title = id
		return facts
	}
	model := offered[at]
	facts.Title = model.title
	facts.Reasoning = provider.Reasoning{Known: true, Takes: true, Budget: model.budget, Efforts: model.levels, Default: model.level}
	return facts
}

type lister struct{}

func Register(registry *models.Registry) {
	registry.Register(lister{})
}

// List gives the models the account may use: those its quota names, in Gemini CLI's order and the rest after, or Gemini CLI's own when its
// quota can't be read
func (lister) List(ctx context.Context, env *models.Env) ([]provider.Facts, bool) {
	route := env.Route
	if route.Spec != geminicliconfig.Name {
		return nil, false
	}
	var ids []string
	if route.APIKey != "" && route.Project != "" {
		buckets, err := geminiclicredentials.API(route.BaseURL).Quota(models.Routed(ctx, env.Config, route), env.Config.Getenv, route.APIKey,
			route.Project)
		if err != nil {
			log.Debug().Err(err).Msg("The quota of a Gemini CLI account could not be read, so the models Gemini CLI offers are listed")
		}
		for _, bucket := range buckets {
			if !slices.Contains(ids, bucket.Model) {
				ids = append(ids, bucket.Model)
			}
		}
	}
	if len(ids) == 0 {
		for _, model := range offered {
			ids = append(ids, model.id)
		}
	}
	order := func(id string) int {
		if at := slices.IndexFunc(offered, func(k known) bool { return k.id == id }); at >= 0 {
			return at
		}
		return len(offered)
	}
	slices.SortStableFunc(ids, func(a, b string) int { return order(a) - order(b) })
	rows := make([]provider.Facts, 0, len(ids))
	for i, id := range ids {
		facts := Facts(id, i+1)
		facts.Default = i == 0
		rows = append(rows, facts)
	}
	return rows, true
}
