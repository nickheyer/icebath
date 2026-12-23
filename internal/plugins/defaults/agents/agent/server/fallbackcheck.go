package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Limits of the live check of one fallback model. The answer gets room for a reasoning model's first thinking tokens.
const (
	fallbackProbeTokens = 512
	fallbackProbeLimit  = 30 * time.Second
	fallbackProbePrompt = "Reply with exactly: OK"
	// fallbackErrorChars caps the provider failure text kept in a verdict.
	fallbackErrorChars = 300
)

// Error classes of a fallback verdict that are not a provider failure.
const (
	fallbackConfig   = "config"
	fallbackAuth     = "auth"
	fallbackMismatch = "model_mismatch"
	fallbackNoAnswer = "live_response"
)

var (
	// publisherPath matches a resource path that names a model by its publisher, which a provider may report instead of the model's
	// own name: "[projects/<p>/locations/<l>/]publishers/<publisher>/models/<model>" stands for "<publisher>/<model>".
	publisherPath = lazyRegexp(`^(?:projects/[^/]+/locations/[^/]+/)?publishers/([^/]+)/models/`)
	// snapshotSuffix matches what a provider adds when it answers with a dated snapshot of a requested alias, or its latest pointer.
	snapshotSuffix = `(?:-\d{4}-?\d{2}-?\d{2}|-\d{4}|-latest)?`
)

// fallbackFlights holds the live fallback checks running now, keyed by profile and chain, so a caller asking while one runs shares its
// verdicts instead of paying for a second request to every fallback model.
type fallbackFlights struct {
	mu      sync.Mutex
	running map[string]*fallbackFlight
}

// fallbackFlight is one live check in progress: done closes once out holds its verdicts, or nil when it failed.
type fallbackFlight struct {
	done chan struct{}
	out  *agentv1.CheckFallbacksResponse
}

// CheckFallbacks checks every fallback model of cfg's profile in chain order: whether its entry resolves to a route and has a
// credential, and with live, whether one short request to each ready entry gets a usable answer from the model it names. Live
// requests run in parallel, one request each with no retry. A live check of a chain whose live check already runs waits for that one
// and returns its verdicts, so repeated asking never multiplies the paid requests. The shared check runs under the agent's context:
// the caller that started it going away does not cut it short for the others.
func (a *Agent) CheckFallbacks(ctx context.Context, cfg *config.Config, live bool) *agentv1.CheckFallbacksResponse {
	if !live {
		return a.checkFallbacks(ctx, cfg, false)
	}
	key := cfg.Profile() + "\x00" + strings.Join(cfg.GetStringSlice(agentconfig.Fallbacks), "\x00")
	flights := &a.fallbackFlights
	flights.mu.Lock()
	flight := flights.running[key]
	if flight == nil {
		flight = &fallbackFlight{done: make(chan struct{})}
		if flights.running == nil {
			flights.running = map[string]*fallbackFlight{}
		}
		flights.running[key] = flight
		flights.mu.Unlock()
		defer func() {
			flights.mu.Lock()
			delete(flights.running, key)
			flights.mu.Unlock()
			close(flight.done)
		}()
		flight.out = a.checkFallbacks(a.ctx, cfg, true)
		return proto.CloneOf(flight.out)
	}
	flights.mu.Unlock()
	select {
	case <-flight.done:
		if flight.out != nil {
			return proto.CloneOf(flight.out)
		}
	case <-ctx.Done():
	}
	return a.checkFallbacks(ctx, cfg, false)
}

// checkFallbacks runs one check of cfg's fallback chain (CheckFallbacks).
func (a *Agent) checkFallbacks(ctx context.Context, cfg *config.Config, live bool) *agentv1.CheckFallbacksResponse {
	out := &agentv1.CheckFallbacksResponse{Profile: cfg.Profile(), Live: live, Checked: timestamppb.Now(), Ready: true}
	resolver := a.resolver()
	routes := map[*agentv1.FallbackCheck]provider.Route{}
	for i, raw := range cfg.GetStringSlice(agentconfig.Fallbacks) {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		id, model := resolver.Split(cfg, entry)
		head, tail, colon := strings.Cut(entry, ":")
		if !colon || strings.TrimSpace(head) == "" || strings.TrimSpace(tail) == "" {
			// The chain skips it, so it is named beside the results rather than counted in them. Its value is never repeated.
			out.Dropped = append(out.Dropped, fmt.Sprintf("Entry %d is not written as <provider id>:<model>, so the chain skips it.", i+1))
			continue
		}
		check := &agentv1.FallbackCheck{Entry: entry, Provider: cmp.Or(id, strings.TrimSpace(head)), Model: cmp.Or(model, strings.TrimSpace(tail))}
		out.Results = append(out.Results, check)
		if id == "" {
			check.ErrorClass = fallbackConfig
			check.Error = fmt.Sprintf("Profile %s has no provider %s. Add it in /providers, or remove the entry.", cfg.Profile(), check.Provider)
			continue
		}
		instance, route, err := resolver.At(cfg, providertarget.Target{Provider: id, Model: model}, resolver.Request(a.ctx))
		var disabled *provider.Disabled
		switch {
		case err != nil && (instance.ID == "" || errors.As(err, &disabled)):
			check.ErrorClass, check.Error = fallbackConfig, fallbackSaid(cfg, err.Error(), route)
			continue
		case err != nil:
			// The provider exists, so a route that does not resolve lacks a usable credential.
			check.Configured = true
			check.ErrorClass, check.Error = fallbackAuth, fallbackSaid(cfg, err.Error(), route)
			continue
		}
		check.Configured, check.AuthReady = true, true
		check.Provider, check.Model = cmp.Or(route.Provider, check.Provider), cmp.Or(route.Model, check.Model)
		check.BaseUrl, check.Mode = shownAddress(route.BaseURL), string(route.Mode)
		check.AuthSource = strings.TrimSpace(string(route.Auth) + " " + route.Account)
		routes[check] = route
	}
	if live {
		var group sync.WaitGroup
		for check, route := range routes {
			group.Go(func() {
				// A panic while checking one model fails that entry alone (crash.go).
				if _, err := caught(cfg.Profile(), "", "checking a fallback model", func() (struct{}, error) {
					a.probeFallback(ctx, cfg, route, check)
					return struct{}{}, nil
				}); err != nil {
					check.Answered = new(false)
					check.ErrorClass, check.Error = "live_unknown", err.Error()
				}
			})
		}
		group.Wait()
	}
	for _, check := range out.Results {
		check.Ready = check.GetConfigured() && check.GetAuthReady() && (check.Answered == nil || check.GetAnswered())
		switch {
		case check.Ready && check.Answered != nil:
			check.Status = "ready"
		case check.Ready:
			check.Status = "ready (static)"
		default:
			check.Status = check.GetErrorClass()
		}
		out.Ready = out.Ready && check.Ready
	}
	return out
}

// probeFallback sends one short request to route and records the verdict on check: a provider failure, an answer with nothing in
// it, an answer from another model than the one asked for, or ready.
func (a *Agent) probeFallback(ctx context.Context, cfg *config.Config, route provider.Route, check *agentv1.FallbackCheck) {
	// One probe is one request: the stream retries are off.
	settings := cfg.With(&config.Layer{Values: map[string]any{transportconfig.StreamRetries: 0}})
	client, err := a.transports.Client(route)
	if err != nil {
		check.Answered = new(false)
		check.ErrorClass, check.Error = fallbackAuth, fallbackSaid(cfg, err.Error(), route)
		return
	}
	limit := cfg.GetDuration(transportconfig.APITimeout)
	if limit <= 0 {
		limit = fallbackProbeLimit
	}
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	request := &provider.Request{Model: route.Model, MaxTokens: fallbackProbeTokens, Config: settings, Source: "doctor",
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: fallbackProbePrompt}}}
	began := time.Now()
	response, err := client.Stream(bounded, request, nil)
	check.LatencyMs = new(time.Since(began).Milliseconds())
	if err != nil {
		reason := "unknown"
		if failure, ok := errors.AsType[*provider.APIError](err); ok && failure.Reason != "" {
			reason = string(failure.Reason)
		} else if bounded.Err() != nil {
			reason = string(provider.ReasonTimeout)
		}
		check.Answered = new(false)
		check.ErrorClass, check.Error = "live_"+reason, fallbackSaid(cfg, err.Error(), route)
		return
	}
	// A local server reports a placeholder or a weights path as its model, which proves nothing about which model ran.
	returned := ""
	if !route.Local && response != nil {
		returned = strings.TrimSpace(response.Model)
	}
	check.ModelReturned = fallbackSaid(cfg, returned, route)
	var message *sessionsv1.Message
	finish, sealed := "", false
	if response != nil {
		message, finish, sealed = response.Message, response.FinishReason, response.Sealed
	}
	switch {
	case message == nil || strings.EqualFold(finish, "error") ||
		strings.TrimSpace(message.GetText()) == "" && strings.TrimSpace(message.GetReasoning()) == "" && !sealed:
		check.Answered = new(false)
		check.ErrorClass, check.Error = fallbackNoAnswer, "The provider answered without a usable completion."
	case !answeredBy(route.Model, returned) && !answeredBy(a.facts(ctx, settings, route).Canonical, returned):
		check.Answered = new(false)
		check.ErrorClass = fallbackMismatch
		check.Error = fallbackSaid(cfg, fmt.Sprintf("%s was requested, but %s answered.", route.Model, returned), route)
	default:
		check.Answered = new(true)
	}
}

// answeredBy reports whether returned, the model a provider reported as the one that answered, is requested or a dated snapshot of
// it. A namespace counts only when both carry one, since a router may drop it. A tag the provider reports must equal the requested
// tag, though a router may drop it. An empty report matches, as some providers leave it out. An empty request matches nothing.
func answeredBy(requested, returned string) bool {
	if returned == "" {
		return true
	}
	if requested = canonicalModel(requested); requested == "" {
		return false
	}
	want, wantTag, _ := strings.Cut(requested, ":")
	got, gotTag, _ := strings.Cut(canonicalModel(returned), ":")
	if gotTag != "" && gotTag != wantTag {
		return false
	}
	if !strings.Contains(want, "/") || !strings.Contains(got, "/") {
		want, got = want[strings.LastIndex(want, "/")+1:], got[strings.LastIndex(got, "/")+1:]
	}
	matched, err := regexp.MatchString("^"+regexp.QuoteMeta(want)+snapshotSuffix+"$", got)
	return err == nil && matched
}

// canonicalModel lowercases a model ID and turns a publisher resource path into "<publisher>/<model>".
func canonicalModel(id string) string {
	return publisherPath().ReplaceAllString(strings.ToLower(strings.TrimSpace(id)), "$1/")
}

// shownAddress returns a request address without credentials, query or fragment, so it can be shown and logged.
func shownAddress(address string) string {
	parsed, err := url.Parse(strings.TrimSpace(address))
	if err != nil || parsed.Host == "" {
		return redact.Shapes(address, redact.Mode{Force: true})
	}
	parsed.User, parsed.RawQuery, parsed.Fragment = nil, "", ""
	return parsed.String()
}

// fallbackSaid masks text for a fallback verdict: the route's own key first, since a key without a known shape escapes pattern
// masking, then every secret the profile holds and every secret shape, cut to fallbackErrorChars.
func fallbackSaid(cfg *config.Config, text string, route provider.Route) string {
	if key := strings.TrimSpace(route.APIKey); len(key) >= 8 {
		text = strings.ReplaceAll(text, key, "***")
	}
	return strs.Head(masked(cfg, text), fallbackErrorChars)
}

// FallbackReport checks the fallback models the session would switch to and describes each verdict in chain order (/fallbacks). It
// only reads the session, so a session nobody runs here is read as stored (readRun).
func (a *Agent) FallbackReport(ctx context.Context, id string, live bool) (string, error) {
	r, err := a.readRun(ctx, id)
	if err != nil {
		return "", err
	}
	if a.transports == nil {
		return "", errors.New("Fallback models cannot be checked because no model transports are loaded.")
	}
	// A live check sends a paid request to every fallback model with the profile's credentials, so in a chat only its admins may ask.
	if live && chatMember(ctx) {
		return "", errors.New("Only command admins can check the fallback models live here, because each check sends a paid request to " +
			"every fallback model. Run /fallbacks without --live to check how they are set up.")
	}
	checked := a.CheckFallbacks(ctx, a.ownSettings(r), live)
	if len(checked.GetResults()) == 0 && len(checked.GetDropped()) == 0 {
		return "No fallback models are set. Add one in the agent settings under fallback models.", nil
	}
	var lines []string
	for i, check := range checked.GetResults() {
		line := fmt.Sprintf("%d. %s: %s", i+1, check.GetEntry(), check.GetStatus())
		switch {
		case !check.GetReady():
			line += ". " + check.GetError()
		case check.LatencyMs != nil:
			line += ", answered in " + strs.Span(time.Duration(check.GetLatencyMs())*time.Millisecond)
		}
		lines = append(lines, line)
	}
	if dropped := checked.GetDropped(); len(dropped) > 0 {
		lines = append(lines, "", strs.Count(len(dropped), "entry")+" ignored:")
		lines = append(lines, dropped...)
	}
	switch {
	case !checked.GetReady():
		lines = append(lines, "", "Some fallback models are not ready. Fix them in /providers or the fallback models setting.")
	case !live:
		lines = append(lines, "", "Every fallback model is set up. Run /fallbacks --live to check that each one answers.")
	}
	return strings.Join(lines, "\n"), nil
}

// CheckFallbacks is the RPC form of Agent.CheckFallbacks for a profile the caller may reach. A request sent again with the same request
// ID gets the verdicts of the first, so a live check pays for its requests once.
func (s *service) CheckFallbacks(ctx context.Context, request *agentv1.CheckFallbacksRequest) (*agentv1.CheckFallbacksResponse, error) {
	return once(ctx, s.agent, &s.keyed.checkFallbacks, request.GetProfile(), request.GetRequestId(), nil,
		func(ctx context.Context) (*agentv1.CheckFallbacksResponse, error) {
			settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
			if err != nil {
				return nil, err
			}
			if s.agent.transports == nil {
				return nil, connect.NewError(connect.CodeUnavailable, "Fallback models cannot be checked because no model transports are loaded.")
			}
			return s.agent.CheckFallbacks(ctx, settings, request.GetLive()), nil
		})
}
