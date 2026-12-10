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

// contextKeys and outputKeys are the keys a listing may give a model's context window under, and its most output.
var (
	contextKeys = []string{"context_length", "context_window", "context_size", "max_context_length", "max_position_embeddings", "max_model_len",
		"max_input_tokens", "max_sequence_length", "max_seq_len", "n_ctx_train", "n_ctx", "ctx_size", "loaded_context_length"}
	outputKeys = []string{"max_completion_tokens", "max_output_tokens", "max_tokens"}
)

// Endpoint reads the models listing at the route's address as an OpenAI-style server answers it, at the base and its v1 twin, and maps
// every row to facts. Registered EndpointLister and EndpointEnricher plugins can handle or augment server-specific formats.
// Every address it logs is shown as the settings write it.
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
	// A refusal of the key at one of the two is the reason given when neither lists, over what the other answered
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
			log.Debug().Int("status", reply.status).Str("url", candidate[1]+"/models").Msg("A models listing was refused, so its twin is asked")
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
			Msg("A models listing could not be read")
	}
	if refused != nil {
		noted(ctx, func(u *Unlisted) { *u = *refused })
	}
	return nil, false
}

// keptEndpoint returns, for a read inside the offline scope, the rows that the last read of the models path at the route's address kept
// for the route, at any age. No server is asked, no key command runs and no failure is noted.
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

// listingHeaders returns the headers of a request for the models at the route's address, with the key in the form the provider sends it
// outside its API, then the route's own headers over them whatever their case.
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

// positive returns the positive whole number of a decoded JSON number. It is 0 for anything else.
func positive(v any) int {
	if n, ok := v.(float64); ok && n > 0 {
		return int(n)
	}
	return 0
}

// Positive returns the positive whole number of a decoded JSON number. It is 0 for anything else.
func Positive(v any) int {
	return positive(v)
}

// Plausible returns a whole number in the bounds a window can have, from a number or its text.
func Plausible(v any) (int, bool) {
	return plausible(v)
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

// priceUnits maps the units a listing may price its token rates in to the tokens a rate in each is for.
var priceUnits = map[string]int64{"per_token": 1, "per_1k_tokens": 1_000, "per_thousand_tokens": 1_000, "per_1m_tokens": 1_000_000,
	"per_million_tokens": 1_000_000}

// priceNames lists the names a listing may give each price under. Every price but the request fee is a rate for a token.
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

// listedPrice returns a listed model's price in USD for a million tokens, with its request fee as stated. It is nil when the item states no
// price, or states a request price that is no price.
func listedPrice(model map[string]any) *provider.Price {
	rates, scale := listedPrices(model)
	million := func(key string, by *big.Rat) string {
		value, ok := Rate(rates[key])
		if !ok {
			return ""
		}
		return cmp.Or(strings.TrimSuffix(strings.TrimRight(value.Mul(value, by).FloatString(12), "0"), "."), "0")
	}
	// A request price that is no price leaves the whole price unknown, since leaving out the fee would bill the request too little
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

// listedPrices returns a listed model's prices as it states them, by price field, and the multiplier that takes a stated token rate to the
// rate for a million tokens. The per million fields of NovitaAI and DeepInfra come first, then the first object anywhere in the item that
// gives any price, in the unit the object states. The request fee is a price for a request, so no unit applies to it.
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
	// NovitaAI states its prices for a million tokens in ten thousandths of a dollar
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
	// A limit object in the models.dev layout gives token counts under input and output, which are no prices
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
		if tokens, known := priceUnits[strings.ToLower(strings.TrimSpace(text(lower["unit"])))]; known {
			scale = big.NewRat(1_000_000, tokens)
			return false
		}
		// A token rate of a tenth of a cent or more can't be a token's price, so the object quotes for a million tokens. The request fee
		// and a rate that is no price say nothing of the unit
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

// Rate returns a listed price, given as a JSON number or as its text, as an exact number. ok is false for a value that is no number, and
// for a number that is no price: a negative one, which a listing gives for a model whose price depends on the model it routes to, or one
// that is not finite.
func Rate(v any) (*big.Rat, bool) {
	text := strings.TrimSpace(Scalar(v))
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || n < 0 || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil, false
	}
	return new(big.Rat).SetString(text)
}

// stated returns the text of a listed price that is a number, with a JSON number written out in full, and empty for anything else.
func stated(v any) string {
	text := strings.TrimSpace(Scalar(v))
	if _, err := strconv.ParseFloat(text, 64); err != nil && !errors.Is(err, strconv.ErrRange) {
		return ""
	}
	return text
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
