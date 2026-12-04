package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/feeds"
)

// Shortest the weather is asked again: two questions a refresh stay far under Open-Meteo's 600 a minute and 10,000 a day
const WeatherFloor = 5 * time.Minute

// The sources of the ticker as Ticker sources offers them, in the order they are asked unless it names another
func sources() []config.Option {
	var out []config.Option
	for _, source := range feeds.Sources {
		out = append(out, config.Option{Value: source.Name, Title: source.Title, About: source.About})
	}
	return out
}

// sourceNames returns every ticker source's name, in the order they are asked.
func sourceNames() []string {
	var out []string
	for _, source := range feeds.Sources {
		out = append(out, source.Name)
	}
	return out
}

// Variable each source's key is read from where none is written
var keyVariables = map[string]string{feeds.SourceTwelveData: "TWELVE_DATA_API_KEY", feeds.SourceFinnhub: "FINNHUB_API_KEY",
	feeds.SourceAlphaVantage: "ALPHA_VANTAGE_API_KEY"}

// Each source's own setting: the key of one that needs it, said as needed until one is set with where to get one free and what its terms
// say; the switch of one whose terms forbid programs, off, which asks before it is turned on with the words of its terms
func perSource() []config.Setting {
	var out []config.Setting
	for _, source := range feeds.Sources {
		switch {
		case source.KeyAt != "":
			out = append(out, config.Setting{Key: SourceKey(source.Name), Title: source.Title + " key", Secret: true, Default: "",
				About: "Your API key for " + source.Title + ", used for stock prices.", Empty: true,
				Help: "Free at " + source.KeyAt + ". The terms say " + `"` + source.Terms.Quoted + `".`,
				Env:  []string{keyVariables[source.Name]}})
		case !source.Terms.Allowed:
			out = append(out, config.Setting{Key: SourceOn(source.Name), Title: source.Title, Default: false, Advanced: true,
				About: "Query " + source.Title + ", whose terms prohibit automated data collection.",
				Help:  `The terms say: "` + source.Terms.Quoted + `".`,
				Consent: source.Title + `'s terms forbid this: "` + source.Terms.Quoted + `", at ` + source.Terms.At + ". Ask " +
					source.Title + " all the same, in your name?"})
		}
	}
	return out
}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: WeatherOn, Title: "Weather", About: "Fetch weather from Open-Meteo for the weather widget.",
			Help: "Sends the location to Open-Meteo. Free access is for non-commercial use; other uses require a paid key. Open the widget with /weather.", Default: false},
		{Key: Place, Title: "Weather location", About: "Default location for /weather.", Default: "",
			Empty: true},
		{Key: Locate, Title: "IP location", About: "Use ipwho.is to estimate your location when none is set.",
			Help: "Shares your public IP address with ipwho.is.", Default: false, Advanced: true},
		{Key: Units, Title: "Weather units", About: "Temperature and wind speed units.", Default: Metric,
			Options: config.Options(
				config.Option{Value: Metric, Title: "Metric", About: "Celsius and kilometers per hour"},
				config.Option{Value: Imperial, Title: "Imperial", About: "Fahrenheit and miles per hour"},
			)},
		{Key: WeatherEvery, Title: "Weather refresh", About: "How often to refresh the visible weather widget.",
			Help:    "Minimum 5 minutes to stay within the free service's request allowance.",
			Default: 15 * time.Minute, Unit: time.Minute, Min: config.Bound(WeatherFloor), Advanced: true},
		{Key: WeatherKey, Title: "Open-Meteo key", About: "Paid Open-Meteo API key.",
			Help:  "Plans: https://open-meteo.com/en/pricing. With a key, requests use customer-api.open-meteo.com.",
			Empty: true, Default: "", Secret: true, Env: []string{"OPEN_METEO_API_KEY"}, Advanced: true},
		{Key: TickerOn, Title: "Ticker", About: "Fetch prices for the ticker widget.",
			Help: "Crypto pairs use Coinbase without a key. Stocks require a free Twelve Data, Finnhub, or Alpha Vantage key. Open the widget with /ticker.", Default: false},
		{Key: Symbols, Title: "Ticker symbols", About: "Default symbols for /ticker.",
			Default: []string{}, Empty: true},
		{Key: Sources, Title: "Ticker sources", About: "Price sources in priority order.",
			Help:    "Skips sources missing a required key and sources that prohibit automation unless explicitly enabled below.",
			Default: sourceNames(), Ordered: true, Options: sources},
		{Key: TickerEvery, Title: "Ticker refresh", About: "How often to refresh the visible ticker.",
			Help:    "Refreshes less often when needed to stay within a source's free allowance.",
			Default: time.Minute, Min: config.Bound(15 * time.Second), Advanced: true},
	}
	cfg.Register(config.Sections{{
		Key:      Key,
		Title:    "Widgets",
		About:    "Weather and price widgets beside the window",
		Group:    config.GroupApp,
		Order:    32,
		Settings: append(settings, perSource()...),
	}})
}
