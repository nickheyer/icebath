package doctor

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	widgetsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/feeds"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/service"
)

type checks struct {
	fetcher *service.Service
}

func Register(registry *doctor.Registry, fetcher *service.Service) {
	registry.Register(checks{fetcher: fetcher})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "widgets.weather", Title: "Weather widget", Area: doctor.AreaNetwork, Order: 80, Reach: doctor.Online, Run: c.weather},
		{Name: "widgets.ticker", Title: "Ticker widget", Area: doctor.AreaNetwork, Order: 81, Reach: doctor.Online, Run: c.ticker},
	}
}

// Whether Open-Meteo gives the weather of the place the widget shows when /weather names none, asked again. Nothing to say while the
// widget is off, and no question asked where each /weather names its place
func (c checks) weather(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(widgetsconfig.WeatherOn) {
		return nil, nil
	}
	place := strings.TrimSpace(cfg.GetString(widgetsconfig.Place))
	if place == "" && !cfg.GetBool(widgetsconfig.Locate) {
		return []doctor.Finding{{Status: doctor.Note, Text: "The weather widget shows the place each /weather names", Key: "named",
			Fix: "Set Weather place in /settings, under Widgets, for a bare /weather to show one."}}, nil
	}
	weather, err := c.fetcher.Weather(ctx, cfg, "", true)
	if err != nil {
		finding := doctor.Finding{Status: doctor.Fail, Text: "The weather widget gets no weather", Detail: doctor.Said(err), Key: "fetch",
			Fix: "Check this computer reaches Open-Meteo, and that the blocklist of websites in /settings lets it through."}
		if _, badKey := errors.AsType[feeds.BadKey](err); badKey {
			finding.Text, finding.Key = "Open-Meteo does not take the key set for it", "key"
			finding.Fix = "Set Open-Meteo key again in /settings, under Widgets, or empty it for the free service."
		}
		if _, unknown := errors.AsType[feeds.Unknown](err); unknown && place != "" {
			finding.Text, finding.Key = "Open-Meteo knows no place called "+place, "place"
			finding.Fix = "Set Weather place in /settings, under Widgets, to a town or city Open-Meteo knows, such as Paris."
		}
		return []doctor.Finding{finding}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Open-Meteo gives the weather of " + weather.Place, Detail: weather.Condition()}}, nil
}

// Whether a source of the ticker gives the prices of each of Ticker symbols, asked again: a source that turns icebath away is told apart,
// as asking another first helps, from a symbol no source knows, which can be taken out of the list, and from a source that failed or no
// network. Nothing to say while the widget is off, and no question asked where each /ticker names its symbols
func (c checks) ticker(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(widgetsconfig.TickerOn) {
		return nil, nil
	}
	symbols := service.Symbols(cfg, "")
	if len(symbols) == 0 {
		return []doctor.Finding{{Status: doctor.Note, Text: "The ticker widget shows the symbols each /ticker names", Key: "named",
			Fix: "Set Ticker symbols in /settings, under Widgets, for a bare /ticker to show them."}}, nil
	}
	asked, err := c.fetcher.Quotes(ctx, cfg, symbols, true)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	var shown []string
	// Each source said once: a key it does not take, or a refusal, an allowance spent among them
	told := map[string]bool{}
	for _, symbol := range asked {
		for _, tried := range symbol.Tried {
			_, badKey := errors.AsType[feeds.BadKey](tried.Err)
			_, turned := errors.AsType[feeds.Refused](tried.Err)
			switch {
			case told[tried.Source]:
			case badKey:
				told[tried.Source] = true
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: tried.Source + " does not take the key set for it",
					Detail: doctor.Said(tried.Err), Key: "key/" + tried.Source,
					Fix: "Set " + tried.Source + " key again in /settings, under Widgets, as the service shows it."})
			case turned:
				told[tried.Source] = true
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: tried.Source + " turns the ticker away", Detail: doctor.Said(tried.Err),
					Key: "refused/" + tried.Source, Fix: "Put another source first in Ticker sources in /settings, under Widgets, or set " +
						"Ticker refresh longer where it says the allowance is spent or the ticker asks too often."})
			}
		}
		why := symbol.Why()
		_, unknown := errors.AsType[feeds.Unknown](why)
		_, uncovered := errors.AsType[feeds.Uncovered](why)
		switch {
		case symbol.Quote != nil:
			shown = append(shown, symbol.Symbol+" from "+symbol.Quote.Source)
		case uncovered:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "No source switched on covers " + symbol.Symbol,
				Detail: doctor.Said(why), Key: "uncovered/" + symbol.Symbol,
				Fix: "Set a key of Twelve Data, Finnhub or Alpha Vantage in /settings, under Widgets, each free, for prices of stocks."})
		case unknown:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "No source of the ticker has prices of " + symbol.Symbol,
				Detail: doctor.Said(why), Key: "symbol/" + symbol.Symbol, Repair: c.drop(cfg, symbol.Symbol),
				Fix: "Take " + symbol.Symbol + " out of Ticker symbols in /settings, under Widgets, or write it as Yahoo Finance does, such " +
					"as BRK-B, VOD.L or BTC-USD."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "No source of the ticker gives the prices of " + symbol.Symbol,
				Detail: doctor.Said(why), Key: "fetch/" + symbol.Symbol, Fix: "Check this computer reaches the sources of Ticker sources, " +
					"and that the blocklist of websites in /settings lets them through."})
		}
	}
	if len(shown) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The ticker gets " + strings.Join(shown, ", ")})
	}
	return out, nil
}

// Takes the symbol out of Ticker symbols
func (c checks) drop(cfg *config.Config, symbol string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		kept := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(widgetsconfig.Symbols)), func(listed string) bool {
			return strings.EqualFold(strings.TrimSpace(listed), symbol)
		})
		if err := cfg.Change(widgetsconfig.Symbols, kept); err != nil {
			return "", err
		}
		return "Took " + symbol + " out of Ticker symbols.", nil
	}
}
