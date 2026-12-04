package models

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	openrouterconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openrouter/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// OpenRouter's public catalog: every model with its window, its most output and its prices, kept an hour in memory and on disk for each
// profile. The curated picker list cut down to the models it serves with tools. And the prices it lists for each key. A read of either
// catalog that failed is not tried again for a minute, and one read of each runs at a time, those who ask meanwhile taking its answer
type catalog struct {
	mu      sync.Mutex
	rows    map[string]directory
	curated map[string]picked
	// When the last read of the public catalog, and of the catalog the curated list is cut down by, failed, by the cache file of each
	failed  map[string]time.Time
	unread  map[string]time.Time
	fetches models.Reads[fetched]
	prices  models.Reads[map[string]provider.Price]
}

// What one read of the public catalog gave, and whether it answered
type fetched struct {
	rows map[string]models.Row
	ok   bool
}

type directory struct {
	rows map[string]models.Row
	at   time.Time
}

type picked struct {
	catalog models.Catalog
	at      time.Time
}

const (
	directoryTTL = time.Hour
	pricesRetry  = 2 * time.Minute
	// How long a failed read of a catalog stands before OpenRouter is asked again
	directoryRetry = time.Minute
	rowsCache      = "openrouter_model_metadata.json"
	curatedCache   = "openrouter_curated_catalog.json"
)

func Register(registry *models.Registry) {
	registry.Register(&catalog{rows: map[string]directory{}, curated: map[string]picked{}, failed: map[string]time.Time{}, unread: map[string]time.Time{}})
}

func (c *catalog) Models(ctx context.Context, cfg *config.Config, route provider.Route) ([]string, bool) {
	if route.Spec != openrouterconfig.Name {
		return nil, false
	}
	public := route
	public.APIKey = ""
	return models.List(ctx, cfg, public, openrouterconfig.ModelsURL)
}

// Public catalog of the profile: held in memory, otherwise on disk while fresh, otherwise fetched. The last copy of either when the fetch
// fails or failed a moment ago. The lock is held to read and keep what is held alone, never while OpenRouter or the disk is asked
func (c *catalog) directory(ctx context.Context, env *models.Env) map[string]models.Row {
	path := env.Cache(rowsCache)
	if !env.Refresh {
		c.mu.Lock()
		held, failed := c.rows[path], c.failed[path]
		c.mu.Unlock()
		if len(held.rows) > 0 && time.Since(held.at) < directoryTTL {
			return held.rows
		}
		if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) < directoryTTL {
			if disk := readRows(path); len(disk) > 0 {
				c.mu.Lock()
				c.rows[path] = directory{disk, info.ModTime()}
				c.mu.Unlock()
				return disk
			}
		}
		if time.Since(failed) < directoryRetry {
			return c.last(path)
		}
	}
	read := c.fetches.Get(ctx, path+"\x00"+strconv.FormatBool(env.Refresh), env.Refresh, func(ctx context.Context) (fetched, time.Duration) {
		rows, ok := c.fetch(ctx, env, path)
		return fetched{rows, ok}, 0
	})
	if read.ok {
		return read.rows
	}
	return c.last(path)
}

// Last copy of the public catalog while a fresh one can't be read: the one held, otherwise the one on disk, held for a second. None when
// neither is there
func (c *catalog) last(path string) map[string]models.Row {
	c.mu.Lock()
	held := c.rows[path]
	c.mu.Unlock()
	if len(held.rows) > 0 {
		return held.rows
	}
	if disk := readRows(path); len(disk) > 0 {
		c.mu.Lock()
		c.rows[path] = directory{disk, time.Now().Add(-directoryTTL + time.Second)}
		c.mu.Unlock()
		return disk
	}
	return map[string]models.Row{}
}

// Public catalog as OpenRouter lists it now, held and kept on disk. false when it can't be read, which is remembered a minute
func (c *catalog) fetch(ctx context.Context, env *models.Env, path string) (map[string]models.Row, bool) {
	data, err := models.Request(ctx, env.Config, "GET", openrouterconfig.ModelsURL, map[string]string{"Accept": "application/json",
		"User-Agent": provider.UserAgent("icebath-cli")}, nil, 10*time.Second)
	if err == nil {
		rows := map[string]models.Row{}
		items, _ := data["data"].([]any)
		for _, item := range items {
			model, _ := item.(map[string]any)
			id, _ := model["id"].(string)
			if id == "" {
				continue
			}
			top, _ := model["top_provider"].(map[string]any)
			r := models.Row{Name: id, Context: number(model["context_length"], 128_000), MaxOutput: number(top["max_completion_tokens"], 4096),
				Pricing: map[string]string{}}
			if name, ok := model["name"].(string); ok {
				r.Name = name
			}
			pricing, _ := model["pricing"].(map[string]any)
			for key, value := range pricing {
				r.Pricing[key] = models.Scalar(value)
			}
			if parameters, ok := model["supported_parameters"].([]any); ok {
				r.Parameters = []string{}
				for _, parameter := range parameters {
					if name, ok := parameter.(string); ok {
						r.Parameters = append(r.Parameters, name)
					}
				}
			}
			if reasoning, ok := model["reasoning"].(map[string]any); ok {
				efforts, _ := reasoning["supported_efforts"].([]any)
				for _, effort := range efforts {
					if level := strings.ToLower(strings.TrimSpace(models.Scalar(effort))); level != "" && !slices.Contains(r.Efforts, level) {
						r.Efforts = append(r.Efforts, level)
					}
				}
				r.Mandatory = reasoning["mandatory"] == true
			}
			aliases := []string{id}
			if canonical, _ := model["canonical_slug"].(string); canonical != "" && canonical != id {
				aliases = append(aliases, canonical)
			}
			for _, alias := range aliases {
				rows[alias] = r
				if _, bare, ok := strings.Cut(alias, "/"); ok {
					if _, taken := rows[bare]; !taken {
						rows[bare] = r
					}
				}
			}
		}
		c.mu.Lock()
		c.rows[path] = directory{rows, time.Now()}
		delete(c.failed, path)
		c.mu.Unlock()
		if raw, err := json.Marshal(rows); err == nil {
			if err := fsx.Write(path, raw, 0o600); err != nil {
				log.Debug().Err(err).Msg("failed to save OpenRouter model metadata disk cache")
			}
		}
		log.Debug().Int("models", len(rows)).Msg("fetched OpenRouter model metadata")
		return rows, true
	}
	log.Warn().Err(err).Msg("Failed to fetch model metadata from OpenRouter")
	c.mu.Lock()
	c.failed[path] = time.Now()
	c.mu.Unlock()
	return nil, false
}

func readRows(path string) map[string]models.Row {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var rows map[string]models.Row
	if json.Unmarshal(raw, &rows) != nil {
		return nil
	}
	return rows
}

// Whole number of a decoded value, the fallback when it is none
func number(v any, fallback int) int {
	if n, ok := v.(float64); ok {
		return int(n)
	}
	return fallback
}

// Row of any model in OpenRouter's public catalog
func (c *catalog) Lookup(ctx context.Context, env *models.Env, model string) (models.Row, bool) {
	r, ok := c.directory(ctx, env)[model]
	return r, ok
}

// Window OpenRouter lists for the route's model, not the 32K it lists for Kimi models that have more
func (c *catalog) ContextLength(ctx context.Context, env *models.Env) (int, bool) {
	if env.Route.Spec != openrouterconfig.Name {
		return 0, false
	}
	r, ok := c.directory(ctx, env)[env.Route.Model]
	lower := strings.ToLower(env.Route.Model)
	if !ok || r.Context <= 0 || r.Context == 32768 && (strings.HasPrefix(lower, "kimi") || strings.Contains(lower, "moonshot")) {
		return 0, false
	}
	return r.Context, true
}

// Prices OpenRouter lists for the key of the route, kept until the catalog is read again, two minutes when it listed none. One read for
// each key at a time
func (c *catalog) Prices(ctx context.Context, env *models.Env) (map[string]provider.Price, bool) {
	if env.Route.Spec != openrouterconfig.Name {
		return nil, false
	}
	key := strings.TrimRight(env.Route.BaseURL, "/") + "\x00" + models.Identity(env.Route.APIKey)
	return c.prices.Get(ctx, key, env.Refresh, func(ctx context.Context) (map[string]provider.Price, time.Duration) {
		return listedPrices(ctx, env)
	}), true
}

// Prices OpenRouter lists for the key of the route now, and how long they stand: until the catalog is read again, two minutes when it
// listed none
func listedPrices(ctx context.Context, env *models.Env) (map[string]provider.Price, time.Duration) {
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	if env.Route.APIKey != "" {
		headers["Authorization"] = "Bearer " + env.Route.APIKey
	}
	prices := map[string]provider.Price{}
	data, err := models.Request(ctx, env.Config, "GET", openrouterconfig.ModelsURL, headers, nil, 8*time.Second)
	if err == nil {
		items, _ := data["data"].([]any)
		for _, item := range items {
			model, _ := item.(map[string]any)
			id, _ := model["id"].(string)
			listed, ok := model["pricing"].(map[string]any)
			if id == "" || !ok {
				continue
			}
			r := models.Row{Pricing: map[string]string{}}
			for name, value := range listed {
				r.Pricing[name] = models.Scalar(value)
			}
			if price, ok := r.Price(); ok {
				prices[id] = price
			}
		}
	}
	if len(prices) == 0 {
		return prices, pricesRetry
	}
	return prices, directoryTTL
}

// Curated picker list of the online catalog, otherwise the fallback models, cut down to the models OpenRouter serves with tools and noting
// the default, the free ones and the recommended first. Kept as long as the online catalog
func (c *catalog) Catalog(ctx context.Context, env *models.Env) (models.Catalog, bool) {
	if env.Route.Spec != openrouterconfig.Name {
		return models.Catalog{}, false
	}
	path := env.Cache(curatedCache)
	ttl := env.Host.RefreshInterval(env.Config)
	c.mu.Lock()
	held, ok := c.curated[path]
	c.mu.Unlock()
	if ok && !env.Refresh && time.Since(held.at) < ttl {
		return held.catalog, true
	}
	if !env.Refresh {
		if disk, at, ok := readCurated(path); ok && time.Since(at) < ttl {
			c.remember(path, disk, at)
			return disk, true
		}
	}
	c.mu.Lock()
	unread := time.Since(c.unread[path]) < directoryRetry && !env.Refresh
	c.mu.Unlock()
	// The models its catalog curates, as every kind's list starts from them
	var rows []models.ManifestModel
	for _, id := range env.Host.KindList(env.Config, env.Host.Spec(env.Route), env.Refresh) {
		note, ok := notes[id]
		if !ok && strings.HasSuffix(id, ":free") {
			note = "free"
		}
		rows = append(rows, models.ManifestModel{ID: id, Description: note})
	}
	fallback := models.Catalog{Fallback: true, Notes: map[string]string{}}
	for _, row := range rows {
		fallback.IDs = append(fallback.IDs, row.ID)
		if row.Description != "" {
			fallback.Notes[row.ID] = row.Description
		}
	}
	if unread {
		if ok {
			return held.catalog, true
		}
		return fallback, true
	}
	live, err := models.Request(ctx, env.Config, "GET", openrouterconfig.ModelsURL, map[string]string{"Accept": "application/json"}, nil, 8*time.Second)
	c.mu.Lock()
	if err != nil {
		c.unread[path] = time.Now()
	} else {
		delete(c.unread, path)
	}
	c.mu.Unlock()
	if err != nil {
		if ok {
			return held.catalog, true
		}
		return fallback, true
	}
	served := map[string]map[string]any{}
	items, _ := live["data"].([]any)
	for _, item := range items {
		if model, ok := item.(map[string]any); ok {
			if id, _ := model["id"].(string); strings.TrimSpace(id) != "" {
				served[strings.TrimSpace(id)] = model
			}
		}
	}
	silent := env.Host.ManifestDefault(env.Config, openrouterconfig.Name)
	if silent == "" {
		silent = env.Host.Spec(env.Route).CatalogDefault
	}
	curated := models.Catalog{Notes: map[string]string{}}
	for _, row := range rows {
		model, listed := served[row.ID]
		if !listed || !tools(model) {
			continue
		}
		curated.IDs = append(curated.IDs, row.ID)
		switch {
		case row.ID == silent:
			curated.Notes[row.ID] = "default"
		case free(model["pricing"]):
			curated.Notes[row.ID] = "free"
		}
	}
	if len(curated.IDs) == 0 {
		if ok {
			return held.catalog, true
		}
		return fallback, true
	}
	if curated.Notes[curated.IDs[0]] == "" {
		curated.Notes[curated.IDs[0]] = "recommended"
	}
	c.remember(path, curated, time.Now())
	saveCurated(path, curated)
	return curated, true
}

func (c *catalog) remember(path string, catalog models.Catalog, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.curated[path] = picked{catalog, at}
}

// Words shown beside models of the curated list when the online catalog can't be read
var notes = map[string]string{
	"anthropic/claude-opus-5-fast":      "twice the price, faster output",
	"anthropic/claude-opus-4.8-fast":    "twice the price, faster output",
	"deepseek/deepseek-v4-pro-0813":     "dated version of v4-pro",
	"deepseek/deepseek-v4.1-flash-1017": "dated version of v4.1-flash",
	"deepseek/deepseek-v4-flash-0731":   "dated version of v4-flash",
	"moonshotai/kimi-k3":                "recommended",
	"z-ai/glm-5.3":                      "default",
	"z-ai/glm-5.3-flashx":               "high-speed tier of glm-5.3-flash",
	"openrouter/pareto-code":            "picks the cheapest coding model above Least coding score",
	"openai/gpt-6-astra-fast":           "twice the price, priority tier",
	"openai/gpt-6-astra-flex":           "half the price, flex tier",
	"openai/gpt-6-astra-pro-fast":       "twice the price, priority tier",
	"openai/gpt-6-astra-pro-flex":       "half the price, flex tier",
	"stealth/union-alpha":               "free, stealth model",
	"stealth/space-bunny-alpha":         "free, stealth model",
}

// Whether a listed model takes tools: it says so, or says nothing of what it takes
func tools(model map[string]any) bool {
	parameters, ok := model["supported_parameters"].([]any)
	if !ok {
		return true
	}
	for _, parameter := range parameters {
		if parameter == "tools" {
			return true
		}
	}
	return false
}

// Whether both a listed model's prompt and completion cost nothing
func free(pricing any) bool {
	listed, ok := pricing.(map[string]any)
	if !ok {
		return false
	}
	for _, key := range []string{"prompt", "completion"} {
		value, present := listed[key]
		if !present {
			value = "0"
		}
		if value == nil {
			return false
		}
		if n, err := strconv.ParseFloat(strings.TrimSpace(models.Scalar(value)), 64); err != nil || n != 0 {
			return false
		}
	}
	return true
}

func readCurated(path string) (models.Catalog, time.Time, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return models.Catalog{}, time.Time{}, false
	}
	var kept struct {
		At      float64    `json:"fetched_at"`
		Curated [][]string `json:"curated"`
	}
	if json.Unmarshal(raw, &kept) != nil || len(kept.Curated) == 0 {
		return models.Catalog{}, time.Time{}, false
	}
	catalog := models.Catalog{Notes: map[string]string{}}
	for _, pair := range kept.Curated {
		if len(pair) == 2 {
			catalog.IDs = append(catalog.IDs, pair[0])
			if pair[1] != "" {
				catalog.Notes[pair[0]] = pair[1]
			}
		}
	}
	return catalog, time.Unix(0, int64(kept.At*1e9)), true
}

func saveCurated(path string, catalog models.Catalog) {
	rows := make([][]string, 0, len(catalog.IDs))
	for _, id := range catalog.IDs {
		rows = append(rows, []string{id, catalog.Notes[id]})
	}
	raw, err := json.MarshalIndent(map[string]any{"fetched_at": float64(time.Now().UnixNano()) / 1e9, "curated": rows}, "", "  ")
	if err == nil {
		err = fsx.Write(path, raw, 0o600)
	}
	if err != nil {
		log.Debug().Err(err).Msg("openrouter curated catalog disk write failed")
	}
}

// Model families of the catalog that reason, guessed by their ids while the catalog can't be read
var reasoningFamilies = []string{"deepseek/", "anthropic/", "openai/", "x-ai/", "google/gemini-2", "google/gemma-4", "qwen/qwen3", "tencent/hy", "xiaomi/"}

// Whether the route's model takes reasoning, at which efforts and whether it can't be turned off, as OpenRouter's catalog lists. A guess
// by its family while the catalog can't be read, and nothing at Mistral's address
func (c *catalog) Thinking(ctx context.Context, env *models.Env) (provider.Thinking, bool) {
	if env.Route.Spec != openrouterconfig.Name {
		return provider.Thinking{}, false
	}
	if provider.BaseHostMatches(env.Route.BaseURL, "api.mistral.ai") {
		return provider.Thinking{Known: true}, true
	}
	r, ok := c.directory(ctx, env)[strings.TrimSpace(env.Route.Model)]
	if !ok || r.Parameters == nil {
		return provider.Thinking{Takes: provider.HasPrefix(strings.ToLower(env.Route.Model), reasoningFamilies...)}, true
	}
	return provider.Thinking{Takes: slices.Contains(r.Parameters, "reasoning"), Efforts: r.Efforts, Mandatory: r.Mandatory, Known: true}, true
}
