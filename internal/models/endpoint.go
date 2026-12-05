package models

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// contextKeys and outputKeys are the keys a listing may give a model's context window under, and its most output.
var (
	contextKeys = []string{"context_length", "context_window", "context_size", "max_context_length", "max_position_embeddings", "max_model_len",
		"max_input_tokens", "max_sequence_length", "max_seq_len", "n_ctx_train", "n_ctx", "ctx_size", "loaded_context_length"}
	outputKeys = []string{"max_completion_tokens", "max_output_tokens", "max_tokens"}
)

// Endpoint reads the models listing at the route's address as an OpenAI-style server answers it, at the base and its v1 twin, and maps
// every row to facts. On a server on this machine, LM Studio's own listing and the windows llama.cpp allocated are read as well. It is
// the listing of a route whose kind no plugin lists for, and a plugin for a kind that serves such a listing can return it from its List.
// Every address it logs is shown as the settings write it.
func (m *Models) Endpoint(ctx context.Context, cfg *config.Config, route provider.Route) ([]provider.Facts, bool) {
	normalized := strings.TrimRight(strings.TrimSpace(route.BaseURL), "/")
	if normalized == "" {
		return nil, false
	}
	s := m.of(cfg)
	if s.blackholedHost(normalized) {
		return nil, false
	}
	headers := bearer(route.APIKey)
	maps.Copy(headers, route.Headers)
	ctx = Routed(ctx, cfg, route)
	local := route.Local || Local(normalized)
	server := ""
	if local {
		server = m.ServerType(ctx, cfg, normalized, route.APIKey)
	}
	if server == "lm-studio" {
		if rows, err := lmstudioRows(ctx, cfg, normalized, headers); err == nil {
			return rows, true
		} else if connectTimeout(err) {
			s.blackhole(normalized)
		}
	}
	// The base and its v1 twin, each beside the same made of the address as the settings write it, which is what is logged
	written := route.Address.Put(normalized)
	twin := func(base string) string {
		if other := strings.TrimRight(strings.TrimSuffix(base, "/v1"), "/"); other != base {
			return other
		}
		return base + "/v1"
	}
	var failed error
	var failedAt [2]string
	for _, candidate := range [][2]string{{normalized, written}, {twin(normalized), twin(written)}} {
		if s.blackholedHost(normalized) {
			break
		}
		root := ipv4(candidate[0])
		reply, err := send(ctx, cfg.Getenv, "GET", root+"/models", headers, nil, 10*time.Second, true)
		if err == nil && (reply.status == 401 || reply.status == 403) {
			log.Debug().Int("status", reply.status).Str("url", candidate[1]+"/models").Msg("A models listing was refused, so its twin was not asked")
			return nil, false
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
		served := server == "llamacpp"
		for _, item := range items {
			if listed, ok := item.(map[string]any); ok && text(listed["owned_by"]) == "llamacpp" {
				served = true
				break
			}
		}
		if served {
			llamacppWindows(ctx, cfg, rows, root, headers)
		}
		return rows, true
	}
	if failed != nil {
		log.Debug().Str("url", written+"/models").Str("error", failedAs(failed.Error(), failedAt[0], failedAt[1])).
			Msg("A models listing could not be read")
	}
	return nil, false
}

// failedAs returns the text of a request's failure with the address read, and its host, put back as the settings write them.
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

// hostIn returns the host and port of an address as its text has them, between its scheme and its path, where a reference may stand in
// for them.
func hostIn(address string) string {
	_, rest, ok := strings.Cut(address, "://")
	if !ok {
		return ""
	}
	host, _, _ := strings.Cut(rest, "/")
	return host
}

// fingerprint returns a short digest of a key that does not reveal it. It is empty when there is no key.
func fingerprint(key string) string {
	if key == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// lmstudioRows reads LM Studio's own listing through the profile's network settings and maps each model to facts: the window its loaded
// instance runs with, and the most it accepts on load as the largest window.
func lmstudioRows(ctx context.Context, cfg *config.Config, normalized string, headers map[string]string) ([]provider.Facts, error) {
	target := ipv4(LMStudioRoot(normalized)) + "/api/v1/models"
	reply, err := send(ctx, cfg.Getenv, "GET", target, headers, nil, 10*time.Second, true)
	if err != nil {
		return nil, err
	}
	if !reply.ok() {
		return nil, &StatusError{Status: reply.status, URL: target}
	}
	items, _ := reply.object()["models"].([]any)
	rows := make([]provider.Facts, 0, len(items))
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		facts, ok := Listed(item)
		if !ok {
			continue
		}
		facts.ID = cmp.Or(strings.TrimSpace(text(item["key"])), facts.ID)
		most := positive(item["max_context_length"])
		facts.Window, facts.Largest = cmp.Or(loadedWindow(item), most, facts.Window), 0
		if most > facts.Window {
			facts.Largest = most
		}
		rows = append(rows, facts)
	}
	return rows, nil
}

// loadedWindow returns the window of the first loaded instance of an LM Studio model. It is 0 when none is loaded.
func loadedWindow(model map[string]any) int {
	instances, _ := model["loaded_instances"].([]any)
	for _, item := range instances {
		instance, _ := item.(map[string]any)
		settings, _ := instance["config"].(map[string]any)
		if n := positive(settings["context_length"]); n > 0 {
			return n
		}
	}
	return positive(model["loaded_context_length"])
}

// llamacppWindows sets the windows llama.cpp allocated for the models it has loaded over what its listing states, and whether it sees
// images, asked through the profile's network settings. The window the weights were trained for becomes the largest window.
func llamacppWindows(ctx context.Context, cfg *config.Config, rows []provider.Facts, root string, headers map[string]string) {
	base := strings.ReplaceAll(strings.TrimRight(root, "/"), "/v1", "")
	props := func(query url.Values) (*answer, error) {
		suffix := ""
		if len(query) > 0 {
			suffix = "?" + query.Encode()
		}
		reply, err := send(ctx, cfg.Getenv, "GET", base+"/v1/props"+suffix, headers, nil, 10*time.Second, true)
		if err == nil && !reply.ok() {
			return send(ctx, cfg.Getenv, "GET", base+"/props"+suffix, headers, nil, 10*time.Second, true)
		}
		return reply, err
	}
	apply := func(i int, reply *answer) {
		object := reply.object()
		settings, _ := object["default_generation_settings"].(map[string]any)
		if n := positive(settings["n_ctx"]); n > 0 {
			if rows[i].Window > n {
				rows[i].Largest = rows[i].Window
			}
			rows[i].Window = n
		}
		if modalities, ok := object["modalities"].(map[string]any); ok {
			if on, _ := modalities["vision"].(bool); on {
				seesImages(&rows[i])
			}
		}
	}
	reply, err := props(nil)
	if err != nil {
		return
	}
	if reply.ok() {
		served := text(reply.object()["model_alias"])
		for i := range rows {
			if rows[i].ID == served || len(rows) == 1 {
				apply(i, reply)
			}
		}
		return
	}
	listed, err := send(ctx, cfg.Getenv, "GET", base+"/models", headers, nil, 10*time.Second, true)
	if err != nil || !listed.ok() {
		return
	}
	data, _ := listed.object()["data"].([]any)
	for _, item := range data[:min(len(data), 16)] {
		child, _ := item.(map[string]any)
		id := text(child["id"])
		status, _ := child["status"].(map[string]any)
		i := slices.IndexFunc(rows, func(row provider.Facts) bool { return row.ID == id })
		if value := text(status["value"]); id == "" || i < 0 || value != "loaded" && value != "ready" {
			continue
		}
		if reply, err := props(url.Values{"model": {id}, "autoload": {"false"}}); err == nil && reply.ok() {
			apply(i, reply)
			continue
		}
		args := texts(status["args"])
		for j := 0; j+1 < len(args); j++ {
			if n, ok := plausible(args[j+1]); ok && (args[j] == "--ctx-size" || args[j] == "-c") {
				if rows[i].Window > n {
					rows[i].Largest = rows[i].Window
				}
				rows[i].Window = n
			}
		}
	}
}

// positive returns the positive whole number of a decoded JSON number. It is 0 for anything else.
func positive(v any) int {
	if n, ok := v.(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}

// plausible returns a whole number in the bounds a window can have, from a number or its text.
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

// firstInt returns the first plausible number under any of the keys anywhere in the payload, with nested objects walked depth first in
// key order.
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

// walk visits every object nested in a value depth first, and stops when the visit says so.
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

// priceUnits maps the units a listing may price in to their divisors.
var priceUnits = map[string]float64{"per_token": 1, "per_1k_tokens": 1_000, "per_thousand_tokens": 1_000, "per_1m_tokens": 1_000_000,
	"per_million_tokens": 1_000_000}

// priceNames lists the names a listing may give each price under.
var priceNames = []struct {
	field   string
	aliases []string
}{
	{"prompt", []string{"prompt", "input", "input_cost_per_token", "prompt_token_cost"}},
	{"completion", []string{"completion", "output", "output_cost_per_token", "completion_token_cost"}},
	{"request", []string{"request", "request_cost"}},
	{"cache_read", []string{"cache_read", "cached_prompt", "input_cache_read", "cache_read_cost_per_token"}},
	{"cache_write", []string{"cache_write", "cache_creation", "input_cache_write", "cache_write_cost_per_token"}},
}

// listedPrice returns a listed model's price in USD for a million tokens. It is nil when the item states no price.
func listedPrice(model map[string]any) *provider.Price {
	pricing := listedPrices(model)
	million := func(key string) string {
		if value, ok := new(big.Rat).SetString(strings.TrimSpace(pricing[key])); ok && pricing[key] != "" {
			return cmp.Or(strings.TrimSuffix(strings.TrimRight(value.Mul(value, big.NewRat(1_000_000, 1)).FloatString(12), "0"), "."), "0")
		}
		return ""
	}
	price := provider.Price{Input: million("prompt"), Output: million("completion"), CacheRead: million("cache_read"),
		CacheWrite: million("cache_write"), Version: FromProvider}
	if request, ok := new(big.Rat).SetString(strings.TrimSpace(pricing["request"])); ok && pricing["request"] != "" {
		price.Request = cmp.Or(strings.TrimSuffix(strings.TrimRight(request.FloatString(12), "0"), "."), "0")
	}
	if price.Input == "" && price.Output == "" && price.Request == "" {
		return nil
	}
	return &price
}

// listedPrices returns a listed model's prices for a token, from the per million fields of NovitaAI and DeepInfra first, then the first
// object anywhere in the item that gives any price.
func listedPrices(model map[string]any) map[string]string {
	perToken := func(source map[string]any, fields [][2]string, divisor float64) map[string]string {
		out := map[string]string{}
		for _, field := range fields {
			if n, ok := number(source[field[1]]); ok {
				out[field[0]] = strconv.FormatFloat(n/divisor, 'g', -1, 64)
			}
		}
		return out
	}
	novita := [][2]string{{"prompt", "input_token_price_per_m"}, {"completion", "output_token_price_per_m"}}
	for _, field := range novita {
		if model[field[1]] != nil {
			return perToken(model, novita, 10_000*1_000_000)
		}
	}
	if metadata, ok := model["metadata"].(map[string]any); ok {
		if listed, ok := metadata["pricing"].(map[string]any); ok {
			deepinfra := [][2]string{{"prompt", "input_tokens"}, {"completion", "output_tokens"}, {"cache_read", "cache_read_tokens"}}
			for _, field := range deepinfra {
				if _, has := listed[field[1]]; has {
					return perToken(listed, deepinfra, 1_000_000)
				}
			}
		}
	}
	var result map[string]string
	walk(model, func(object map[string]any) bool {
		lower := map[string]any{}
		for key, value := range object {
			lower[strings.ToLower(key)] = value
		}
		rates := map[string]float64{}
		for _, name := range priceNames {
			for _, alias := range name.aliases {
				if v, ok := lower[alias]; ok && v != nil && v != "" {
					if n, ok := number(v); ok {
						rates[name.field] = n
					}
					break
				}
			}
		}
		if len(rates) == 0 {
			return true
		}
		divisor, known := priceUnits[strings.ToLower(strings.TrimSpace(text(lower["unit"])))]
		if !known {
			// A quote of a tenth of a cent or more can't be a token's price, so it is for a million
			divisor = 1
			for _, v := range rates {
				if v >= 0.001 {
					divisor = 1_000_000
					break
				}
			}
		}
		result = map[string]string{}
		for field, v := range rates {
			result[field] = strconv.FormatFloat(v/divisor, 'g', -1, 64)
		}
		return false
	})
	return result
}

// Scalar returns the text of a decoded JSON scalar, with a number written out in full. It is empty for anything else.
func Scalar(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	}
	return ""
}

// number returns the number of a decoded value or its text.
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
