package transport

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Knower provides learned model capabilities, token costs, and latency metrics for transport routes.
type Knower interface {
	Facts(ctx context.Context, cfg *config.Config, route provider.Route) provider.Facts
	Learned(cfg *config.Config, route provider.Route) provider.Facts
	Learn(cfg *config.Config, route provider.Route, change func(learned *provider.Facts))
	Observe(cfg *config.Config, route provider.Route, firstEvent, silence time.Duration)
	TimeoutFloor(cfg *config.Config, route provider.Route) models.Floor
	// Prefixed reports whether the route catalog lists the bare model ID only under a <vendor>/ prefix.
	Prefixed(ctx context.Context, cfg *config.Config, route provider.Route, model string) bool
	// ImageCost returns the learned per-image token cost for route, or false if unlearned.
	ImageCost(cfg *config.Config, route provider.Route) (int, bool)
}

// ImagePrice returns the learned per-image token cost for route, or provider.ImageTokens if unknown.
func ImagePrice(host Knower, cfg *config.Config, route provider.Route) int {
	if host == nil || cfg == nil {
		return provider.ImageTokens
	}
	learned, _ := host.ImageCost(cfg, route)
	return provider.ImagePrice(learned)
}

// Maximum refusal-retry rounds per request; each round must teach a new lesson.
const refusalRounds = 3

// Minimum prompt token count at which missing cache read/write counts prove the model does not cache.
const cacheProof = 32_768

// Model tracks known and learned facts for a request's target model and records new lessons from responses and refusals.
type Model struct {
	// Facts contains merged catalog and learned model facts, updated as refusals are processed.
	Facts provider.Facts
	// Marked reports whether the last built request included prompt cache markers.
	Marked bool
	// Image is the per-image token cost for this model.
	Image int

	host   Knower
	config *config.Config
	route  provider.Route
	// Request context used for Knower catalog lookups during refusal handling.
	ctx context.Context
	// Refusal adaptation state for the current request.
	rounds  int
	unmark  bool
	learned bool
}

// Know loads model facts and learned limits for route, overriding the route model when model is non-empty.
// Learned MaxOutput limits take precedence over larger catalog ceilings.
func Know(ctx context.Context, host Knower, cfg *config.Config, route provider.Route, model string) *Model {
	route.Model = cmp.Or(model, route.Model)
	m := &Model{host: host, config: cfg, route: route, ctx: ctx, Facts: provider.Facts{ID: route.Model}, Image: ImagePrice(host, cfg, route)}
	if host == nil || cfg == nil {
		return m
	}
	m.Facts = host.Facts(ctx, cfg, route)
	learned := host.Learned(cfg, route)
	if learned.MaxOutput > 0 && (m.Facts.MaxOutput == 0 || learned.MaxOutput < m.Facts.MaxOutput) {
		m.Facts.MaxOutput = learned.MaxOutput
	}
	m.Facts.MinOutput = max(m.Facts.MinOutput, learned.MinOutput)
	m.Facts.ID = route.Model
	return m
}

// Tokens estimates the prompt token count for body using the model's per-image token cost.
func (m *Model) Tokens(body map[string]any) int {
	return Tokens(body, m.Image)
}

// prefixed reports whether the route catalog lists the bare model ID only under a vendor prefix.
func (m *Model) prefixed(model string) bool {
	model = strings.TrimSpace(cmp.Or(model, m.route.Model))
	if m.host == nil || m.config == nil || model == "" || strings.Contains(model, "/") {
		return false
	}
	return m.host.Prefixed(cmp.Or(m.ctx, context.Background()), m.config, m.route, model)
}

// Route returns the resolved route for this request.
func (m *Model) Route() provider.Route {
	return m.route
}

// Learn updates this model's facts and persists the lesson via the Knower host.
func (m *Model) Learn(change func(learned *provider.Facts)) {
	change(&m.Facts)
	if m.host != nil && m.config != nil {
		m.host.Learn(m.config, m.route, change)
	}
}

// Refuse records a rejected request field and its remedy for future requests to this model.
func (m *Model) Refuse(field, remedy string) {
	m.Learn(func(learned *provider.Facts) { learned.Refuse(field, remedy) })
	log.Info().Str("model", m.route.Model).Str("provider", m.route.Provider).Str("field", field).Str("remedy", remedy).
		Msg("Provider rejected a request field; recorded remedy for future requests")
}

// Observe records first-event and inter-event stream latencies for future timeout floor calculations.
func (m *Model) Observe(first, silence time.Duration) {
	if m == nil || m.host == nil || m.config == nil {
		return
	}
	m.host.Observe(m.config, m.route, first, silence)
}

// Floor returns the observed minimum first-event and silence timeout floors for this model.
func (m *Model) Floor() models.Floor {
	if m == nil || m.host == nil || m.config == nil {
		return models.Floor{}
	}
	return m.host.TimeoutFloor(m.config, m.route)
}

// OutputCap returns the effective output token limit: asked (or fallback) clamped to MaxOutput,
// and raised to any learned MinOutput floor if lower.
func (m *Model) OutputCap(asked, fallback int) int {
	limit := m.Facts.MaxOutput
	out := fallback
	switch {
	case asked > 0 && limit > 0:
		out = min(asked, limit)
	case asked > 0:
		out = asked
	case limit > 0:
		out = limit
	}
	if least := m.Facts.MinOutput; out > 0 && out < least && (limit == 0 || least <= limit) {
		return least
	}
	return out
}

// Taught extracts lessons from err and sent using wire-specific readers (or the generic Lessons parser),
// returning true if new lessons were learned or speculative cache markers should be retried without markers.
func (m *Model) Taught(err error, sent map[string]any, readers ...Reader) bool {
	if m == nil || err == nil || m.rounds >= refusalRounds {
		return false
	}
	failure, ok := refusalOf(err)
	if !ok {
		return false
	}
	var lessons []Lesson
	for _, read := range readers {
		lessons = append(lessons, read(failure, sent, m.Facts)...)
	}
	if len(lessons) == 0 {
		lessons = Lessons(failure, sent, m.Facts)
	}
	fresh := 0
	for _, lesson := range lessons {
		if lesson.known(m.Facts) {
			continue
		}
		fresh++
		m.Learn(lesson.teach)
		log.Info().Str("model", m.route.Model).Str("provider", m.route.Provider).Str("lesson", lesson.String()).Int("status", failure.StatusCode).
			Msg("Provider rejected part of the request; retrying with updated field")
	}
	if fresh > 0 {
		m.rounds++
		return true
	}
	if m.Marked && !m.unmark && m.Facts.Caching == provider.Unknown && m.Facts.Sends(FieldCacheMarkers) {
		m.rounds++
		m.unmark = true
		m.Facts.Refuse(FieldCacheMarkers, provider.RemedyDrop)
		log.Info().Str("model", m.route.Model).Str("provider", m.route.Provider).Int("status", failure.StatusCode).
			Msg("Request with cache markers failed; retrying without cache markers")
		return true
	}
	return false
}

// Answered updates caching facts from the response usage or confirms cache marker rejection after an unmarked retry succeeds.
func (m *Model) Answered(usage *provider.Usage) {
	if m == nil || m.learned {
		return
	}
	m.learned = true
	if m.unmark {
		m.Learn(func(learned *provider.Facts) {
			learned.Refuse(FieldCacheMarkers, provider.RemedyDrop)
			learned.Caching = provider.No
		})
		log.Info().Str("model", m.route.Model).Str("provider", m.route.Provider).
			Msg("Request succeeded after removing cache markers; disabling markers for this model")
		return
	}
	if usage == nil {
		return
	}
	switch {
	case (usage.CacheRead > 0 || usage.CacheWrite > 0) && m.Facts.Caching != provider.Yes:
		m.Learn(func(learned *provider.Facts) { learned.Caching = provider.Yes })
	case m.Marked && m.Facts.Caching == provider.Unknown && usage.CacheRead == 0 && usage.CacheWrite == 0 && usage.Prompt() >= cacheProof:
		m.Learn(func(learned *provider.Facts) { learned.Caching = provider.No })
		log.Info().Str("model", m.route.Model).Str("provider", m.route.Provider).Int64("prompt", usage.Prompt()).
			Msg("Large prompt with cache markers reported no cache usage; disabling markers for this model")
	}
}

// Resend calls send in a loop, rebuilding and retrying the request whenever a pre-delivery refusal teaches a new lesson.
func Resend(ctx context.Context, known *Model, fn provider.StreamFunc,
	send func(fn provider.StreamFunc) (*provider.Response, map[string]any, error), readers ...Reader) (*provider.Response, error) {
	for {
		delivered := false
		watched := func(event provider.StreamEvent) error {
			delivered = delivered || event.Delivers()
			if fn == nil {
				return nil
			}
			return fn(event)
		}
		response, sent, err := send(watched)
		if err == nil {
			if response != nil {
				known.Answered(response.Usage)
			}
			return response, nil
		}
		if delivered || ctx.Err() != nil || !known.Taught(err, sent, readers...) {
			return response, err
		}
		Say(fn, provider.EventStatus, "The provider rejected part of the request; retrying with adjusted parameters.")
	}
}
