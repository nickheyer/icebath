package doctor

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	widgetsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/feeds"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/service"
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

// weather checks Open-Meteo connectivity and default location settings when the weather widget is enabled.
func (c checks) weather(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(widgetsconfig.WeatherOn) {
		return nil, nil
	}
	place := strings.TrimSpace(cfg.GetString(widgetsconfig.Place))
	if place == "" && !cfg.GetBool(widgetsconfig.Locate) {
		return []doctor.Finding{{Status: doctor.Note, Text: "The weather widget uses the location passed to /weather", Key: "named",
			Fix: "Set a default place for /weather with /settings " + widgetsconfig.Place + "."}}, nil
	}
	weather, err := c.fetcher.Weather(ctx, cfg, "", true)
	if err != nil {
		finding := doctor.Finding{Status: doctor.Fail, Text: "Failed to fetch weather data", Detail: doctor.Said(err), Key: "fetch",
			Fix: "Check network access to Open-Meteo, and that the website allowlist and blocklist of /settings web permit it."}
		if _, badKey := errors.AsType[feeds.BadKey](err); badKey {
			finding.Text, finding.Key = "Open-Meteo rejected the configured API key", "key"
			finding.Fix = "Change the Open-Meteo key with /settings " + widgetsconfig.WeatherKey + ", or clear it to use the free tier."
		}
		if _, unknown := errors.AsType[feeds.Unknown](err); unknown && place != "" {
			finding.Text, finding.Key = "Open-Meteo could not find location "+place, "place"
			finding.Fix = "Set a city or town, such as Paris, with /settings " + widgetsconfig.Place + "."
		}
		return []doctor.Finding{finding}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Open-Meteo returned weather for " + weather.Place, Detail: weather.Condition()}}, nil
}

// ticker checks configured ticker sources and default symbols when the ticker widget is enabled.
func (c checks) ticker(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !cfg.GetBool(widgetsconfig.TickerOn) {
		return nil, nil
	}
	symbols := service.Symbols(cfg, "")
	if len(symbols) == 0 {
		return []doctor.Finding{{Status: doctor.Note, Text: "The ticker widget uses the symbols passed to /ticker", Key: "named",
			Fix: "Set default symbols for /ticker with /settings " + widgetsconfig.Symbols + "."}}, nil
	}
	asked, err := c.fetcher.Quotes(ctx, cfg, symbols, true)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	var shown []string
	// Report each source's key or rate-limit failure once across all symbols.
	reported := map[string]bool{}
	for _, symbol := range asked {
		for _, tried := range symbol.Tried {
			_, badKey := errors.AsType[feeds.BadKey](tried.Err)
			_, refused := errors.AsType[feeds.Refused](tried.Err)
			switch {
			case reported[tried.Source]:
			case badKey:
				reported[tried.Source] = true
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: tried.Source + " rejected the configured API key",
					Detail: doctor.Said(tried.Err), Key: "key/" + tried.Source,
					Fix: "Change the " + tried.Source + " key with /settings " + widgetsconfig.Ticker + "."})
			case refused:
				reported[tried.Source] = true
				out = append(out, doctor.Finding{Status: doctor.Warn, Text: tried.Source + " refused the ticker request", Detail: doctor.Said(tried.Err),
					Key: "refused/" + tried.Source, Fix: "Put another source first with /settings " + widgetsconfig.Sources + ", or, when " +
						"it is rate-limited, raise " + widgetsconfig.TickerEvery + "."})
			}
		}
		why := symbol.Why()
		_, unknown := errors.AsType[feeds.Unknown](why)
		_, uncovered := errors.AsType[feeds.Uncovered](why)
		switch {
		case symbol.Quote != nil:
			shown = append(shown, symbol.Symbol+" from "+symbol.Quote.Source)
		case uncovered:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "No enabled source covers " + symbol.Symbol,
				Detail: doctor.Said(why), Key: "uncovered/" + symbol.Symbol,
				Fix: "Set a free API key for Twelve Data, Finnhub, or Alpha Vantage with /settings " + widgetsconfig.Ticker +
					" for stock prices."})
		case unknown:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "No ticker source recognizes " + symbol.Symbol,
				Detail: doctor.Said(why), Key: "symbol/" + symbol.Symbol, Repair: c.drop(cfg, symbol.Symbol),
				Fix: "Remove " + symbol.Symbol + " from the ticker symbols with /settings " + widgetsconfig.Symbols + ", or use the " +
					"Yahoo Finance format, such as BRK-B, VOD.L, or BTC-USD."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "No ticker source returned prices for " + symbol.Symbol,
				Detail: doctor.Said(why), Key: "fetch/" + symbol.Symbol, Fix: "Check network access to the ticker sources, and that " +
					"the website allowlist and blocklist of /settings web permit them."})
		}
	}
	if len(shown) > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Ticker fetched " + strings.Join(shown, ", ")})
	}
	return out, nil
}

// drop returns a repair function that removes symbol from Ticker symbols.
func (c checks) drop(cfg *config.Config, symbol string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		kept := slices.DeleteFunc(slices.Clone(cfg.GetStringSlice(widgetsconfig.Symbols)), func(listed string) bool {
			return strings.EqualFold(strings.TrimSpace(listed), symbol)
		})
		if err := cfg.Change(widgetsconfig.Symbols, kept); err != nil {
			return "", err
		}
		return "Removed " + symbol + " from Ticker symbols.", nil
	}
}
