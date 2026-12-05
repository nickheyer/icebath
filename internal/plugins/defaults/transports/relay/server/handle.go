package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	relayconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes of the body of a request
const bodyLimit = 10_000_000

// Names a request on this computer is sent to by
var loopbackHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

// Source of the requests the relay sends, as the providers' hosts see it
const source = "relay"

// Headers of a provider's answer a client may read: how much of its limits is left and when to try again, every vendor's, never one that
// carries the sign-in
func limitHeader(name string) bool {
	return provider.LimitHeader(name)
}

// A failure as the relay answers it, in the shape of the dialect the client speaks
type failure struct {
	Status int
	// invalid_request, authentication, permission, not_found, rate_limit, overloaded, api_error
	Kind    string
	Message string
	Headers map[string]string
}

func (f *failure) Error() string { return f.Message }

// One way of asking a model a client may speak: how its requests read, and how answers and failures are written in it
type dialect interface {
	// What the request asks: the request for the provider, the model it names, and whether the answer streams
	read(body []byte) (*provider.Request, string, bool, error)
	// The whole answer
	answer(w http.ResponseWriter, model string, response *provider.Response)
	// An answer written as it comes: started at once, told each event, ended with the response or the failure
	stream(w http.ResponseWriter, model string) streaming
	fail(w http.ResponseWriter, f *failure)
}

// An answer written as it comes
type streaming interface {
	event(event provider.StreamEvent) error
	end(response *provider.Response)
	fail(f *failure)
}

// Lowercased host without a trailing dot, an IP literal in its compressed form
func canonicalHost(host string) string {
	host = strings.TrimRight(strings.ToLower(host), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String()
	}
	return host
}

// Hostname and port of a Host header or an Origin, false when malformed so the request is refused
func authority(raw string) (string, int, bool) {
	if raw == "" || strings.ContainsAny(raw, "@/\\?# \t") {
		return "", 0, false
	}
	parsed, err := url.Parse("//" + raw)
	if err != nil || parsed.Hostname() == "" {
		return "", 0, false
	}
	port := 80
	if text := parsed.Port(); text != "" {
		n, err := strconv.Atoi(text)
		if err != nil || n < 0 || n > 65535 {
			return "", 0, false
		}
		if n != 0 {
			port = n
		}
	}
	return canonicalHost(parsed.Hostname()), port, true
}

// Why a request must be refused as one a page of a browser made, or one sent to a name that leads here by a DNS trick. Empty when its
// Host, Origin and Sec-Fetch-Site pass. A listener of every address takes any Host, and no Origin at all
func browserRefusal(r *http.Request, bound string) string {
	wildcard := false
	if addr, err := netip.ParseAddr(bound); bound == "" || err == nil && addr.IsUnspecified() {
		wildcard = true
	}
	host, port, ok := authority(r.Host)
	if !ok || !wildcard && !loopbackHosts[host] && host != canonicalHost(bound) {
		return "This relay takes requests sent to its own address alone."
	}
	if origin := r.Header.Values("Origin"); len(origin) > 0 {
		scheme, rest, sep := strings.Cut(strings.TrimSpace(origin[0]), "://")
		originHost, originPort, originOK := authority(rest)
		if wildcard || !sep || !strings.EqualFold(scheme, "http") || !originOK || originHost != host || originPort != port {
			return "This relay takes no request a page of a browser makes."
		}
	}
	trusted := map[string]bool{"none": true, "same-origin": !wildcard}
	if site := r.Header.Values("Sec-Fetch-Site"); len(site) > 0 && !trusted[strings.ToLower(strings.TrimSpace(site[0]))] {
		return "This relay takes no request a page of a browser makes."
	}
	return ""
}

// The key a request carries, as OpenAI and Anthropic clients send it
func keyOf(r *http.Request) string {
	if bearer, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return strings.TrimSpace(bearer)
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// What the profile's listener at the address answers
func (r *Relay) handler(profile, bound string) http.Handler {
	host, _, err := net.SplitHostPort(bound)
	if err != nil {
		host = bound
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})
	dialects := map[string]dialect{"chat": chat{}, "responses": responses{}, "messages": messages{}}
	for name, path := range map[string]string{"chat": "/v1/chat/completions", "responses": "/v1/responses", "messages": "/v1/messages"} {
		d := dialects[name]
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, request *http.Request) { r.serve(w, request, profile, name, d) })
	}
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, request *http.Request) { r.listModels(w, request, profile) })
	mux.HandleFunc("/", func(w http.ResponseWriter, request *http.Request) {
		chat{}.fail(w, &failure{Status: http.StatusNotFound, Kind: "not_found", Message: "The relay answers POST /v1/chat/completions, " +
			"/v1/responses and /v1/messages, and GET /v1/models, not " + request.Method + " " + request.URL.Path + "."})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if refusal := browserRefusal(request, host); refusal != "" {
			chat{}.fail(w, &failure{Status: http.StatusForbidden, Kind: "permission", Message: refusal})
			return
		}
		mux.ServeHTTP(w, request)
	})
}

// admit returns the client that sent the request. It refuses the request in the dialect when the key does not belong to any client in
// the profile, or when the client reached its limit
func (r *Relay) admit(w http.ResponseWriter, request *http.Request, cfg *config.Config, d dialect) (Client, bool) {
	client, ok := r.holder(cfg, keyOf(request))
	if !ok {
		d.fail(w, &failure{Status: http.StatusUnauthorized, Kind: "authentication",
			Message: "The relay only accepts requests with a client key. Create a client on the relay page in icebath."})
		return Client{}, false
	}
	if wait, ok := r.allow(cfg, client); !ok {
		seconds := strconv.Itoa(max(1, int(wait.Round(time.Second).Seconds())))
		d.fail(w, &failure{Status: http.StatusTooManyRequests, Kind: "rate_limit", Headers: map[string]string{"Retry-After": seconds},
			Message: fmt.Sprintf("%s may send %d requests a minute through the relay. Send it again in %s seconds.", client.Name, client.Limit,
				seconds)})
		return Client{}, false
	}
	return client, true
}

// Answers one request of a model in the dialect: read, routed to the provider through its transport, and answered whole or as it comes
func (r *Relay) serve(w http.ResponseWriter, request *http.Request, profile, name string, d dialect) {
	started := time.Now()
	cfg := r.config.In(profile)
	client, ok := r.admit(w, request, cfg, d)
	if !ok {
		r.told(Served{Profile: profile, Dialect: name, Outcome: "denied"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, request.Body, bodyLimit))
	if err != nil {
		message := "The body of the request could not be read. Send it again."
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			message = "The request is larger than the " + strs.Size(bodyLimit) + " a request may be."
		}
		d.fail(w, &failure{Status: http.StatusBadRequest, Kind: "invalid_request", Message: message})
		return
	}
	asked, model, stream, err := d.read(body)
	if err != nil {
		d.fail(w, failed(err))
		r.count(cfg, client.Name, nil, 0, true)
		r.told(Served{Profile: profile, Dialect: name, Outcome: "denied"})
		return
	}
	route, made, shown, err := r.resolve(request.Context(), cfg, client, model)
	if err != nil {
		d.fail(w, failed(err))
		r.count(cfg, client.Name, nil, 0, true)
		r.told(Served{Profile: profile, Dialect: name, Outcome: "denied"})
		return
	}
	asked.Model, asked.Config, asked.Source = route.Model, cfg, source
	ctx := request.Context()
	var response *provider.Response
	if stream {
		out := d.stream(w, shown)
		response, err = made.Stream(ctx, asked, out.event)
		if err != nil {
			out.fail(failed(err))
		} else {
			out.end(response)
		}
	} else {
		response, err = made.Stream(ctx, asked, func(provider.StreamEvent) error { return nil })
		if err != nil {
			d.fail(w, failed(err))
		} else {
			for header, values := range response.Header {
				if limitHeader(header) {
					w.Header()[header] = values
				}
			}
			d.answer(w, shown, response)
		}
	}
	served := Served{Profile: profile, Dialect: name, Provider: route.Provider, Seconds: time.Since(started).Seconds(), Outcome: "ok"}
	cost := 0.0
	switch {
	case err != nil && ctx.Err() != nil:
		served.Outcome = "failed"
	case err != nil:
		served.Outcome = "refused"
		r.log(cfg, fmt.Sprintf("A request from %s for %s on %s was refused: %s", client.Name, route.Model, route.Provider, strs.Line(err.Error())))
	default:
		served.Usage = response.Usage
		if response.Usage != nil && r.models.Host() != nil {
			if priced := r.models.Host().Cost(context.WithoutCancel(ctx), cfg, route, *response.Usage); priced.USD != nil {
				cost, _ = priced.USD.Float64()
			}
		}
	}
	r.count(cfg, client.Name, served.Usage, cost, err != nil)
	r.told(served)
}

// The failure the relay answers for an error: its own as it is. A provider's with its status and its words, a refused sign-in as the
// relay's failure to reach the provider, as the client's key was fine
func failed(err error) *failure {
	if f, ok := errors.AsType[*failure](err); ok {
		return f
	}
	refused, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return &failure{Status: http.StatusBadGateway, Kind: "api_error", Message: strs.Full(err.Error())}
	}
	f := &failure{Status: http.StatusBadGateway, Kind: "api_error", Message: strs.Full(refused.Error())}
	switch refused.Kind {
	case provider.ErrRateLimit, provider.ErrQuota:
		f.Status, f.Kind = http.StatusTooManyRequests, "rate_limit"
	case provider.ErrInvalidRequest, provider.ErrContextOverflow, provider.ErrContentFilter:
		f.Status, f.Kind = http.StatusBadRequest, "invalid_request"
	case provider.ErrModelNotFound:
		f.Status, f.Kind = http.StatusNotFound, "not_found"
	case provider.ErrServer:
		f.Status, f.Kind = http.StatusBadGateway, "overloaded"
	case provider.ErrAuth:
		f.Message = "The relay's sign-in to " + refused.Provider + " was refused: " + f.Message + " Sign it in again in icebath."
	}
	if refused.RetryAfter > 0 {
		f.Headers = map[string]string{"Retry-After": strconv.Itoa(max(1, int(refused.RetryAfter.Round(time.Second).Seconds())))}
	}
	return f
}

// offered returns the profile's providers that the client can reach: those in Available providers, or all providers when that list is
// empty, limited to the client's own providers when the client has a list
func (r *Relay) offered(cfg *config.Config, client Client) []provider.Instance {
	allowed := cfg.GetStringSlice(relayconfig.Providers)
	var out []provider.Instance
	for _, instance := range r.providers.Instances(cfg) {
		if len(allowed) > 0 && !slices.Contains(allowed, instance.ID) {
			continue
		}
		if len(client.Providers) > 0 && !slices.Contains(client.Providers, instance.ID) {
			continue
		}
		out = append(out, instance)
	}
	return out
}

// resolve returns the route and transport client for the requested model, and the model name for answers. provider/model goes to that
// provider. A bare model goes to the new-session provider when the relay offers it, otherwise to the first offered provider
func (r *Relay) resolve(ctx context.Context, cfg *config.Config, client Client, asked string) (provider.Route, provider.Client, string, error) {
	offered := r.offered(cfg, client)
	if len(offered) == 0 {
		return provider.Route{}, nil, "", &failure{Status: http.StatusForbidden, Kind: "permission",
			Message: "The relay does not offer any providers to " + client.Name + ". Check Available providers in the relay settings and " +
				"the client's providers."}
	}
	asked = strings.TrimSpace(asked)
	chosen, model := offered[0], asked
	named := false
	if prefix, rest, ok := strings.Cut(asked, "/"); ok {
		if i := slices.IndexFunc(offered, func(instance provider.Instance) bool { return strings.EqualFold(instance.ID, prefix) }); i >= 0 {
			chosen, model, named = offered[i], rest, true
		}
	}
	if !named {
		if key, _, ok := r.providers.Primary(); ok {
			own := strings.TrimSpace(cfg.GetString(key))
			if i := slices.IndexFunc(offered, func(instance provider.Instance) bool { return instance.ID == own }); i >= 0 {
				chosen = offered[i]
			}
		}
	}
	if host := r.models.Host(); model == "" && host != nil {
		model = host.DefaultModel(cfg, chosen)
		if model == "" {
			if route, err := r.credentials.Route(ctx, chosen, "", nil); err == nil {
				model = host.RouteDefault(ctx, cfg, route)
			}
		}
	}
	if model == "" {
		return provider.Route{}, nil, "", &failure{Status: http.StatusBadRequest, Kind: "invalid_request",
			Message: "The request has no model, and " + chosen.Label() + " has no default model. Give a model, such as " + chosen.ID +
				"/<model>."}
	}
	route, err := r.credentials.Route(ctx, chosen, model, nil)
	if err != nil {
		return provider.Route{}, nil, "", &failure{Status: http.StatusBadGateway, Kind: "api_error",
			Message: chosen.Label() + " can't be reached: " + strs.Full(err.Error())}
	}
	if route.Mode == provider.ModeACP {
		return provider.Route{}, nil, "", &failure{Status: http.StatusBadRequest, Kind: "invalid_request",
			Message: chosen.Label() + " is an agent program, not a model, so the relay can't serve it."}
	}
	made, err := r.transports.Client(route)
	if err != nil {
		return provider.Route{}, nil, "", &failure{Status: http.StatusBadGateway, Kind: "api_error", Message: strs.Full(err.Error())}
	}
	return route, made, chosen.ID + "/" + model, nil
}

// One model the relay offers: its name as requests give it, the provider that serves it and that provider's title, the model's own name
// as its provider lists it, and when the provider says the model came out, zero when it does not say
type Offered struct {
	ID, Provider, Title string
	Name                string
	Released            time.Time
}

// Every model the relay offers the client, each provider's in the order its models host lists them
func (r *Relay) Models(ctx context.Context, cfg *config.Config, client Client) []Offered {
	var out []Offered
	for _, instance := range r.offered(cfg, client) {
		route, err := r.credentials.Route(ctx, instance, instance.Model.Read, nil)
		if err != nil || route.Mode == provider.ModeACP || r.models.Host() == nil {
			continue
		}
		for _, row := range r.models.Host().Catalog(ctx, cfg, route, false).Rows {
			out = append(out, Offered{ID: instance.ID + "/" + row.Facts.ID, Provider: instance.ID, Title: instance.Label(),
				Name: cmp.Or(row.Facts.Title, row.Facts.ID), Released: row.Facts.Released})
		}
	}
	return out
}

// Answers the models a client may name, in the shape of the dialect its headers show: Anthropic's when it sends anthropic-version
func (r *Relay) listModels(w http.ResponseWriter, request *http.Request, profile string) {
	cfg := r.config.In(profile)
	var d dialect = chat{}
	if request.Header.Get("anthropic-version") != "" {
		d = messages{}
	}
	client, ok := r.admit(w, request, cfg, d)
	if !ok {
		r.told(Served{Profile: profile, Dialect: "models", Outcome: "denied"})
		return
	}
	offered := r.Models(request.Context(), cfg, client)
	var body map[string]any
	if _, anthropic := d.(messages); anthropic {
		data := make([]any, len(offered))
		for i, model := range offered {
			created := time.Unix(0, 0).UTC()
			if !model.Released.IsZero() {
				created = model.Released.UTC()
			}
			data[i] = map[string]any{"type": "model", "id": model.ID, "display_name": cmp.Or(model.Name, model.ID),
				"created_at": created.Format(time.RFC3339)}
		}
		body = map[string]any{"data": data, "has_more": false}
		if len(offered) > 0 {
			body["first_id"], body["last_id"] = offered[0].ID, offered[len(offered)-1].ID
		}
	} else {
		data := make([]any, len(offered))
		for i, model := range offered {
			created := int64(0)
			if !model.Released.IsZero() {
				created = model.Released.Unix()
			}
			data[i] = map[string]any{"id": model.ID, "object": "model", "created": created, "owned_by": model.Provider}
		}
		body = map[string]any{"object": "list", "data": data}
	}
	write(w, http.StatusOK, body)
	r.told(Served{Profile: profile, Dialect: "models", Outcome: "ok"})
}

// Writes the value as the JSON answer of the status
func write(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":{"message":"The answer could not be written."}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// Writes the failure's headers before its answer
func headed(w http.ResponseWriter, f *failure) {
	for _, name := range slices.Sorted(maps.Keys(f.Headers)) {
		w.Header().Set(name, f.Headers[name])
	}
}
