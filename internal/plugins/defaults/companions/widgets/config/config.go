package config

const (
	Key = "widgets"
	// Weather widget settings: enable flag, default location, IP geolocation toggle, unit system, refresh interval, and optional paid API key.
	Weather      = Key + ".weather"
	WeatherOn    = Weather + ".enabled"
	Place        = Weather + ".place"
	Locate       = Weather + ".locate"
	Units        = Weather + ".units"
	WeatherEvery = Weather + ".refresh"
	WeatherKey   = Weather + ".api_key"
	// Ticker widget settings: enable flag, default symbols, priority-ordered sources, refresh interval, and per-source flags/keys (SourceOn, SourceKey).
	Ticker      = Key + ".ticker"
	TickerOn    = Ticker + ".enabled"
	Symbols     = Ticker + ".symbols"
	Sources     = Ticker + ".sources"
	TickerEvery = Ticker + ".refresh"
)

// Units values.
const (
	Metric   = "metric"
	Imperial = "imperial"
)

// SourceOn returns the opt-in setting key for a ticker source with terms that prohibit automation (e.g. widgets.ticker.yahoo).
func SourceOn(name string) string { return Ticker + "." + name }

// SourceKey returns the API key setting for a ticker source (e.g. widgets.ticker.finnhub_key).
func SourceKey(name string) string { return Ticker + "." + name + "_key" }
