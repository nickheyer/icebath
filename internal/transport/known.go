package transport

import (
	"cmp"
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// Knower is the part of the models host that a wire asks what is known of a request's model, and tells what the provider's replies and
// refusals taught about it. *models.Models is one.
type Knower interface {
	Facts(ctx context.Context, cfg *config.Config, route provider.Route) provider.Facts
	Learned(cfg *config.Config, route provider.Route) provider.Facts
	Learn(cfg *config.Config, route provider.Route, change func(learned *provider.Facts))
	Observe(cfg *config.Config, route provider.Route, firstEvent, silence time.Duration)
	TimeoutFloor(cfg *config.Config, route provider.Route) models.Floor
	// Prefixed reports whether the route's catalog lists the bare model id only as <vendor>/<id>, never guessed
	Prefixed(ctx context.Context, cfg *config.Config, route provider.Route, model string) bool
	// ImageCost returns the tokens one image costs on the route as the provider's usage taught, false when nothing is learned
	ImageCost(cfg *config.Config, route provider.Route) (int, bool)
}

// ImagePrice returns the tokens one image costs on the route: the price its provider's usage taught, provider.ImageTokens while none is
// learned or nothing knows the route's model
func ImagePrice(host Knower, cfg *config.Config, route provider.Route) int {
	if host == nil || cfg == nil {
		return provider.ImageTokens
	}
	learned, _ := host.ImageCost(cfg, route)
	return provider.ImagePrice(learned)
}

// Most refusals one request reads and is sent again for, each of which must teach something new
const refusalRounds = 3

// Prompt size in tokens from which a reply that carried cache markers and reports no cache read or write shows the model caches nothing:
// above the least prompt every provider that caches what markers ask caches
const cacheProof = 32_768

// Model is what is known of the model one request goes to on its route, and where what the provider's replies and refusals teach about the
// model is recorded for the next requests. A wire makes one for each request with Know, builds the request from Facts, and rebuilds it
// from Facts when Taught says a refusal taught something.
type Model struct {
	// Facts holds everything known about the model, with what this request's refusals taught so far.
	Facts provider.Facts
	// Marked reports whether the request as last built carries cache markers.
	Marked bool
	// Image is the tokens one image costs the model, as ImagePrice gives it.
	Image int

	host   Knower
	config *config.Config
	route  provider.Route
	// Context of the request, which the reading of the refusal of its model asks the host under
	ctx context.Context
	// Refusals read for the request, and whether it is being sent again without cache markers that nothing said the model refuses
	rounds  int
	unmark  bool
	learned bool
}

// Know returns what is known of the model on the route, model replacing the route's own when it is not empty. With no host only the id is
// known. A ceiling on the output that the provider's refusal stated stands over a larger one any other source states.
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

// Tokens returns the rough tokens of the context a request body for the model holds, each picture at the model's image price
func (m *Model) Tokens(body map[string]any) int {
	return Tokens(body, m.Image)
}

// prefixed reports whether the route's catalog lists the bare model id only under a vendor prefix, so the provider found no model by it
func (m *Model) prefixed(model string) bool {
	model = strings.TrimSpace(cmp.Or(model, m.route.Model))
	if m.host == nil || m.config == nil || model == "" || strings.Contains(model, "/") {
		return false
	}
	return m.host.Prefixed(cmp.Or(m.ctx, context.Background()), m.config, m.route, model)
}

// Route returns the route the request goes on, its model the one sent.
func (m *Model) Route() provider.Route {
	return m.route
}

// Learn records a fact that the provider's reply or refusal taught about the model, and applies it to the request's facts.
func (m *Model) Learn(change func(learned *provider.Facts)) {
	change(&m.Facts)
	if m.host != nil && m.config != nil {
		m.host.Learn(m.config, m.route, change)
	}
}

// Refuse records that the provider refused the request field for the model, with the remedy text.
func (m *Model) Refuse(field, remedy string) {
	m.Learn(func(learned *provider.Facts) { learned.Refuse(field, remedy) })
	log.Info().Str("model", m.route.Model).Str("provider", m.route.Provider).Str("field", field).Str("remedy", remedy).
		Msg("A request field was refused by a model's provider, so later requests for the model change it")
}

// Observe records the pace of the model's reply: the wait for its first event and the longest silence between two of them. A stream cut
// for its silence is recorded with the silence it reached, so the next request waits longer.
func (m *Model) Observe(first, silence time.Duration) {
	if m == nil || m.host == nil || m.config == nil {
		return
	}
	m.host.Observe(m.config, m.route, first, silence)
}

// Floor returns the least waits the profile observed the model needs on the route, zero parts for none.
func (m *Model) Floor() models.Floor {
	if m == nil || m.host == nil || m.config == nil {
		return models.Floor{}
	}
	return m.host.TimeoutFloor(m.config, m.route)
}

// OutputCap returns the output cap to send: the one asked, kept under the most the model writes when a source states it; the most the model
// writes when none is asked; otherwise the kind-wide default given, which may be 0 for none. A cap below the least the model takes, which a
// refusal stated, is raised to that least.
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

// Taught reads the refusal of a request whose body was sent, records what it taught about the model, and reports whether the request is
// to be built again from the facts now known and sent once more. The readers given read the refusal first, for what only the wire knows;
// the generic reader reads it when they find nothing. A refusal that teaches nothing new is not sent again. When nothing is read and the
// request carried cache markers that no source says the model takes, the request goes once more without them, and an answer then records
// that the provider refuses them.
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
			Msg("A request was refused by its provider, so it was sent again changed the way the refusal asked")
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
			Msg("A request that carried cache markers was refused, so it was sent again without them")
		return true
	}
	return false
}

// Answered records what the reply to the request taught: that the provider refuses cache markers for the model, when the request went
// without them after a refusal and was answered; that the model caches prompts, when the reply reports a cache read or write; and that it
// caches none, when a large prompt that carried markers reports neither.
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
			Msg("A request was answered once its cache markers were taken out, so later requests for the model carry none")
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
			Msg("A large prompt that carried cache markers was not cached, so later requests for the model carry none")
	}
}

// Resend sends a request built from what is known of its model, and builds and sends it once more each time its refusal teaches something
// new about the model before any of its reply reached the user. send builds the request from known's facts, sends it through the
// function given and returns the reply, the body it sent and its error. A request answered tells known what its reply taught.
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
		Say(fn, provider.EventStatus, "The provider turned down part of the request, so it is sent again with that part changed.")
	}
}
