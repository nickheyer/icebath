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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// ErrUnbounded is the refusal of a replay that the route's wire can not send with its output held to the cap: a wire that sends no
// recorded attempt again, or an attempt whose reasoning budget or whose wire would lift the cap. The prompt cache of such an attempt is
// never kept warm
var ErrUnbounded = errors.New("This request can't be sent again with a small output cap, so its prompt cache isn't kept warm.")

// A replay asked of a route other than the one that sent the attempt, whose cache the replay can not reach
var errMoved = errors.New("The provider changed since this request was sent, so its prompt cache can't be kept warm.")

// Replay sends a recorded attempt again on the route, not streamed and with its output held to the cap, the way a keep-alive of its prompt
// cache does. It goes through the route's wire alone: no registrant standing on the wire, which already changed the recorded body, no retry,
// no readying of a server and no recording. The cap is at least 1 and at least the least output the model is known to take. A 401 that
// judged the route's credential renews it once through the route's keeper and sends again. A refusal that taught a larger least output,
// which the wire records as it reads the refusal, sends once more with it. Every other failure is returned as it is. ErrUnbounded when the
// route's wire can not hold the output to the cap. The caller bounds the wait with the context
func (r *Registry) Replay(ctx context.Context, cfg *config.Config, route provider.Route, sent *provider.Sent, cap int) (*provider.Response,
	error) {
	if sent == nil || len(sent.Body) == 0 {
		return nil, ErrUnbounded
	}
	route = wired(route, r.addressed(route)...)
	// A route that moved off the account, address, API or model the attempt went to reaches another cache, so nothing is sent on it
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
				Msg("A prompt cache keep-alive was refused its sign-in, so the sign-in was renewed and it was sent once more")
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
				Msg("A prompt cache keep-alive was refused for its output cap, so it was sent once more with the least cap the model takes")
			if !client.Bounds(sent, cap) {
				return nil, ErrUnbounded
			}
		default:
			return response, err
		}
	}
}

// The least output cap the model is known to take on the route, as the models host of the registry's host keeps it, 0 when none is known
func (r *Registry) leastOutput(ctx context.Context, cfg *config.Config, route provider.Route, model string) int {
	host := r.knower()
	known := Know(ctx, host, cfg, route, model)
	least := known.Facts.MinOutput
	if host != nil && cfg != nil {
		least = max(least, host.Learned(cfg, known.Route()).MinOutput)
	}
	return least
}

// The bare client of the route's wire that sends a recorded attempt again, with the key a minted credential gives now. ErrUnbounded when the
// route's wire sends no recorded attempt again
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

// Keys of a chat completions body that may lift a replay's output cap, which a provider's or model's extra_body merged to the top of the body
var chatCaps = []string{"max_tokens", "max_completion_tokens", "max_output_tokens"}

// BoundedChat makes the chat completions body a keep-alive replay: not streamed, its output held to the cap through max_completion_tokens
// when the body sends that field, max_tokens when it sends that one, both when it sends both, and the field given, max_tokens when none is
// given, when it sends neither, and no other field that could lift the cap, at the top of the body or in a nested extra_body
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

// Resent returns the payload of a replay laid out as the recorded body it was made from: every value the replay left as it was goes out
// with the bytes it was recorded with and every field in its recorded place, so the prompt the provider cached reads the same, and only the
// fields the replay set, dropped or added differ, an added one after the recorded ones. The payload as it is when either is no JSON object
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

// relaid encodes the value, decoded with each number kept as written, in the layout of the raw JSON it was decoded from and changed after,
// and reports whether it is the raw JSON unchanged, which then comes back as it is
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

// members returns the keys of a raw JSON object in the order it has them, each with its raw value, the last one for a key it has twice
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

// elements returns the raw items of a raw JSON array in order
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
