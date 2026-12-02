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

	"github.com/nickheyer/icebath/v2/internal/config"
	widgetsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/feeds"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Ids of the widgets, their slash commands
const (
	WeatherID = "weather"
	TickerID  = "ticker"
)

// Longest a service may take to answer, and the most of an answer read: CNBC's chart of two days is some 210 KB
const (
	wait = 10 * time.Second
	most = 1 << 20
)

// How long an answer that brought nothing, a refusal, a failure or no answer at all, is kept before it is asked again, so a service that
// is down or turns icebath away is not asked at every refresh
const failedFor = time.Minute

// How long an answer no widget asked for again is kept
const forgetAfter = time.Hour

// What the weather and the ticker fetch, through the web's client and its checks of every address and redirect and the profile's
// blocklist, each answer kept for as long as the refresh of its widget and the allowance of its source say; the calls each source with an
// allowance was made, by profile; and how the last fetch of each widget of a profile went
type Service struct {
	mu    sync.Mutex
	kept  map[string]fetched
	calls map[string][]time.Time
	last  map[string]Outcome
}

// An answer as it was fetched, or why none came, and when
type fetched struct {
	answer feeds.Answer
	err    error
	at     time.Time
}

// How the last fetch of a widget went: when, what it showed, or why it could not
type Outcome struct {
	At    time.Time
	Shown string
	Err   error
}

func New() *Service {
	return &Service{kept: map[string]fetched{}, calls: map[string][]time.Time{}, last: map[string]Outcome{}}
}

// Why the widget of the id may not ask its services for the profile, nil where it is turned on: the service it would tell what, and where
// it is turned on
func (s *Service) Off(cfg *config.Config, id string) error {
	switch {
	case id == WeatherID && !cfg.GetBool(widgetsconfig.WeatherOn):
		return errors.New("The weather widget is off, as it asks Open-Meteo for the weather of the place you name. Turn on Weather in " +
			"/settings, under Widgets.")
	case id == TickerID && !cfg.GetBool(widgetsconfig.TickerOn):
		return errors.New("The ticker widget is off, as it asks services for the prices of the symbols you name. Turn on Ticker in " +
			"/settings, under Widgets.")
	}
	return nil
}

// The weather of the place named, else of Weather place, else of where ipwho.is says this computer is once Locate by address is on, never
// the address of the computer told without that; fetched anew where asked, else as kept within Weather refresh and never more often than
// the floor that keeps under Open-Meteo's limits. With a key of a paid plan set, Open-Meteo is asked as its customer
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
		return feeds.Weather{}, errors.New("Name a place: /weather Paris, or set Weather place in /settings, under Widgets.")
	}
	body, err := s.body(ctx, cfg, "Open-Meteo", feeds.Customer(feeds.Forecast+"?"+feeds.ForecastQuery(place, imperial).Encode(), key), fresh)
	if err != nil {
		return feeds.Weather{}, err
	}
	return feeds.ParseWeather(body, place.Name, imperial)
}

// Body of the answer of a service of the weather, a refusal or a failure of it said as such; a refusal that explains itself in its body,
// as Open-Meteo's of a question it can't answer, is handed on to be read
func (s *Service) body(ctx context.Context, cfg *config.Config, service, address string, fresh time.Duration) ([]byte, error) {
	answer, err := s.get(ctx, cfg, feeds.Ask{URL: address}, fresh, "", feeds.Budget{})
	if err != nil {
		return nil, err
	}
	if service == "Open-Meteo" && answer.Status == http.StatusUnauthorized {
		return nil, feeds.BadKey{Said: "Open-Meteo does not take the key set as Open-Meteo key. Set it again in /settings, under Widgets."}
	}
	if err := feeds.Turned(service, answer.Status); err != nil {
		return nil, err
	}
	return answer.Body, nil
}

// What the ticker shows: the symbols named, split at spaces and commas and in upper case, else those of Ticker symbols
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

// The sources Ticker sources lists, in its order, else every one in its own
func Listed(cfg *config.Config) []feeds.Source {
	var out []feeds.Source
	for _, name := range cfg.GetStringSlice(widgetsconfig.Sources) {
		if source, ok := feeds.SourceNamed(strings.TrimSpace(name)); ok && !slices.ContainsFunc(out, func(s feeds.Source) bool {
			return s.Name == source.Name
		}) {
			out = append(out, source)
		}
	}
	if len(out) == 0 {
		return feeds.Sources
	}
	return out
}

// Why a listed source is passed over: switched off, its terms forbidding programs; or needing a key that is not set
const (
	SwitchedOff = "switched off"
	NeedsKey    = "needs a key"
)

// Why a listed source is not asked for the profile, empty for one that is
func Passed(cfg *config.Config, source feeds.Source) string {
	switch {
	case !source.Terms.Allowed && !cfg.GetBool(widgetsconfig.SourceOn(source.Name)):
		return SwitchedOff
	case source.KeyAt != "" && strings.TrimSpace(cfg.GetString(widgetsconfig.SourceKey(source.Name))) == "":
		return NeedsKey
	}
	return ""
}

// The sources the ticker asks for the profile, in turn: those listed that are not passed over
func Sources(cfg *config.Config) []feeds.Source {
	return slices.DeleteFunc(slices.Clone(Listed(cfg)), func(source feeds.Source) bool { return Passed(cfg, source) != "" })
}

// What the sources said of one symbol: the quote of the first that had it, what each asked before it said, and the sources listed that
// cover it but were passed over, with why
type Asked struct {
	Symbol string
	Quote  *feeds.Quote
	Tried  []Tried
	Passed []Tried
}

// A source that gave no quote of a symbol, or was not asked, and why
type Tried struct {
	Source string
	Err    error
}

// Why no source gave the symbol. Where none switched on covers it: a stock needs a key of a source that gives stocks, which /settings
// sets under Widgets, or a source whose terms forbid programs switched on there. Where every one asked does not know it: no source knows
// it. Else what each said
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
		said := "No source switched on covers " + a.Symbol + "."
		if len(keyed) > 0 {
			said = "Prices of " + a.Symbol + " need a key of " + strs.Or(keyed) + ": set one in /settings, under Widgets."
		}
		if len(off) > 0 {
			said += " " + strs.And(off) + " would cover it once switched on there, though the terms of each forbid programs."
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

// The prices of each symbol from the first of the sources asked that has it, fetched anew where asked, else as kept within Ticker refresh
// and the time a source's allowance asks for the symbols; an error where there is nothing to ask
func (s *Service) Quotes(ctx context.Context, cfg *config.Config, symbols []string, anew bool) ([]Asked, error) {
	if len(symbols) == 0 {
		err := errors.New("Name a symbol: /ticker AAPL, or set Ticker symbols in /settings, under Widgets.")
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

// The quote of one source, with the key set for it, its prices of the day fetched apart where it keeps them apart and kept at least as long
// as it asks; a failure of those leaves the quote without its sparkline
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

// The errors as one, their sentences one after another; a lone one as it is, and nil for none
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

// How the last fetch of the widget of the id went for the profile, false before the first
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

// The answer of the question for the profile: as it was fetched within fresh, else fetched again. A refusal or a failure of the service,
// or no answer at all, is kept a minute at most before it is asked again; a 404, a symbol the source does not know, as long as an answer.
// A source with an allowance is asked only while the calls of the last minute and the last day leave room, what was kept answering
// meanwhile. An address the profile's blocklist refuses is never asked, whatever was kept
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
		return feeds.Answer{}, feeds.Refused{Said: source + "'s free allowance of calls is spent for now. The ticker asks again once it " +
			"has room."}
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

// Whether a call of the source fits its allowance now, counted when it does: the calls of the last minute and of the last day kept by
// profile and source. A source with no allowance always fits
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

// Fetches the question through the web's client, its answer read to a megabyte whatever its status, which the reader of the service
// weighs; an error only where no answer came, said without the address, which may carry a key
func fetch(ctx context.Context, cfg *config.Config, ask feeds.Ask) (feeds.Answer, error) {
	site := "the service"
	if parsed, err := url.Parse(ask.URL); err == nil {
		site = parsed.Host
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	call, err := http.NewRequestWithContext(ctx, http.MethodGet, ask.URL, nil)
	if err != nil {
		return feeds.Answer{}, fmt.Errorf("The address of %s can't be asked.", site)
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
		return feeds.Answer{}, fmt.Errorf("%s did not answer: %s.", site, strings.TrimSuffix(err.Error(), "."))
	}
	defer answer.Body.Close()
	body, err := io.ReadAll(io.LimitReader(answer.Body, most))
	if err != nil {
		return feeds.Answer{}, fmt.Errorf("The answer of %s broke off: %s.", site, strings.TrimSuffix(err.Error(), "."))
	}
	return feeds.Answer{Status: answer.StatusCode, Body: body}, nil
}
