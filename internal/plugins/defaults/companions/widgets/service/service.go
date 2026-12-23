package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	widgetsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/feeds"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Widget IDs (also used as slash command names).
const (
	WeatherID = "weather"
	TickerID  = "ticker"
)

// HTTP client timeout and response size limit (CNBC's 2-day chart is ~210 KB).
const (
	wait = 10 * time.Second
	most = 1 << 20
)

// failedFor caps how long failed or refused responses are cached so transient errors retry within a minute.
const failedFor = time.Minute

// forgetAfter is the eviction age for unused cache entries.
const forgetAfter = time.Hour

// Service fetches and caches weather and ticker data through the profile's blocklist-checked web client, enforcing per-source rate limits.
type Service struct {
	mu    sync.Mutex
	kept  map[string]fetched
	calls map[string][]time.Time
	last  map[string]Outcome
}

// fetched stores a cached response or error and its fetch timestamp.
type fetched struct {
	answer feeds.Answer
	err    error
	at     time.Time
}

// Outcome records the timestamp, summary, and error from a widget's most recent fetch.
type Outcome struct {
	At    time.Time
	Shown string
	Err   error
}

func New() *Service {
	return &Service{kept: map[string]fetched{}, calls: map[string][]time.Time{}, last: map[string]Outcome{}}
}

// Off returns an error explaining why the widget is disabled, or nil if it is enabled.
func (s *Service) Off(cfg *config.Config, id string) error {
	switch {
	case id == WeatherID && !cfg.GetBool(widgetsconfig.WeatherOn):
		return errors.New("The weather widget is disabled (it queries Open-Meteo for the requested location). Turn it on with " +
			"/settings " + widgetsconfig.WeatherOn + ".")
	case id == TickerID && !cfg.GetBool(widgetsconfig.TickerOn):
		return errors.New("The ticker widget is disabled (it queries configured sources for symbol prices). Turn it on with " +
			"/settings " + widgetsconfig.TickerOn + ".")
	}
	return nil
}

// Weather fetches current weather for named, falling back to Weather location or IP geolocation if enabled, and records the outcome.
func (s *Service) Weather(ctx context.Context, cfg *config.Config, named string, anew bool) (feeds.Weather, error) {
	weather, err := s.weather(ctx, cfg, named, anew)
	s.record(cfg, WeatherID, weather.Place, err)
	return weather, err
}

func (s *Service) weather(ctx context.Context, cfg *config.Config, named string, anew bool) (feeds.Weather, error) {
	fresh := max(cfg.GetDuration(widgetsconfig.WeatherEvery), widgetsconfig.WeatherFloor)
	if anew {
		fresh = 0
	}
	imperial := cfg.GetString(widgetsconfig.Units) == widgetsconfig.Imperial
	key := strings.TrimSpace(cfg.GetString(widgetsconfig.WeatherKey))
	name := strings.TrimSpace(named)
	if name == "" {
		name = strings.TrimSpace(cfg.GetString(widgetsconfig.Place))
	}
	var place feeds.Place
	switch {
	case name != "":
		body, err := s.body(ctx, cfg, "Open-Meteo", feeds.Customer(feeds.Geocoding+"?"+feeds.PlaceQuery(name).Encode(), key), fresh)
		if err != nil {
			return feeds.Weather{}, err
		}
		if place, err = feeds.ParsePlace(body, name); err != nil {
			return feeds.Weather{}, err
		}
	case cfg.GetBool(widgetsconfig.Locate):
		body, err := s.body(ctx, cfg, "ipwho.is", feeds.Locate, fresh)
		if err != nil {
			return feeds.Weather{}, err
		}
		if place, err = feeds.ParseLocated(body); err != nil {
			return feeds.Weather{}, err
		}
	default:
		return feeds.Weather{}, errors.New("Specify a location with /weather Paris, or set a default with /settings " + widgetsconfig.Place + ".")
	}
	body, err := s.body(ctx, cfg, "Open-Meteo", feeds.Customer(feeds.Forecast+"?"+feeds.ForecastQuery(place, imperial).Encode(), key), fresh)
	if err != nil {
		return feeds.Weather{}, err
	}
	return feeds.ParseWeather(body, place.Name, imperial)
}

// body fetches a weather endpoint, turning HTTP 401/403/429/5xx statuses into structured errors.
func (s *Service) body(ctx context.Context, cfg *config.Config, service, address string, fresh time.Duration) ([]byte, error) {
	answer, err := s.get(ctx, cfg, feeds.Ask{URL: address}, fresh, "", feeds.Budget{})
	if err != nil {
		return nil, err
	}
	if service == "Open-Meteo" && answer.Status == http.StatusUnauthorized {
		return nil, feeds.BadKey{Said: "Open-Meteo rejected the configured API key. Change it with /settings " + widgetsconfig.WeatherKey + "."}
	}
	if err := feeds.Turned(service, answer.Status); err != nil {
		return nil, err
	}
	return answer.Body, nil
}

// Symbols parses space- or comma-separated symbols from named, or falls back to configured Ticker symbols.
func Symbols(cfg *config.Config, named string) []string {
	symbols := strings.Fields(strings.ReplaceAll(named, ",", " "))
	if len(symbols) == 0 {
		for _, symbol := range cfg.GetStringSlice(widgetsconfig.Symbols) {
			symbols = append(symbols, strings.Fields(strings.ReplaceAll(symbol, ",", " "))...)
		}
	}
	for i, symbol := range symbols {
		symbols[i] = strings.ToUpper(symbol)
	}
	return symbols
}

// Listed returns configured ticker sources in priority order.
func Listed(cfg *config.Config) []feeds.Source {
	var out []feeds.Source
	for _, name := range cfg.GetStringSlice(widgetsconfig.Sources) {
		if source, ok := feeds.SourceNamed(strings.TrimSpace(name)); ok && !slices.ContainsFunc(out, func(s feeds.Source) bool {
			return s.Name == source.Name
		}) {
			out = append(out, source)
		}
	}
	return out
}

// Reasons a configured source is skipped for a profile.
const (
	SwitchedOff = "switched off"
	NeedsKey    = "needs a key"
)

// Passed returns the skip reason for source under cfg, or empty string if active.
func Passed(cfg *config.Config, source feeds.Source) string {
	switch {
	case !source.Terms.Allowed && !cfg.GetBool(widgetsconfig.SourceOn(source.Name)):
		return SwitchedOff
	case source.KeyAt != "" && strings.TrimSpace(cfg.GetString(widgetsconfig.SourceKey(source.Name))) == "":
		return NeedsKey
	}
	return ""
}

// Sources returns active ticker sources in priority order.
func Sources(cfg *config.Config) []feeds.Source {
	return slices.DeleteFunc(slices.Clone(Listed(cfg)), func(source feeds.Source) bool { return Passed(cfg, source) != "" })
}

// Asked summarizes the quote lookup outcome for a single symbol across tried and skipped sources.
type Asked struct {
	Symbol string
	Quote  *feeds.Quote
	Tried  []Tried
	Passed []Tried
}

// Tried records a source attempt or skip reason for a symbol.
type Tried struct {
	Source string
	Err    error
}

// Why returns an aggregate error explaining why no source produced a quote for this symbol.
func (a Asked) Why() error {
	if len(a.Tried) == 0 {
		var keyed, off []string
		for _, passed := range a.Passed {
			if passed.Err.Error() == NeedsKey {
				keyed = append(keyed, passed.Source)
			} else {
				off = append(off, passed.Source)
			}
		}
		said := "No enabled source covers " + a.Symbol + "."
		if len(keyed) > 0 {
			said = a.Symbol + " requires an API key from " + strs.Or(keyed) + ". Set it with /settings " + widgetsconfig.Ticker + "."
		}
		if len(off) > 0 {
			said += " " + strs.And(off) + " would cover it if enabled there, though their terms prohibit automation."
		}
		return feeds.Uncovered{Said: said}
	}
	var said []string
	unknown := true
	for _, tried := range a.Tried {
		said = append(said, strings.TrimSuffix(tried.Err.Error(), ".")+".")
		if _, ok := errors.AsType[feeds.Unknown](tried.Err); !ok {
			unknown = false
		}
	}
	if unknown {
		return feeds.Unknown{Said: strings.Join(said, " ")}
	}
	return errors.New(strings.Join(said, " "))
}

// Quotes fetches quotes for each symbol from the highest-priority active source that supports it, respecting refresh and rate limits.
func (s *Service) Quotes(ctx context.Context, cfg *config.Config, symbols []string, anew bool) ([]Asked, error) {
	if len(symbols) == 0 {
		err := errors.New("Specify a symbol with /ticker AAPL, or set defaults with /settings " + widgetsconfig.Symbols + ".")
		s.record(cfg, TickerID, "", err)
		return nil, err
	}
	refresh := cfg.GetDuration(widgetsconfig.TickerEvery)
	var out []Asked
	var shown []string
	var missing []error
	for _, symbol := range symbols {
		asked := Asked{Symbol: symbol}
		for _, source := range Listed(cfg) {
			spelled, covers := source.Spell(symbol)
			if !covers {
				continue
			}
			if why := Passed(cfg, source); why != "" {
				asked.Passed = append(asked.Passed, Tried{Source: source.Title, Err: errors.New(why)})
				continue
			}
			fresh := max(refresh, feeds.Keep(source.Budget, source.Calls(), len(symbols)))
			if anew {
				fresh = 0
			}
			quote, err := s.quote(ctx, cfg, source, symbol, spelled, fresh)
			if err != nil {
				asked.Tried = append(asked.Tried, Tried{Source: source.Title, Err: err})
				continue
			}
			asked.Quote = &quote
			shown = append(shown, symbol+" from "+source.Title)
			break
		}
		if asked.Quote == nil {
			missing = append(missing, asked.Why())
		}
		out = append(out, asked)
	}
	s.record(cfg, TickerID, strings.Join(shown, ", "), Joined(missing))
	return out, nil
}

// quote fetches a symbol's price and optional intraday series from source; series failures omit the sparkline without failing the quote.
func (s *Service) quote(ctx context.Context, cfg *config.Config, source feeds.Source, symbol, spelled string,
	fresh time.Duration) (feeds.Quote, error) {
	key := strings.TrimSpace(cfg.GetString(widgetsconfig.SourceKey(source.Name)))
	price, err := s.get(ctx, cfg, source.Price(spelled, key), fresh, source.Title, source.Budget)
	if err != nil {
		return feeds.Quote{}, err
	}
	var series *feeds.Answer
	if source.Series != nil && price.Status == http.StatusOK {
		if answer, err := s.get(ctx, cfg, source.Series(spelled, key), max(fresh, source.SeriesEvery), source.Title, source.Budget); err == nil {
			series = &answer
		}
	}
	quote, err := source.Read(symbol, price, series)
	if err != nil {
		return feeds.Quote{}, err
	}
	quote.Symbol, quote.Source = symbol, source.Title
	return quote, nil
}

// Joined combines multiple errors into a single sentence-separated error, returning nil for empty and the sole error for length 1.
func Joined(errs []error) error {
	switch len(errs) {
	case 0:
		return nil
	case 1:
		return errs[0]
	}
	var said []string
	for _, err := range errs {
		said = append(said, strings.TrimSuffix(err.Error(), ".")+".")
	}
	return errors.New(strings.Join(said, " "))
}

// Last returns the most recent fetch outcome for profile and widget id.
func (s *Service) Last(profile, id string) (Outcome, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	outcome, ok := s.last[profile+" "+id]
	return outcome, ok
}

func (s *Service) record(cfg *config.Config, id, shown string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.last[cfg.Profile()+" "+id] = Outcome{At: time.Now(), Shown: shown, Err: err}
}

// get returns a cached response within fresh (capped at failedFor for errors) or performs a rate-limited fetch, enforcing the blocklist.
func (s *Service) get(ctx context.Context, cfg *config.Config, ask feeds.Ask, fresh time.Duration, source string,
	budget feeds.Budget) (feeds.Answer, error) {
	if block := web.Blocked(cfg, ask.URL); block != nil {
		return feeds.Answer{}, errors.New(block.Message)
	}
	var carried []string
	for _, name := range slices.Sorted(maps.Keys(ask.Header)) {
		carried = append(carried, ask.Header[name])
	}
	key := cfg.Profile() + " " + ask.URL + " " + strings.Join(carried, " ")
	s.mu.Lock()
	kept, ok := s.kept[key]
	s.mu.Unlock()
	if ok && fresh > 0 {
		keep := fresh
		if kept.err != nil || kept.answer.Status >= http.StatusBadRequest && kept.answer.Status != http.StatusNotFound {
			keep = min(fresh, failedFor)
		}
		if time.Since(kept.at) < keep {
			return kept.answer, kept.err
		}
	}
	if !s.spend(cfg.Profile()+" "+source, budget) {
		if ok {
			return kept.answer, kept.err
		}
		return feeds.Answer{}, feeds.Refused{Said: source + "'s free request quota is exhausted. The ticker will retry when quota resets."}
	}
	answer, err := fetch(ctx, cfg, ask)
	s.mu.Lock()
	defer s.mu.Unlock()
	for other, at := range s.kept {
		if time.Since(at.at) > forgetAfter {
			delete(s.kept, other)
		}
	}
	s.kept[key] = fetched{answer: answer, err: err, at: time.Now()}
	return answer, err
}

// spend checks and records a request against per-minute and per-day budget windows for a profile+source key.
func (s *Service) spend(who string, budget feeds.Budget) bool {
	if budget.PerMinute <= 0 && budget.PerDay <= 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	calls := slices.DeleteFunc(s.calls[who], func(at time.Time) bool { return now.Sub(at) >= 24*time.Hour })
	minute := 0
	for _, at := range calls {
		if now.Sub(at) < time.Minute {
			minute++
		}
	}
	if budget.PerMinute > 0 && minute >= budget.PerMinute || budget.PerDay > 0 && len(calls) >= budget.PerDay {
		s.calls[who] = calls
		return false
	}
	s.calls[who] = append(calls, now)
	return true
}

// fetch performs an HTTP GET via web.Client, reading up to most bytes and omitting the full URL (which may contain an API key) from errors.
func fetch(ctx context.Context, cfg *config.Config, ask feeds.Ask) (feeds.Answer, error) {
	site := "the service"
	if parsed, err := url.Parse(ask.URL); err == nil {
		site = parsed.Host
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	call, err := http.NewRequestWithContext(ctx, http.MethodGet, ask.URL, nil)
	if err != nil {
		return feeds.Answer{}, fmt.Errorf("Failed to build request for %s.", site)
	}
	call.Header.Set("Accept", "application/json")
	call.Header.Set("User-Agent", "icebath")
	for name, value := range ask.Header {
		call.Header.Set(name, value)
	}
	answer, err := web.Client(cfg, wait, true).Do(call)
	if err != nil {
		if bare, ok := errors.AsType[*url.Error](err); ok {
			err = bare.Err
		}
		return feeds.Answer{}, fmt.Errorf("%s did not respond: %s.", site, strings.TrimSuffix(err.Error(), "."))
	}
	defer answer.Body.Close()
	body, err := io.ReadAll(io.LimitReader(answer.Body, most))
	if err != nil {
		return feeds.Answer{}, fmt.Errorf("Response from %s was interrupted: %s.", site, strings.TrimSuffix(err.Error(), "."))
	}
	return feeds.Answer{Status: answer.StatusCode, Body: body}, nil
}
