package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentusage "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/usage"
	"github.com/lotekrelay/icebath/v2/internal/promptcache"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/insights"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// spent tracks in-process model call usage and latency for /status.
type spent struct {
	provider.Usage
	calls int
	// Prompt token count of the most recent call.
	prompt int64
	// Recent call latencies and output token counts, newest last.
	latency []time.Duration
	output  []int64
	// Latest reported provider rate limits, if any.
	limits *provider.RateLimits
	// Count of OpenRouter response cache hits.
	cacheHits int
}

// Number of recent calls averaged for /status latency.
const latencies = 10

// countUsage records token usage and cost for a session or helper model call.
func (a *Agent) countUsage(r *run, route provider.Route, task string, usage *provider.Usage, took time.Duration) {
	a.count(r, route, task, usage, took, nil)
}

// countReply records token usage, cost, response ID/upstream, and cache write tier from a model response.
func (a *Agent) countReply(r *run, route provider.Route, task string, response *provider.Response, took time.Duration) {
	a.count(r, route, task, response.Usage, took, response)
}

// count logs and persists model call token usage and estimated cost.
func (a *Agent) count(r *run, route provider.Route, task string, usage *provider.Usage, took time.Duration, response *provider.Response) {
	calls := int64(1)
	// Voice-mode turn calls are attributed to that task while still counting toward session totals.
	tag := task
	if tag == "" {
		tag = r.routeTask()
	}
	reported := usage != nil
	if !reported {
		usage = &provider.Usage{}
	}
	// 1-based main session call sequence number for logging, or 0 for helper calls.
	number := 0
	// Prompt cache event and divergence reason captured by cacheReply for main calls.
	var event *promptcache.Event
	diverged := ""
	if task == "" {
		r.mu.Lock()
		event, diverged = r.clock, r.diverged
		r.clock, r.diverged = nil, ""
		r.spent.Usage = r.spent.Add(*usage)
		r.spent.calls++
		number = r.spent.calls
		if prompt := usage.Prompt(); prompt > 0 {
			r.spent.prompt = prompt
		}
		// Record the latency and throughput averages only when the provider reported usage.
		if reported {
			r.spent.latency = append(r.spent.latency, took)
			r.spent.output = append(r.spent.output, usage.Output)
			if len(r.spent.latency) > latencies {
				r.spent.latency = r.spent.latency[len(r.spent.latency)-latencies:]
			}
			if len(r.spent.output) > latencies {
				r.spent.output = r.spent.output[len(r.spent.output)-latencies:]
			}
		}
		r.mu.Unlock()
	}
	line := callLine(route, cmp.Or(tag, "main"), number, usage, reported, took, response)
	if diverged != "" {
		line += " diverged=" + diverged
	}
	log.Info().Str("session", r.sessionID()).Msg(line)
	// Skip persisting helper calls that reported zero tokens.
	if task != "" && *usage == (provider.Usage{}) {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	row := &sessionsv1.Usage{Input: usage.Input, Output: usage.Output, CacheRead: usage.CacheRead, CacheWrite: usage.CacheWrite, Reasoning: usage.Reasoning,
		ApiCalls: calls, Tier: tierServed(usage.Tier)}
	if *usage != (provider.Usage{}) {
		settings := a.settings(r)
		priced := *usage
		// Apply the requested/declared cache write tier when the provider does not split cache writes by TTL.
		switch {
		case response != nil && response.Sent != nil && usage.CacheWrite > 0:
			priced = priced.WithWriteTier(promptcache.RequestTier(response.Sent, a.transports.Ceiling(settings, route), usage.CacheWrite))
		case usage.CacheWrite > 0:
			priced = priced.WithWriteTier(promptcache.DeclaredTier(event))
		}
		cost := a.models.Host().Cost(a.ctx, settings, route, priced)
		row.EstimatedCost, row.CostStatus, row.CostSource, row.PricingVersion = cost.Amount(), cost.Status, cost.Source, cost.Version
	} else {
		row.CostStatus, row.CostSource = "unknown", "none"
	}
	tokens := sessions.TokenCounts{Input: usage.Input, Output: usage.Output, CacheRead: usage.CacheRead, CacheWrite: usage.CacheWrite,
		Reasoning: usage.Reasoning}
	ctx := context.WithoutCancel(a.ctx)
	if task != "" {
		// Track helper calls separately from main session totals.
		err = store.AuxiliaryUsage(ctx, r.sessionID(), task, sessions.AuxiliaryCall{Model: route.Model, Provider: route.Provider,
			BaseURL: route.Shown(), Tokens: tokens, Calls: calls, Estimated: row.GetEstimatedCost(), CostStatus: row.GetCostStatus(),
			CostSource: row.GetCostSource(), Profile: r.profileName()})
	} else {
		r.charge(row)
		billed := &sessions.BillingRoute{Model: route.Model, HasModel: route.Model != "", Provider: route.Provider, BaseURL: route.Shown()}
		if row.GetCostStatus() == insights.Included {
			billed.Mode = includedMode
		}
		r.mu.Lock()
		surface := r.surface
		r.mu.Unlock()
		delta := sessions.UsageDelta{Tokens: tokens, Calls: calls, Estimated: row.GetEstimatedCost(), CostStatus: row.GetCostStatus(),
			CostSource: row.GetCostSource(), PricingVersion: row.GetPricingVersion(), Route: billed, Source: surface,
			Profile: r.profileName(), Task: tag, Clock: event.JSON()}
		if !a.recordUsage(ctx, store, r, delta) {
			// Enqueue usage directly to the store writer when not using a receipt stream so replies do not wait on DB writes.
			err = store.QueueUsage(ctx, r.sessionID(), delta)
		}
	}
	if err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Token persistence failed")
	}
}

// callLine formats a summary log line for one model call.
func callLine(route provider.Route, task string, number int, usage *provider.Usage, reported bool, took time.Duration,
	response *provider.Response) string {
	var line strings.Builder
	line.WriteString("API call")
	if number > 0 {
		fmt.Fprintf(&line, " #%d", number)
	}
	fmt.Fprintf(&line, ": model=%s provider=%s task=%s", route.Model, cmp.Or(route.Provider, "unknown"), task)
	if reported {
		fmt.Fprintf(&line, " in=%d out=%d total=%d", usage.Prompt(), usage.Output, usage.Prompt()+usage.Output)
	} else {
		line.WriteString(" in=? out=? total=?")
	}
	if took > 0 {
		fmt.Fprintf(&line, " latency=%.1fs", took.Seconds())
	}
	switch prompt := usage.Prompt(); {
	case !reported:
		line.WriteString(" usage=unavailable")
	case usage.CacheRead != 0 && prompt != 0:
		fmt.Fprintf(&line, " cache=%d/%d (%.0f%%)", usage.CacheRead, prompt, 100*float64(usage.CacheRead)/float64(prompt))
	}
	if reported && usage.CacheWrite != 0 {
		fmt.Fprintf(&line, " write=%d", usage.CacheWrite)
	}
	if response != nil && response.ID != "" {
		fmt.Fprintf(&line, " id=%s", response.ID)
	}
	if response != nil && response.Upstream != "" {
		fmt.Fprintf(&line, " upstream=%s", response.Upstream)
	}
	return line.String()
}

// confirmWindow persists a stepped-down context window size once a request succeeds under it on the same route.
func (a *Agent) confirmWindow(r *run, route provider.Route) {
	r.mu.Lock()
	window := r.cx.probed
	if r.cx.boundOn != routeKey(route) {
		window = 0
	}
	r.mu.Unlock()
	host := a.models.Host()
	if window <= 0 || host == nil || route.Model == "" {
		return
	}
	settings := a.settings(r)
	if known := a.window(a.ctx, settings, route); known <= 0 || window < known {
		host.LearnWindow(settings, route, window)
	}
	r.mu.Lock()
	if r.cx.probed == window {
		r.cx.probed = 0
	}
	r.mu.Unlock()
}

// recordUsage records main-turn usage via the active receipt stream when present and valid, returning false if the store should fall back to QueueUsage.
func (a *Agent) recordUsage(ctx context.Context, store sessions.Store, r *run, delta sessions.UsageDelta) bool {
	stream := r.writesThrough()
	texts := []string{delta.CostStatus, delta.CostSource, delta.PricingVersion, delta.Route.Model, delta.Route.Provider, delta.Route.BaseURL,
		delta.Route.Mode, delta.Task, delta.Source, delta.Clock}
	if stream == nil || delta.Validate() != nil || delta.Estimated > workers.UsageCostMax ||
		slices.ContainsFunc(texts, func(text string) bool { return len(text) > workers.UsageTextMax }) {
		return false
	}
	text := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	usage := workers.Usage{Input: &delta.Tokens.Input, Output: &delta.Tokens.Output, CacheRead: &delta.Tokens.CacheRead,
		CacheWrite: &delta.Tokens.CacheWrite, Reasoning: &delta.Tokens.Reasoning, Calls: &delta.Calls, Estimated: &delta.Estimated,
		CostStatus: text(delta.CostStatus), CostSource: text(delta.CostSource), Pricing: text(delta.PricingVersion),
		Provider: text(delta.Route.Provider), BaseURL: text(delta.Route.BaseURL), Mode: text(delta.Route.Mode), Task: text(delta.Task),
		Source: text(delta.Source), Clock: text(delta.Clock)}
	if delta.Route.HasModel {
		usage.Model = &delta.Route.Model
	}
	if _, _, err := receipted(ctx, store, stream, func() (struct{}, error) {
		return struct{}{}, workers.RecordUsage(ctx, stream, usage)
	}); err != nil {
		// Fall back to direct QueueUsage if the turn finished, pending writes blocked the stream, or the store permanently refused the write.
		if _, stopped := errors.AsType[*workers.Stopped](err); stopped || errors.Is(err, workers.ErrPendingReceipt) ||
			errors.Is(err, fault.ErrRefusal) && !errors.Is(err, fault.ErrStaleEpoch) {
			return false
		}
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Token persistence failed")
	}
	return true
}

// Billing mode for subscription-covered calls.
const includedMode = "subscription_included"

// pace returns the average call latency in seconds and output throughput in tokens/sec across recent calls.
func (s spent) pace() (latency, rate float64) {
	n := min(len(s.latency), len(s.output))
	var took time.Duration
	var wrote int64
	for i := range n {
		took += s.latency[len(s.latency)-n+i]
		wrote += s.output[len(s.output)-n+i]
	}
	if n == 0 || took <= 0 {
		return 0, 0
	}
	return took.Seconds() / float64(n), float64(wrote) / took.Seconds()
}

// cacheHit returns the rounded cache-read percentage across main model prompt tokens.
func cacheHit(session *sessionsv1.Session) int32 {
	usage, _, _ := agentusage.Split(session.GetUsage(), session.GetHelpers())
	prompt := usage.GetInput() + usage.GetCacheRead() + usage.GetCacheWrite()
	if usage.GetCacheRead() <= 0 || prompt <= 0 {
		return 0
	}
	return int32(math.RoundToEven(float64(usage.GetCacheRead()) / float64(prompt) * 100))
}

// capture extracts rate limits and cache hit headers from an initial main-model HTTP response.
func (a *Agent) capture(r *run, route provider.Route, header http.Header) {
	if len(header) == 0 {
		return
	}
	a.opened(r, route, provider.StreamEvent{Kind: provider.EventOpened, Header: header})
}

// billingReason describes a failover triggered by insufficient credit or plan quota.
const billingReason = "the account is out of credit or usage"

// billing wraps a credit or quota error with provider billing guidance and alternative model options.
func (a *Agent) billing(route provider.Route, err error) error {
	failure, _ := errors.AsType[*provider.APIError](err)
	link := a.providers.Billing(route)
	label, model := cmp.Or(link.Label, cmp.Or(route.Provider, "The provider")), cmp.Or(route.Model, "the model")
	elsewhere := "You can also switch to an API key or another provider with /model <model> --provider <name>."
	var lines []string
	switch {
	case route.Auth == provider.AuthOAuth && link.Plan != "" && (failure == nil || failure.StatusCode != 402):
		lines = []string{
			label + " reports your plan's usage for " + model + " may be used up, extra usage included, but this error does not prove it.",
			"If " + link.Plan + " still shows usage left, this is probably not about billing. With a subscription sign-in, the provider sends " +
				"this same message when its content filter refuses part of the request, often a phrase in the system prompt.",
			"If your usage is used up, wait for it to reset, or add extra usage at " + link.Plan + ".",
			elsewhere,
		}
	case route.Auth == provider.AuthOAuth && link.Plan != "":
		lines = []string{
			label + " reports your plan's usage for " + model + " is used up, extra usage included.",
			"Wait for it to reset, or add extra usage at " + link.Plan + ".",
			elsewhere,
		}
	default:
		lines = []string{label + " reports the account has run out of credit, or is not allowed to use " + model + ".",
			"Add credit or update billing with " + label + ", then send your message again."}
		if link.URL != "" {
			lines = append(lines, "Billing for "+label+": "+link.URL)
		}
		lines = append(lines, "Until then you can switch to another provider with /model <model> --provider <name>.")
	}
	return fmt.Errorf("%w\n\n%s", err, strings.Join(lines, "\n"))
}

// usageLines formats the session usage and context section for /status.
func (a *Agent) usageLines(r *run, session *sessionsv1.Session) string {
	r.mu.Lock()
	s := r.spent
	r.mu.Unlock()
	var out strings.Builder
	if total := session.GetUsage(); total != nil && total.GetApiCalls() > 0 {
		fmt.Fprintf(&out, "- **Tokens** %s in, %s out", strs.Thousands(total.GetInput()+total.GetCacheRead()+total.GetCacheWrite()), strs.Thousands(total.GetOutput()))
		if total.GetCacheRead() > 0 {
			fmt.Fprintf(&out, ", %s read from cache", strs.Thousands(total.GetCacheRead()))
		}
		if total.GetReasoning() > 0 {
			fmt.Fprintf(&out, ", %s reasoning", strs.Thousands(total.GetReasoning()))
		}
		fmt.Fprintf(&out, " over %s\n", strs.Count(int(total.GetApiCalls()), "model call"))
		if cost := costLabel(total); cost != "" {
			fmt.Fprintf(&out, "- **Cost** %s\n", cost)
		}
	}
	if s.prompt > 0 {
		line := fmt.Sprintf("- **Context** %s tokens at the last call", strs.Thousands(s.prompt))
		if _, route, err := a.currentBy(r, a.viewing(r)); err == nil {
			if window := int64(a.shownWindow(a.ctx, r, a.settings(r), route)); window > 0 {
				suffix := ""
				if marker := a.windowMarker(a.ctx, a.settings(r), route, int(window)); marker != "" {
					suffix = " (" + marker + ")"
				}
				line = fmt.Sprintf("- **Context** %s of %s tokens%s at the last call, %.0f%% full", strs.Thousands(s.prompt),
					strs.Thousands(window), suffix, 100*float64(s.prompt)/float64(window))
			}
		}
		out.WriteString(line + "\n")
	}
	if len(s.latency) > 0 {
		var sum time.Duration
		for _, took := range s.latency {
			sum += took
		}
		fmt.Fprintf(&out, "- **Model latency** %s on average over the last %s\n", strs.Span((sum / time.Duration(len(s.latency))).Round(100*time.Millisecond)),
			strs.Count(len(s.latency), "call"))
	}
	return out.String()
}

// shownWindow returns the effective context window a session reports (context engine window first, otherwise route window).
func (a *Agent) shownWindow(ctx context.Context, r *run, settings *config.Config, route provider.Route) int {
	if a.contexts != nil {
		if engine := a.contexts.Engine(r.sessionID()); engine != nil {
			if window := engine.Status().Window; window > 0 {
				return window
			}
		}
	}
	return a.window(ctx, settings, route)
}

// costLabel formats session cost as subscription-included or a rounded dollar figure, or empty if unknown.
func costLabel(total *sessionsv1.Usage) string {
	switch {
	case total.GetCostStatus() == "included" && total.GetEstimatedCost() == 0:
		return "Included in your plan"
	case total.GetEstimatedCost() > 0:
		prefix := ""
		if total.GetActualCost() == 0 {
			prefix = "about "
		}
		amount := total.GetEstimatedCost()
		if total.GetActualCost() > 0 {
			amount = total.GetActualCost()
		}
		if amount < 0.01 {
			return fmt.Sprintf("%s$%.4f", prefix, amount)
		}
		cents := int64(math.Round(amount * 100))
		return fmt.Sprintf("%s$%s.%02d", prefix, strs.Thousands(cents/100), cents%100)
	}
	return ""
}

// Usage handles `/usage [reset [--force]]`, reporting token/cost usage, context occupancy, rate limits, and account limits.
func (a *Agent) Usage(ctx context.Context, id, argument string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	words := strings.Fields(strings.ToLower(argument))
	if len(words) > 0 && words[0] != "reset" {
		return "", errors.New("Usage: /usage [reset [--force]]")
	}
	settings := a.settings(r)
	_, route, routeErr := a.step(ctx, r)
	if len(words) > 0 {
		spec, _ := a.providers.RouteSpec(route)
		if routeErr != nil || spec.ResetUsage == nil {
			return "", errors.New("The provider this session runs on has no banked usage resets. Switch to a subscription that has them with " +
				"/model first.")
		}
		return spec.ResetUsage(ctx, settings, route, slices.Contains(words[1:], "--force")), nil
	}
	var account []string
	if routeErr == nil {
		if reading := a.models.Host().Usage(ctx, settings, route); reading != nil {
			account = reading.Lines()
		}
	}
	store, err := a.store()
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return "", err
	}
	total, helped, _ := agentusage.Split(session.GetUsage(), session.GetHelpers())
	r.mu.Lock()
	last, limits := r.spent.prompt, r.spent.limits
	r.mu.Unlock()
	var lines []string
	if limited := limits.Lines(time.Now()); len(limited) > 0 {
		lines = append(append(lines, limited...), "")
	}
	if total.GetApiCalls() > 0 {
		lines = append(lines, "**Tokens used in this session**", "Model: `"+cmp.Or(route.Model, session.GetModel())+"`", "Input tokens: "+strs.Thousands(total.GetInput()))
		if total.GetCacheRead() > 0 {
			lines = append(lines, "Cache read tokens: "+strs.Thousands(total.GetCacheRead()))
		}
		if total.GetCacheWrite() > 0 {
			lines = append(lines, "Cache write tokens: "+strs.Thousands(total.GetCacheWrite()))
		}
		all := total.GetInput() + total.GetCacheRead() + total.GetCacheWrite() + total.GetOutput()
		lines = append(lines, "Output tokens: "+strs.Thousands(total.GetOutput()), "Total tokens: "+strs.Thousands(all), "Model calls: "+strs.Thousands(total.GetApiCalls()))
		if cost := costLabel(total); cost != "" {
			lines = append(lines, "Cost: "+cost)
		}
		if len(helped) > 0 {
			lines = append(lines, "", "**Helper models**")
			all := total.GetInput() + total.GetCacheRead() + total.GetCacheWrite() + total.GetOutput()
			calls := total.GetApiCalls()
			for _, name := range slices.Sorted(maps.Keys(helped)) {
				used := helped[name]
				title := name
				if task, ok := a.auxiliary.TaskOf(settings, name); ok && task.Title != "" {
					title = task.Title
				}
				tokens := used.GetInput() + used.GetCacheRead() + used.GetCacheWrite() + used.GetOutput()
				line := fmt.Sprintf("%s: %s, %s tokens", title, strs.Count(int(used.GetApiCalls()), "call"), strs.Thousands(tokens))
				if cost := costLabel(used); cost != "" {
					line += ", " + cost
				}
				lines = append(lines, line)
				all, calls = all+tokens, calls+used.GetApiCalls()
			}
			lines = append(lines, fmt.Sprintf("All together: %s tokens in %s", strs.Thousands(all), strs.Count(int(calls), "model call")))
		}
		if routeErr == nil && last > 0 {
			if window := int64(a.shownWindow(ctx, r, settings, route)); window > 0 {
				// Combine provider count with newly added messages, clamped to the context window.
				used, mark := last, ""
				if history, err := store.Messages(ctx, id, sessions.Model); err == nil && len(history) > 0 {
					occupied, estimated := a.occupancy(ctx, r, history)
					used = int64(occupied)
					if estimated {
						mark = "about "
					}
				}
				used = min(used, window)
				line := fmt.Sprintf("Context: %s%s of %s tokens, %.0f%% full", mark, strs.Thousands(used), strs.Thousands(window), 100*float64(used)/float64(window))
				switch a.windowMarker(ctx, settings, route, int(window)) {
				case models.MarkerPinned:
					line += ". The window is pinned by your settings"
				case models.MarkerFallback:
					line += ". The model's window is " + notPublished + ", so icebath assumes " + strs.Thousands(window) + " tokens"
				}
				lines = append(lines, line)
			}
		}
		if a.contexts != nil {
			if engine := a.contexts.Engine(r.sessionID()); engine != nil {
				if count := engine.Status().Compressions; count > 0 {
					lines = append(lines, "Summaries in this session: "+strs.Number(float64(count)))
				}
			}
		}
		if line := a.usageLine(r); line != "" {
			lines = append(lines, line)
		}
	}
	if len(account) > 0 {
		if len(lines) > 0 && lines[len(lines)-1] != "" {
			lines = append(lines, "")
		}
		lines = append(lines, account...)
	}
	if len(lines) == 0 {
		return "This session has not used any tokens yet. Send a message, then check again.", nil
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n"), nil
}

// ModelFact describes one attribute of a model for /model and agent status output.
type ModelFact struct {
	Label, Value string
}

// notPublished indicates an undisclosed model attribute.
const notPublished = "not published"

// ModelFacts returns model metadata (context window, max output, price, speed tiers, capabilities, and prompt caching) for provider name and model, or nil if unavailable.
func (a *Agent) ModelFacts(ctx context.Context, settings *config.Config, name, model string) []ModelFact {
	instance, ok := a.providers.Instance(settings, name)
	if !ok || strings.TrimSpace(model) == "" {
		return nil
	}
	route, err := a.looking().Route(instance, model)
	if err != nil {
		return nil
	}
	return a.modelFacts(ctx, settings, route)
}

// modelFacts formats the ModelFact entries for route.
func (a *Agent) modelFacts(ctx context.Context, settings *config.Config, route provider.Route) []ModelFact {
	host := a.models.Host()
	if host == nil || route.Model == "" {
		return nil
	}
	facts := host.Facts(ctx, settings, route)
	window := ModelFact{Label: "Context window", Value: notPublished}
	if planned := a.window(ctx, settings, route); facts.Window > 0 {
		window.Value = strs.Thousands(int64(planned)) + " tokens"
		if _, set := host.WindowSet(settings, route); set {
			window.Value += ", from your model limits in /providers"
		} else if host.Marker(models.Offline(ctx), settings, route) == models.MarkerPinned {
			window.Value += ", from your model overrides for every provider"
		}
	} else if planned > 0 {
		window.Value += ", so icebath assumes " + strs.Thousands(int64(planned)) + " tokens"
	}
	output := ModelFact{Label: "Max output", Value: notPublished}
	if facts.MaxOutput > 0 {
		output.Value = strs.Thousands(int64(facts.MaxOutput)) + " tokens"
	}
	price := ModelFact{Label: "Price", Value: notPublished}
	if spec, ok := a.providers.RouteSpec(route); ok && spec.Included {
		price.Value = "included in your plan"
	} else if shown, ok := host.ShownPrice(settings, route); ok {
		price.Value = priceText(shown)
	}
	tiers := ModelFact{Label: "Speed tiers", Value: notPublished}
	if listed := facts.Tiers(); len(listed) > 0 {
		words := make([]string, 0, len(listed))
		for _, tier := range listed {
			words = append(words, provider.SpeedTitle(provider.TierWord(tier)))
		}
		tiers.Value = strings.Join(words, ", ")
	}
	out := []ModelFact{window, output, price, tiers, {Label: "Can do", Value: models.Abilities(facts)}}
	switch {
	case facts.Caching == provider.Yes || facts.Caching == provider.Unknown && facts.Price != nil && (facts.Price.CacheRead != "" ||
		facts.Price.CacheWrite != ""):
		out = append(out, ModelFact{Label: "Prompt caching", Value: "On"})
	case facts.Caching == provider.No:
		out = append(out, ModelFact{Label: "Prompt caching", Value: "Off"})
	}
	return out
}

// priceText formats model pricing per million input/output tokens and per request.
func priceText(price provider.Price) string {
	if models.Free(&price) {
		return "free"
	}
	var parts []string
	for _, part := range []struct {
		value, unit string
		tokens      bool
	}{{price.Input, "per million tokens read", true}, {price.Output, "per million tokens written", true}, {price.Request, "per request", false}} {
		switch dollars := models.PerMillion(part.value); dollars {
		case "":
		case "free":
			if part.tokens {
				parts = append(parts, "$0 "+part.unit)
			}
		default:
			parts = append(parts, dollars+" "+part.unit)
		}
	}
	if len(parts) == 0 {
		return notPublished
	}
	return strings.Join(parts, ", ")
}

// modelInfo returns the lines shown after a model switch: the model's facts, one per line.
func (a *Agent) modelInfo(ctx context.Context, settings *config.Config, route provider.Route) string {
	var out strings.Builder
	for _, fact := range a.modelFacts(ctx, settings, route) {
		out.WriteString("\n" + fact.Label + ": " + fact.Value)
	}
	return out.String()
}

// RefreshModels reloads the models.dev registry and the active provider's catalog.
func (a *Agent) RefreshModels(ctx context.Context, id string) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	settings := a.settings(r)
	host := a.models.Host()
	if err := host.RefreshDev(settings); err != nil {
		log.Warn().Err(err).Msg("Failed to refresh models.dev registry")
	}
	if _, route, err := a.step(ctx, r); err == nil {
		host.Catalog(ctx, settings, route, true)
	}
	return nil
}
