package models

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// contextKeys and outputKeys list JSON keys that listings use for context window and max output tokens.
var (
	contextKeys = []string{"context_length", "context_window", "context_size", "max_context_length", "max_position_embeddings", "max_model_len",
		"max_input_tokens", "max_sequence_length", "max_seq_len", "n_ctx_train", "n_ctx", "ctx_size", "loaded_context_length"}
	outputKeys = []string{"max_completion_tokens", "max_output_tokens", "max_tokens"}
)

// Endpoint queries the route's /models endpoint (trying both base and /v1 variants) and maps entries to Facts, using registered EndpointLister and EndpointEnricher plugins.
func (m *Models) Endpoint(ctx context.Context, cfg *config.Config, route provider.Route) ([]provider.Facts, bool) {
	normalized := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if normalized == "" {
		return nil, false
	}
	if IsOffline(ctx) {
		return m.keptEndpoint(cfg, route)
	}
	s := m.of(cfg)
	if s.blackholedHost(normalized) {
		return nil, false
	}
	headers := listingHeaders(route, minted(ctx, route))
	ctx = Routed(ctx, cfg, route)
	local := route.Local || Local(normalized)
	server := ""
	if local {
		server = m.ServerType(ctx, cfg, normalized, headers)
	}
	if server != "" {
		for _, lister := range m.Registry.endpointListers() {
			rows, handled, err := lister.ListEndpoint(ctx, cfg, normalized, headers, server)
			if !handled {
				continue
			}
			if err == nil {
				s.reached(normalized)
				return rows, true
			}
			if connectTimeout(err) {
				s.blackhole(normalized)
			}
		}
	}
	// Try the base URL and its /v1 variant alongside the unexpanded address for logging.
	written := route.Address.Put(normalized)
	twin := func(base string) string {
		if other := strings.TrimRight(strings.TrimSuffix(base, "/v1"), "/"); other != base {
			return other
		}
		return base + "/v1"
	}
	var failed error
	var failedAt [2]string
	// Preserve an auth refusal from either URL candidate if neither returns a listing.
	var refused *Unlisted
	for _, candidate := range [][2]string{{normalized, written}, {twin(normalized), twin(written)}} {
		if s.blackholedHost(normalized) {
			break
		}
		root := ipv4(candidate[0])
		reply, err := send(ctx, cfg.Getenv, "GET", root+"/models", headers, nil, 10*time.Second, true)
		if err == nil {
			s.reached(normalized)
		}
		if err == nil && (reply.status == 401 || reply.status == 403) {
			log.Debug().Int("status", reply.status).Str("url", candidate[1]+"/models").Msg("Model listing request refused, trying URL variant")
			if refused == nil {
				noted(ctx, func(u *Unlisted) {
					kept := *u
					refused = &kept
				})
			}
			continue
		}
		if err == nil && !reply.ok() {
			err = &StatusError{Status: reply.status, URL: root + "/models"}
		}
		if err != nil {
			failed, failedAt = err, [2]string{root, candidate[1]}
			if connectTimeout(err) {
				s.blackhole(normalized)
			}
			continue
		}
		data, err := reply.json()
		items, ok := listedItems(data)
		if err != nil || !ok {
			noted(ctx, func(u *Unlisted) { u.Shape = true })
			continue
		}
		rows := Rows(items, nil)
		for _, enricher := range m.Registry.endpointEnrichers() {
			enricher.EnrichEndpoint(ctx, cfg, rows, root, headers, items, server)
		}
		return rows, true
	}
	if failed != nil {
		log.Debug().Str("url", written+"/models").Str("error", failedAs(failed.Error(), failedAt[0], failedAt[1])).
			Msg("Failed to fetch model listing")
	}
	if refused != nil {
		noted(ctx, func(u *Unlisted) { *u = *refused })
	}
	return nil, false
}

// keptEndpoint returns cached endpoint listing rows for offline lookups without making requests or running key commands.
func (m *Models) keptEndpoint(cfg *config.Config, route provider.Route) ([]provider.Facts, bool) {
	kept, held := m.keptRow(cfg, route)
	if !held || !kept.Endpoint {
		return nil, false
	}
	rows := make([]provider.Facts, len(kept.Rows))
	for i, row := range kept.Rows {
		rows[i] = row.Clone()
	}
	return rows, true
}

// listingHeaders builds HTTP headers for a model listing request, applying route headers case-insensitively over auth headers.
func listingHeaders(route provider.Route, key string) map[string]string {
	headers := map[string]string{"Accept": "application/json", "User-Agent": provider.UserAgent("icebath-cli")}
	maps.Copy(headers, route.ModelsKeyForm().Headers(key))
	for name, value := range route.Headers {
		for prior := range headers {
			if strings.EqualFold(prior, name) {
				delete(headers, prior)
			}
		}
		headers[name] = value
	}
	return headers
}

// failedAs rewrites resolved URLs and hosts in error messages back to the configured unexpanded address.
func failedAs(text, read, written string) string {
	if read == "" || read == written {
		return text
	}
	text = strings.ReplaceAll(text, read, written)
	if from, to := hostIn(read), hostIn(written); from != "" && to != "" && from != to {
		text = strings.ReplaceAll(text, from, to)
	}
	return text
}

// hostIn extracts the host and port authority from a URL string.
func hostIn(address string) string {
	_, rest, ok := strings.Cut(address, "://")
	if !ok {
		return ""
	}
	host, _, _ := strings.Cut(rest, "/")
	return host
}

// fingerprint returns a short non-secret SHA-256 prefix of key, or "" if empty.
func fingerprint(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// positive returns the positive integer value of a JSON float64, or 0 otherwise.
func positive(v any) int {
	if n, ok := v.(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}

// Positive returns the positive integer value of a JSON float64, or 0 otherwise.
func Positive(v any) int {
	return positive(v)
}

// Plausible parses a JSON number or numeric string within valid context window bounds.
func Plausible(v any) (int, bool) {
	return plausible(v)
}

// plausible parses a JSON number or numeric string within valid context window bounds.
func plausible(v any) (int, bool) {
	var n int
	switch t := v.(type) {
	case float64:
		n = int(t)
	case string:
		parsed, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(t), ",", ""))
		if err != nil {
			return 0, false
		}
		n = parsed
	default:
		return 0, false
	}
	return n, n >= 1024 && n <= 10_000_000
}

// firstInt performs a depth-first search over payload for the first plausible integer under any of keys.
func firstInt(payload map[string]any, keys []string) (int, bool) {
	found, ok := 0, false
	walk(payload, func(object map[string]any) bool {
		for _, key := range slices.Sorted(maps.Keys(object)) {
			if slices.Contains(keys, strings.ToLower(key)) {
				if n, good := plausible(object[key]); good {
					found, ok = n, true
					return false
				}
			}
		}
		return true
	})
	return found, ok
}

// walk visits every nested map in value depth-first until visit returns false.
func walk(value any, visit func(map[string]any) bool) bool {
	switch v := value.(type) {
	case map[string]any:
		if !visit(v) {
			return false
		}
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if !walk(v[key], visit) {
				return false
			}
		}
	case []any:
		for _, item := range v {
			if !walk(item, visit) {
				return false
			}
		}
	}
	return true
}

// priceUnit returns how many tokens one price in a pricing unit string covers and reports whether unit is known.
func priceUnit(unit string) (int64, bool) {
	switch unit {
	case "per_token":
		return 1, true
	case "per_1k_tokens", "per_thousand_tokens":
		return 1_000, true
	case "per_1m_tokens", "per_million_tokens":
		return 1_000_000, true
	}
	return 0, false
}

// priceNames maps canonical price fields to known JSON key aliases.
var priceNames = []struct {
	field   string
	aliases []string
}{
	{"prompt", []string{"prompt", "input", "input_cost_per_token", "prompt_token_cost"}},
	{"completion", []string{"completion", "output", "output_cost_per_token", "completion_token_cost"}},
	{"request", []string{"request", "request_cost"}},
	{"cache_read", []string{"cache_read", "cached_prompt", "input_cache_read", "cache_read_cost_per_token"}},
	{"cache_write", []string{"cache_write", "cache_creation", "input_cache_write", "cache_write_cost_per_token"}},
	{"cache_write_1h", []string{"cache_write_1h", "input_cache_write_1h"}},
}

// listedPrice extracts per-million-token USD pricing (and per-request fee) from a model entry, or nil if unavailable or invalid.
func listedPrice(model map[string]any) *provider.Price {
	rates, scale := listedPrices(model)
	million := func(key string, by *big.Rat) string {
		value, ok := Rate(rates[key])
		if !ok {
			return ""
		}
		return cmp.Or(strings.TrimSuffix(strings.TrimRight(value.Mul(value, by).FloatString(12), "0"), "."), "0")
	}
	// Reject the entire pricing block if the per-request fee is invalid so requests are not underbilled.
	if _, ok := Rate(rates["request"]); rates["request"] != "" && !ok {
		return nil
	}
	price := provider.Price{Input: million("prompt", scale), Output: million("completion", scale), CacheRead: million("cache_read", scale),
		CacheWrite: million("cache_write", scale), CacheWriteLong: million("cache_write_1h", scale), Request: million("request", big.NewRat(1, 1)),
		Version: FromProvider}
	if price.Input == "" && price.Output == "" && price.Request == "" {
		return nil
	}
	return &price
}

// listedPrices extracts raw price strings and the scaling factor to convert token rates to per-million rates.
func listedPrices(model map[string]any) (map[string]string, *big.Rat) {
	pick := func(source map[string]any, fields [][2]string) map[string]string {
		out := map[string]string{}
		for _, field := range fields {
			if text := stated(source[field[1]]); text != "" {
				out[field[0]] = text
			}
		}
		return out
	}
	// NovitaAI reports per-million prices in ten-thousandths of a dollar.
	novita := [][2]string{{"prompt", "input_token_price_per_m"}, {"completion", "output_token_price_per_m"}}
	for _, field := range novita {
		if model[field[1]] != nil {
			return pick(model, novita), big.NewRat(1, 10_000)
		}
	}
	if metadata, ok := model["metadata"].(map[string]any); ok {
		if listed, ok := metadata["pricing"].(map[string]any); ok {
			deepinfra := [][2]string{{"prompt", "input_tokens"}, {"completion", "output_tokens"}, {"cache_read", "cache_read_tokens"}}
			for _, field := range deepinfra {
				if _, has := listed[field[1]]; has {
					return pick(listed, deepinfra), big.NewRat(1, 1)
				}
			}
		}
	}
	// Exclude models.dev "limit" objects where "input" and "output" are token counts, not prices.
	priced := maps.Clone(model)
	delete(priced, "limit")
	delete(priced, "limits")
	var rates map[string]string
	scale := big.NewRat(1_000_000, 1)
	walk(priced, func(object map[string]any) bool {
		lower := map[string]any{}
		for key, value := range object {
			lower[strings.ToLower(key)] = value
		}
		found := map[string]string{}
		for _, name := range priceNames {
			for _, alias := range name.aliases {
				if v, ok := lower[alias]; ok && v != nil && v != "" {
					if text := stated(v); text != "" {
						found[name.field] = text
					}
					break
				}
			}
		}
		if len(found) == 0 {
			return true
		}
		rates = found
		if tokens, known := priceUnit(strings.ToLower(strings.TrimSpace(text(lower["unit"])))); known {
			scale = big.NewRat(1_000_000, tokens)
			return false
		}
		// Rates of $0.001 or higher must already be per-million rather than per-token.
		for field, listed := range found {
			if value, ok := Rate(listed); ok && field != "request" && value.Cmp(big.NewRat(1, 1_000)) >= 0 {
				scale = big.NewRat(1, 1)
				break
			}
		}
		return false
	})
	return rates, scale
}

// Rate parses a non-negative finite number from a JSON number or string as an exact *big.Rat.
func Rate(v any) (*big.Rat, bool) {
	text := strings.TrimSpace(Scalar(v))
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil, false
	}
	return new(big.Rat).SetString(text)
}

// stated formats a valid numeric JSON value as a decimal string, or "" otherwise.
func stated(v any) string {
	text := strings.TrimSpace(Scalar(v))
	if _, err := strconv.ParseFloat(text, 64); err != nil && !errors.Is(err, strconv.ErrRange) {
		return ""
	}
	return text
}

// Scalar formats a JSON string or float64 as a string, or "" otherwise.
func Scalar(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

// number parses a float64, int, or numeric string into a float64.
func number(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case string:
		n, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return n, err == nil
	}
	return 0, false
}
