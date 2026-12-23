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

	"github.com/lotekrelay/icebath/v2/internal/config"
	relayconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/relay/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// bodyLimit caps incoming request body size at 10 MB.
const bodyLimit = 10_000_000

// loopbackHost reports whether host is a hostname treated as loopback.
func loopbackHost(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

// source identifies relay-originated requests to provider hosts.
const source = "relay"

// limitHeader reports whether header name is a rate-limit header safe to forward to clients.
func limitHeader(name string) bool {
	return provider.LimitHeader(name)
}

// copyLimitHeaders copies recognized rate-limit headers from src into dst.
func copyLimitHeaders(dst, src http.Header) {
	for header, values := range src {
		if limitHeader(header) {
			dst[header] = slices.Clone(values)
		}
	}
}

// failure represents an HTTP error formatted by the active dialect.
type failure struct {
	Status int
	// invalid_request, authentication, permission, not_found, rate_limit, overloaded, api_error
	Kind    string
	Message string
	Headers map[string]string
}

func (f *failure) Error() string { return f.Message }

// dialect translates between an external HTTP API format and internal provider requests. A dialect value serves one request, and answer
// and stream shape the reply to the request that read last parsed.
type dialect interface {
	// read parses the request body into a provider request, model name, and stream flag.
	read(body []byte) (*provider.Request, string, bool, error)
	// answer writes a complete non-streaming response.
	answer(w http.ResponseWriter, model string, response *provider.Response)
	// stream starts a streaming response writer.
	stream(w http.ResponseWriter, model string) streaming
	fail(w http.ResponseWriter, f *failure)
}

// streaming writes incremental stream events and terminal status.
type streaming interface {
	started() bool
	event(event provider.StreamEvent) error
	end(response *provider.Response)
	fail(f *failure)
	// stop ends the keepalive comments of a stream that started, and returns once none can be written.
	stop()
}

// canonicalHost normalizes a hostname or IP literal.
func canonicalHost(host string) string {
	host = strings.TrimRight(strings.ToLower(host), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.String()
	}
	return host
}

// authority parses host and port from a Host or Origin authority string.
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

// browserRefusal rejects requests with mismatched Host/Origin headers or browser fetch headers to prevent DNS rebinding and CSRF.
func browserRefusal(r *http.Request, bound string) string {
	wildcard := false
	if addr, err := netip.ParseAddr(bound); bound == "" || err == nil && addr.IsUnspecified() {
		wildcard = true
	}
	host, port, ok := authority(r.Host)
	if !ok || !wildcard && !loopbackHost(host) && host != canonicalHost(bound) {
		return "Relay only accepts requests matching its bound host."
	}
	if origin := r.Header.Values("Origin"); len(origin) > 0 {
		scheme, rest, sep := strings.Cut(strings.TrimSpace(origin[0]), "://")
		originHost, originPort, originOK := authority(rest)
		if wildcard || !sep || !strings.EqualFold(scheme, "http") || !originOK || originHost != host || originPort != port {
			return "Relay does not accept browser cross-origin requests."
		}
	}
	trusted := map[string]bool{"none": true, "same-origin": !wildcard}
	if site := r.Header.Values("Sec-Fetch-Site"); len(site) > 0 && !trusted[strings.ToLower(strings.TrimSpace(site[0]))] {
		return "Relay does not accept browser cross-origin requests."
	}
	return ""
}

// keyOf extracts the bearer or x-api-key token from r.
func keyOf(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return strings.TrimSpace(r.Header.Get("x-api-key"))
}

// handler constructs the HTTP mux for a profile's relay listener.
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
	// Each request gets its own dialect value, since a dialect may keep what read learned about the request for the reply.
	dialects := map[string]func() dialect{
		"chat":      func() dialect { return &chat{} },
		"responses": func() dialect { return &responses{} },
		"messages":  func() dialect { return messages{} },
	}
	for name, path := range map[string]string{"chat": "/v1/chat/completions", "responses": "/v1/responses", "messages": "/v1/messages"} {
		fresh := dialects[name]
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, request *http.Request) { r.serve(w, request, profile, name, fresh()) })
	}
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, request *http.Request) { r.listModels(w, request, profile) })
	mux.HandleFunc("/", func(w http.ResponseWriter, request *http.Request) {
		(&chat{}).fail(w, &failure{Status: http.StatusNotFound, Kind: "not_found", Message: "Unsupported route " + request.Method + " " +
			request.URL.Path + ". Supported routes: POST /v1/chat/completions, POST /v1/responses, POST /v1/messages, GET /v1/models."})
	})
	return http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if refusal := browserRefusal(request, host); refusal != "" {
			(&chat{}).fail(w, &failure{Status: http.StatusForbidden, Kind: "permission", Message: refusal})
			return
		}
		mux.ServeHTTP(w, request)
	})
}

// admit authenticates the request key and enforces the client's rate limit.
func (r *Relay) admit(w http.ResponseWriter, request *http.Request, cfg *config.Config, d dialect) (Client, bool) {
	client, ok := r.holder(cfg, keyOf(request))
	if !ok {
		d.fail(w, &failure{Status: http.StatusUnauthorized, Kind: "authentication",
			Message: "Missing or invalid relay client key. Use a key made with /relay add."})
		return Client{}, false
	}
	if wait, ok := r.allow(cfg, client); !ok {
		seconds := strconv.Itoa(max(1, int(wait.Round(time.Second).Seconds())))
		d.fail(w, &failure{Status: http.StatusTooManyRequests, Kind: "rate_limit", Headers: map[string]string{"Retry-After": seconds},
			Message: fmt.Sprintf("Rate limit exceeded for %s (%d requests/min). Retry in %s seconds.", client.Name, client.Limit,
				seconds)})
		return Client{}, false
	}
	return client, true
}

// serve authenticates, parses, routes, and executes a single relay request.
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
		message := "Failed to read request body."
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			message = "Request body exceeds the " + strs.Size(bodyLimit) + " limit."
		}
		d.fail(w, &failure{Status: http.StatusBadRequest, Kind: "invalid_request", Message: message})
		return
	}
	asked, model, stream, err := d.read(body)
	if err != nil {
		d.fail(w, failed(err, ""))
		r.count(cfg, client.Name, nil, 0, true)
		r.told(Served{Profile: profile, Dialect: name, Outcome: "denied"})
		return
	}
	route, made, shown, err := r.resolve(request.Context(), cfg, client, model)
	if err != nil {
		d.fail(w, failed(err, route.Provider))
		r.count(cfg, client.Name, nil, 0, true)
		r.told(Served{Profile: profile, Dialect: name, Outcome: "denied"})
		return
	}
	asked.Model, asked.Config, asked.Source = route.Model, cfg, source
	ctx := request.Context()
	var response *provider.Response
	if stream {
		out := d.stream(w, shown)
		// No keepalive comment may be written once the handler returned.
		defer out.stop()
		response, err = made.Stream(ctx, asked, out.event)
		if err != nil {
			if !out.started() {
				d.fail(w, failed(err, route.Provider))
			} else {
				out.fail(failed(err, route.Provider))
			}
		} else {
			out.end(response)
		}
	} else {
		response, err = made.Stream(ctx, asked, func(provider.StreamEvent) error { return nil })
		if err != nil {
			d.fail(w, failed(err, route.Provider))
		} else {
			copyLimitHeaders(w.Header(), response.Header)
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
		r.log(cfg, fmt.Sprintf("Request from %s for %s on %s failed: %s", client.Name, route.Model, route.Provider, strs.Line(err.Error())))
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

// failed converts a provider or transport error into a dialect failure.
func failed(err error, providerName string) *failure {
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
		who := cmp.Or(strings.TrimSpace(refused.Provider), strings.TrimSpace(providerName), "the provider")
		f.Message = "Provider authentication failed for " + who + ": " + f.Message + " Sign in to it again in icebath with /providers."
	}
	if refused.RetryAfter > 0 {
		f.Headers = map[string]string{"Retry-After": strconv.Itoa(max(1, int(refused.RetryAfter.Round(time.Second).Seconds())))}
	}
	return f
}

// offered returns the profile providers allowed by both global relay settings and client restrictions.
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

// resolve selects the provider route and transport client for the requested model.
func (r *Relay) resolve(ctx context.Context, cfg *config.Config, client Client, asked string) (provider.Route, provider.Client, string, error) {
	offered := r.offered(cfg, client)
	if len(offered) == 0 {
		return provider.Route{}, nil, "", &failure{Status: http.StatusForbidden, Kind: "permission",
			Message: "No providers are available to " + client.Name + ". Check Available providers in Relay settings and the client's " +
				"provider list."}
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
			Message: "No model specified and " + chosen.Label() + " has no default model. Specify a model such as " + chosen.ID +
				"/<model>."}
	}
	route, err := r.credentials.Route(ctx, chosen, model, nil)
	if err != nil {
		return provider.Route{}, nil, "", &failure{Status: http.StatusBadGateway, Kind: "api_error",
			Message: chosen.Label() + " is unreachable: " + strs.Full(err.Error())}
	}
	if route.Mode == provider.ModeACP {
		return provider.Route{}, nil, "", &failure{Status: http.StatusBadRequest, Kind: "invalid_request",
			Message: chosen.Label() + " is an agent provider and cannot be served through the relay."}
	}
	made, err := r.transports.Client(route)
	if err != nil {
		return provider.Route{}, nil, "", &failure{Status: http.StatusBadGateway, Kind: "api_error", Message: strs.Full(err.Error())}
	}
	return route, made, chosen.ID + "/" + model, nil
}

// Offered describes a model exposed by the relay.
type Offered struct {
	ID, Provider, Title string
	Name                string
	Released            time.Time
}

// Models lists all models available to client across offered providers.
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

// listModels handles GET /v1/models in OpenAI or Anthropic format depending on anthropic-version.
func (r *Relay) listModels(w http.ResponseWriter, request *http.Request, profile string) {
	cfg := r.config.In(profile)
	var d dialect = &chat{}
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

// write marshals value as JSON with the given HTTP status.
func write(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		status, body = http.StatusInternalServerError, []byte(`{"error":{"message":"Failed to serialize response."}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(body)
}

// headed applies any custom headers from failure f to w.
func headed(w http.ResponseWriter, f *failure) {
	for _, name := range slices.Sorted(maps.Keys(f.Headers)) {
		w.Header().Set(name, f.Headers[name])
	}
}
