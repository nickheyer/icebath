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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentusage "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/usage"
	"github.com/nickheyer/icebath/v2/internal/promptcache"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What one session's model calls took since it was opened here, for /status
type spent struct {
	provider.Usage
	calls int
	// Prompt of the newest call, the size of the context as the model last saw it
	prompt int64
	// Seconds the newest calls took, and the tokens each wrote, newest last
	latency []time.Duration
	output  []int64
	// Rate limits the newest answer that stated them gave, nil before one did
	limits *provider.RateLimits
	// Answers OpenRouter served from its response cache
	cacheHits int
}

// Calls whose time /status averages
const latencies = 10

// Records the tokens a call of the session took and what they cost, by the route it ran on and the task it ran for, none for the main
// model's own calls
func (a *Agent) countUsage(r *run, route provider.Route, task string, usage *provider.Usage, took time.Duration) {
	a.count(r, route, task, usage, took, nil)
}

// countReply records a model call that answered as countUsage does, from its response: the log line names the response by the provider's
// id and by who served it behind a router, and cache writes the request declared a lifetime of an hour or longer for are priced at it
func (a *Agent) countReply(r *run, route provider.Route, task string, response *provider.Response, took time.Duration) {
	a.count(r, route, task, response.Usage, took, response)
}

// count records the tokens of a call and what they cost, with its response, nil where the caller has only the usage
func (a *Agent) count(r *run, route provider.Route, task string, usage *provider.Usage, took time.Duration, response *provider.Response) {
	calls := int64(1)
	// A call of the session's own turn the voice mode model runs is kept under that task, while it counts as the session's
	tag := task
	if tag == "" {
		tag = r.routeTask()
	}
	reported := usage != nil
	if !reported {
		usage = &provider.Usage{}
	}
	// Calls of the session's own turns made here so far, this one included, which number it in the log. 0 for a helper's call
	number := 0
	// The prompt cache event the reply folded and where its request stopped extending the one answered before it, which cacheReply left
	// for a call of the session's own turn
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
		// The status bar's averages take only the calls whose tokens the provider reported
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
	// A helper call that reported no tokens leaves no row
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
		// A route that keeps the lifetime it was asked for and reports no split of the writes bills them at that lifetime: the one its request
		// asked, else the one the clock's event declares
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
		// A helper's calls stay off the session's own counters, in the usage row of their task alone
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
			// Without a receipt stream the session's store applies the call's usage on its own writer, so the reply never waits for the
			// database
			err = store.QueueUsage(ctx, r.sessionID(), delta)
		}
	}
	if err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Token persistence failed")
	}
}

// callLine is the log line of one model call: its number among the session's own calls when it is one, the route and task, the tokens it
// took or that its provider reported none, how long it took when that is known, what it read from and wrote to the cache, and the
// response's id at the provider and who served it behind a router where the response names them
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

// confirmWindow saves the context window the session stepped down to after the provider refused a larger one, once a reply came back on
// the route under it, so later sessions start within it. The run stops holding it apart then. A window not below the one the route's
// model is known for was not found on this route and is dropped unsaved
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

// recordUsage records the usage of a model call of the running turn as a write of the receipt stream the run writes through, so the usage
// of a turn that is over is refused with its other writes, and reports whether the stream took it. It reports false, with nothing sent,
// while the run writes through no stream and for a delta the stream would refuse, which the store's own writer then takes, and false for
// a write the stream never sent or the store refused. A write the stream sent and did not store is logged and reported as taken, because
// the stream may still store it when it sends the write again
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
		// A write the store refused never lands, such as that of a turn that is over, whose calls still cost what they cost. One refused
		// under an epoch this process no longer holds lands once the execution moved to the live one. One the stream never sent, because
		// an earlier write's failure stands or that write still held the stream, never lands either
		if _, stopped := errors.AsType[*workers.Stopped](err); stopped || errors.Is(err, workers.ErrPendingReceipt) ||
			errors.Is(err, fault.ErrRefusal) && !errors.Is(err, fault.ErrStaleEpoch) {
			return false
		}
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Token persistence failed")
	}
	return true
}

// Billing mode of the calls a subscription covers, as the usage of a session keeps it
const includedMode = "subscription_included"

// Seconds the newest calls of the session took on average, and the tokens a second they wrote over that time, as alpha's status bar
// reads them. Zeros before a call ran here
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

// Share in percent of the prompt tokens of the session's own model calls, as its record counts them, that the provider read from its cache,
// rounded half to even as alpha's; 0 while none was, as for no record
func cacheHit(session *sessionsv1.Session) int32 {
	usage, _, _ := agentusage.Split(session.GetUsage(), session.GetHelpers())
	prompt := usage.GetInput() + usage.GetCacheRead() + usage.GetCacheWrite()
	if usage.GetCacheRead() <= 0 || prompt <= 0 {
		return 0
	}
	return int32(math.RoundToEven(float64(usage.GetCacheRead()) / float64(prompt) * 100))
}

// Keeps the rate limits an answer of the main model states, and counts cached responses when the provider declares CacheHeader
func (a *Agent) capture(r *run, route provider.Route, header http.Header) {
	if len(header) == 0 {
		return
	}
	a.opened(r, route, provider.StreamEvent{Kind: provider.EventOpened, Header: header})
}

// Why a session falls back when its provider wants paying
const billingReason = "the account is out of credit or usage"

// Failure of a route whose provider wants paying, saying where its account adds credit. For a subscription signed in with OAuth, where its
// usage is seen, hedged when only the error's words said so, as a content filter's refusal can read the same
func (a *Agent) billing(route provider.Route, err error) error {
	failure, _ := errors.AsType[*provider.APIError](err)
	link := a.providers.Billing(route)
	label, model := cmp.Or(link.Label, cmp.Or(route.Provider, "The provider")), cmp.Or(route.Model, "the model")
	elsewhere := "You can also switch to an API key or another provider with /model <model> --provider <name>."
	var lines []string
	switch {
	case route.Auth == provider.AuthOAuth && link.Plan != "" && (failure == nil || failure.StatusCode != 402):
		lines = []string{
			label + " says your plan's usage for " + model + " may be used up, extra usage included, but this error does not prove it.",
			"If " + link.Plan + " still shows usage left, this is probably not about billing. With a subscription sign-in, the provider sends " +
				"this same message when its content filter refuses part of the request, often a phrase in the system prompt.",
			"If your usage is used up, wait for it to reset, or add extra usage at " + link.Plan + ".",
			elsewhere,
		}
	case route.Auth == provider.AuthOAuth && link.Plan != "":
		lines = []string{
			label + " says your plan's usage for " + model + " is used up, extra usage included.",
			"Wait for it to reset, or add extra usage at " + link.Plan + ".",
			elsewhere,
		}
	default:
		lines = []string{label + " says the account has run out of credit, or is not allowed to use " + model + ".",
			"Add credit or update billing with " + label + ", then send your message again."}
		if link.URL != "" {
			lines = append(lines, "Billing for "+label+": "+link.URL)
		}
		lines = append(lines, "Until then you can switch to another provider with /model <model> --provider <name>.")
	}
	return fmt.Errorf("%w\n\n%s", err, strings.Join(lines, "\n"))
}

// Lines of /status about what the session's calls took: here, and as the store counts them over its life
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

// The window the session's context is shown against, as the dial shows it: the one the session's context engine runs on, a window stepped
// down after the provider refused a larger one included, otherwise the route's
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

// What the session's calls cost as the store counts them: an estimate, or included in a subscription. Empty when not known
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

// Token usage of the session, its cost and the rate limits the provider stated, then what the provider says the account may still spend;
// reset spends a banked reset of the account's limits where its kind has them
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
			account = reading.Lines(true)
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
				// The provider's count of the newest request with what came since, as the context dial reads it, which a request never holds
				// more of than the window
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

// ModelFact is one fact about a model as /model and the agent's status show it: its label and its value. The value says "not published"
// when no source states the fact.
type ModelFact struct {
	Label, Value string
}

// notPublished is the value of a fact that no source states.
const notPublished = "not published"

// ModelFacts returns the known facts about a model on the profile's provider with the id. The facts are the context window, the output
// limit, the price, the listed speed tiers, the abilities and whether the provider caches prompts. It is nil when the profile lacks the
// provider or the model is empty.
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

// modelFacts returns the known facts about the route's model, in ModelFacts order.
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

// priceText returns a price in a user's words: dollars per million tokens read and written, and the price per request when requests have
// their own price.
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

// Fetches the models.dev registry again and reads the model list of the session's provider again
func (a *Agent) RefreshModels(ctx context.Context, id string) error {
	r, err := a.run(id)
	if err != nil {
		return err
	}
	settings := a.settings(r)
	host := a.models.Host()
	if err := host.RefreshDev(settings); err != nil {
		log.Warn().Err(err).Msg("The models.dev registry could not be fetched")
	}
	if _, route, err := a.step(ctx, r); err == nil {
		host.Catalog(ctx, settings, route, true)
	}
	return nil
}
