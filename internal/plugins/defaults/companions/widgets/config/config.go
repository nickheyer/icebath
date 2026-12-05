package config

const (
	Key = "widgets"
	// The weather widget: whether it may ask Open-Meteo, the place it shows, whether ipwho.is may say where this computer is, its units,
	// how often it asks again, and the key of a paid plan of Open-Meteo's
	Weather      = Key + ".weather"
	WeatherOn    = Weather + ".enabled"
	Place        = Weather + ".place"
	Locate       = Weather + ".locate"
	Units        = Weather + ".units"
	WeatherEvery = Weather + ".refresh"
	WeatherKey   = Weather + ".api_key"
	// The ticker widget: whether it may ask its sources, the symbols it shows, the sources it asks in turn and how often it asks again;
	// each source's switch or key is under its own name (SourceOn, SourceKey)
	Ticker      = Key + ".ticker"
	TickerOn    = Ticker + ".enabled"
	Symbols     = Ticker + ".symbols"
	Sources     = Ticker + ".sources"
	TickerEvery = Ticker + ".refresh"
)

// Values of Units
const (
	Metric   = "metric"
	Imperial = "imperial"
)

// Switch of a source of the ticker whose terms forbid programs, off until the user turns it on: widgets.ticker.yahoo
func SourceOn(name string) string { return Ticker + "." + name }

// SourceKey returns the API key setting for a ticker source that needs a key: widgets.ticker.finnhub_key
func SourceKey(name string) string { return Ticker + "." + name + "_key" }
