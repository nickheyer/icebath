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
				About: "Your key of " + source.Title + ", which gives the ticker prices of stocks.", Empty: true,
				Help: "Free at " + source.KeyAt + ". The terms say " + `"` + source.Terms.Quoted + `".`,
				Env:  []string{keyVariables[source.Name]}})
		case !source.Terms.Allowed:
			out = append(out, config.Setting{Key: SourceOn(source.Name), Title: source.Title, Default: false, Advanced: true,
				About: "Ask " + source.Title + " too, whose terms forbid programs collecting the data.",
				Help:  `The terms say: "` + source.Terms.Quoted + `".`,
				Consent: source.Title + `'s terms forbid this: "` + source.Terms.Quoted + `", at ` + source.Terms.At + ". Ask " +
					source.Title + " all the same, in your name?"})
		}
	}
	return out
}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: WeatherOn, Title: "Weather", About: "Let the weather widget ask Open-Meteo for the weather of a place.",
			Help: "Open-Meteo learns the place you name. The free service is for non-commercial use only, a key of a paid plan covers " +
				"the rest. Show the widget with /weather.", Default: false},
		{Key: Place, Title: "Weather place", About: "The place the weather widget shows when /weather names none.", Default: "",
			Empty: true},
		{Key: Locate, Title: "Locate by address", About: "Ask ipwho.is where this computer is when no place is named.",
			Help: "ipwho.is learns the address this computer reaches it from.", Default: false, Advanced: true},
		{Key: Units, Title: "Weather units", About: "Whether the weather is told in Celsius or in Fahrenheit.", Default: Metric,
			Options: config.Options(
				config.Option{Value: Metric, Title: "Metric", About: "Degrees Celsius and kilometres an hour"},
				config.Option{Value: Imperial, Title: "Imperial", About: "Degrees Fahrenheit and miles an hour"},
			)},
		{Key: WeatherEvery, Title: "Weather refresh", About: "How often the weather is asked for again while the widget shows.",
			Help:    "At least 5 minutes, which keeps far under the 10,000 questions a day Open-Meteo's free service takes.",
			Default: 15 * time.Minute, Unit: time.Minute, Min: config.Bound(WeatherFloor), Advanced: true},
		{Key: WeatherKey, Title: "Open-Meteo key", About: "Your key of a paid plan of Open-Meteo, for use beyond the free service.",
			Help:  "Plans at https://open-meteo.com/en/pricing. With a key set the weather is asked at customer-api.open-meteo.com.",
			Empty: true, Default: "", Secret: true, Env: []string{"OPEN_METEO_API_KEY"}, Advanced: true},
		{Key: TickerOn, Title: "Ticker", About: "Let the ticker widget ask services for the prices of the symbols you name.",
			Help: "Coinbase gives crypto pairs with no key. Prices of stocks need a free key of Twelve Data, Finnhub or " +
				"Alpha Vantage, set below. Show the widget with /ticker.", Default: false},
		{Key: Symbols, Title: "Ticker symbols", About: "The symbols the ticker shows when /ticker names none.",
			Default: []string{}, Empty: true},
		{Key: Sources, Title: "Ticker sources", About: "The services asked for prices, in turn, until one has the symbol.",
			Help:    "One with no key set, or whose terms forbid programs and that is not switched on below, is passed over.",
			Default: sourceNames(), Ordered: true, Options: sources},
		{Key: TickerEvery, Title: "Ticker refresh", About: "How often the prices are asked for again while the widget shows.",
			Help:    "A source with a free allowance is asked less often where the symbols would spend it, as long as the allowance needs.",
			Default: time.Minute, Min: config.Bound(15 * time.Second), Advanced: true},
	}
	cfg.Register(config.Sections{{
		Key:      Key,
		Title:    "Widgets",
		About:    "The weather and the ticker beside the window",
		Group:    config.GroupApp,
		Order:    32,
		Settings: append(settings, perSource()...),
	}})
}
