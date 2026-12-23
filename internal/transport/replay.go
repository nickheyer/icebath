package transport

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// ErrUnbounded indicates a recorded request cannot be replayed with a bounded output cap.
var ErrUnbounded = errors.New("request cannot be replayed with a small output cap; prompt cache not kept warm")

// errMoved indicates the active route differs from the route that originally sent the attempt.
var errMoved = errors.New("provider changed since request was sent; prompt cache not kept warm")

// Replay resends a recorded attempt with output capped at cap to keep its prompt cache warm.
// It bypasses middleware, retries, route preparation, and attempt recording, refreshing auth once on 401
// or raising cap once if rejected for a higher model minimum output limit.
func (r *Registry) Replay(ctx context.Context, cfg *config.Config, route provider.Route, sent *provider.Sent, cap int) (*provider.Response,
	error) {
	if sent == nil || len(sent.Body) == 0 {
		return nil, ErrUnbounded
	}
	route = wired(route, r.addressed(route)...)
	// Reject replay if account, endpoint, API mode, or model changed since the original attempt.
	if route.Mode != sent.Mode || route.Provider != sent.Route.Provider || route.Account != sent.Route.Account ||
		route.Model != sent.Route.Model || strings.TrimRight(route.BaseURL, "/") != strings.TrimRight(sent.Route.BaseURL, "/") {
		return nil, errMoved
	}
	var body map[string]any
	_ = json.Unmarshal(sent.Body, &body)
	model, _ := body["model"].(string)
	model = cmp.Or(strings.TrimSpace(model), sent.Route.Model, route.Model)
	cap = max(cap, 1, r.leastOutput(ctx, cfg, route, model))
	client, err := r.replayer(ctx, route)
	if err != nil {
		return nil, err
	}
	if !client.Bounds(sent, cap) {
		return nil, ErrUnbounded
	}
	renewed, raised := false, false
	for {
		response, err := client.Replay(ctx, sent, cap)
		if err == nil || ctx.Err() != nil || errors.Is(err, ErrUnbounded) {
			return response, err
		}
		failure, _ := errors.AsType[*provider.APIError](err)
		judged := failure != nil && failure.StatusCode == http.StatusUnauthorized && !failure.Own
		switch {
		case judged && !renewed && route.Keeper != nil && route.Keeper.Replace != nil:
			key, ok := route.Keeper.Replace(ctx)
			if !ok {
				return response, err
			}
			renewed, route.APIKey = true, key
			log.Info().Str("provider", route.Provider).Str("model", model).
				Msg("Prompt cache keep-alive auth failed; refreshed credentials and retrying")
			if client, err = r.replayer(ctx, route); err != nil {
				return nil, err
			}
		case !judged && !raised:
			least := r.leastOutput(ctx, cfg, route, model)
			if least <= cap {
				return response, err
			}
			raised, cap = true, least
			log.Info().Str("provider", route.Provider).Str("model", model).Int("cap", cap).
				Msg("Prompt cache keep-alive rejected for output cap; retrying with model minimum")
			if !client.Bounds(sent, cap) {
				return nil, ErrUnbounded
			}
		default:
			return response, err
		}
	}
}

// leastOutput returns the learned minimum output token requirement for model on route, or 0 if unknown.
func (r *Registry) leastOutput(ctx context.Context, cfg *config.Config, route provider.Route, model string) int {
	host := r.knower()
	known := Know(ctx, host, cfg, route, model)
	least := known.Facts.MinOutput
	if host != nil && cfg != nil {
		least = max(least, host.Learned(cfg, known.Route()).MinOutput)
	}
	return least
}

// replayer creates an un-wrapped Replayer client for route using a freshly minted token if configured.
func (r *Registry) replayer(ctx context.Context, route provider.Route) (provider.Replayer, error) {
	factory, ok := r.Factories()[route.Mode]
	if !ok {
		return nil, ErrUnbounded
	}
	if route.Token != nil {
		key, err := route.Token(ctx)
		if err != nil {
			return nil, err
		}
		route.APIKey = key
	}
	made, err := factory(route)
	if err != nil {
		return nil, err
	}
	replayer, ok := made.(provider.Replayer)
	if !ok {
		return nil, ErrUnbounded
	}
	return replayer, nil
}

// Chat Completions output-cap keys that can appear at top level or inside extra_body.
var chatCaps = []string{"max_tokens", "max_completion_tokens", "max_output_tokens"}

// BoundedChat rewrites a Chat Completions body for non-streaming keep-alive replay with output limited to cap.
func BoundedChat(body map[string]any, cap int, field string) {
	delete(body, "stream")
	delete(body, "stream_options")
	_, completion := body["max_completion_tokens"]
	_, plain := body["max_tokens"]
	delete(body, "max_output_tokens")
	if completion {
		body["max_completion_tokens"] = cap
	}
	if plain {
		body["max_tokens"] = cap
	}
	if !completion && !plain {
		body[cmp.Or(field, "max_tokens")] = cap
	}
	if extra, ok := body["extra_body"].(map[string]any); ok {
		for _, key := range chatCaps {
			delete(extra, key)
		}
	}
}

// Resent serializes payload while preserving raw bytes and key order from recorded for all unmodified values
// so prompt cache prefixes remain byte-identical.
func Resent(recorded, payload []byte) []byte {
	var value any
	if !Exact(payload, &value) {
		return payload
	}
	if _, ok := value.(map[string]any); !ok {
		return payload
	}
	out, _ := relaid(value, bytes.TrimSpace(recorded))
	return out
}

// relaid serializes value using raw bytes where unchanged, reporting whether the result matches raw identically.
func relaid(value any, raw []byte) ([]byte, bool) {
	switch typed := value.(type) {
	case map[string]any:
		keys, fields, ok := members(raw)
		if !ok {
			break
		}
		same := len(keys) == len(typed)
		var out bytes.Buffer
		out.WriteByte('{')
		written := map[string]bool{}
		put := func(key string, data []byte) {
			if out.Len() > 1 {
				out.WriteByte(',')
			}
			name, _ := json.Marshal(key)
			out.Write(name)
			out.WriteByte(':')
			out.Write(data)
		}
		for _, key := range keys {
			inner, kept := typed[key]
			if !kept || written[key] {
				same = false
				continue
			}
			written[key] = true
			data, unchanged := relaid(inner, fields[key])
			same = same && unchanged
			put(key, data)
		}
		for _, key := range slices.Sorted(maps.Keys(typed)) {
			if !written[key] {
				same = false
				data, _ := relaid(typed[key], nil)
				put(key, data)
			}
		}
		if same {
			return raw, true
		}
		out.WriteByte('}')
		return out.Bytes(), false
	case []any:
		items, ok := elements(raw)
		if !ok {
			break
		}
		same := len(items) == len(typed)
		var out bytes.Buffer
		out.WriteByte('[')
		for i, inner := range typed {
			if i > 0 {
				out.WriteByte(',')
			}
			var from []byte
			if i < len(items) {
				from = items[i]
			}
			data, unchanged := relaid(inner, from)
			same = same && unchanged
			out.Write(data)
		}
		if same {
			return raw, true
		}
		out.WriteByte(']')
		return out.Bytes(), false
	default:
		var was any
		if len(raw) > 0 && Exact(raw, &was) && reflect.DeepEqual(was, value) {
			return raw, true
		}
	}
	data, err := json.Marshal(value)
	if err != nil {
		return []byte("null"), false
	}
	return data, false
}

// members parses top-level object keys in order along with their raw JSON values, keeping the last value for duplicates.
func members(raw []byte) ([]string, map[string][]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if open, err := decoder.Token(); err != nil || open != json.Delim('{') {
		return nil, nil, false
	}
	var keys []string
	fields := map[string][]byte{}
	for decoder.More() {
		token, err := decoder.Token()
		key, ok := token.(string)
		var value json.RawMessage
		if err != nil || !ok || decoder.Decode(&value) != nil {
			return nil, nil, false
		}
		if _, twice := fields[key]; !twice {
			keys = append(keys, key)
		}
		fields[key] = value
	}
	return keys, fields, true
}

// elements parses a raw JSON array into its element raw JSON slices in order.
func elements(raw []byte) ([][]byte, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if open, err := decoder.Token(); err != nil || open != json.Delim('[') {
		return nil, false
	}
	var items [][]byte
	for decoder.More() {
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, false
		}
		items = append(items, value)
	}
	return items, true
}
