package feeds

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// Addresses for the weather: Open-Meteo's place search and forecast, asked the way alpha's weather asks them, and ipwho.is, which locates
// this computer by its address and is asked only after the user turns that on. The ticker's addresses belong to its sources (quotes.go)
const (
	Geocoding = "https://geocoding-api.open-meteo.com/v1/search"
	Forecast  = "https://api.open-meteo.com/v1/forecast"
	Locate    = "https://ipwho.is/?fields=success,city,country,latitude,longitude,timezone"
)

// A place or a symbol the service does not know, kept apart from a service that failed to answer or refused to answer
type Unknown struct{ Said string }

func (u Unknown) Error() string { return u.Said }

// Refused is a service that refused icebath, because icebath asked too often or the service answers only some programs or networks. It is
// kept apart from an unknown symbol, because asking another source or asking less often is the fix.
type Refused struct{ Said string }

func (r Refused) Error() string { return r.Said }

// A key set for a source that the source does not take, told from a symbol it does not know and from an allowance spent
type BadKey struct{ Said string }

func (b BadKey) Error() string { return b.Said }

// A symbol no source switched on covers: a stock where no source with a key has one set, while the sources with terms that forbid programs
// are off
type Uncovered struct{ Said string }

func (u Uncovered) Error() string { return u.Said }

// A service's answer: its status and its body
type Answer struct {
	Status int
	Body   []byte
}

// The error for a status that leaves nothing to read: a refusal for 401, 403 and 429, the service's own failure from 500 up, each worded
// with the step that helps. Any other status gives nil: an answer to read, or a refusal or a question the caller makes out itself
func Turned(service string, status int) error {
	said := strconv.Itoa(status) + " " + http.StatusText(status)
	switch {
	case status == http.StatusTooManyRequests:
		return Refused{service + " refused icebath for asking too often (" + said + "). Set a longer refresh for the widget in /settings, " +
			"under Widgets."}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Refused{service + " refused icebath (" + said + ") because it only answers some programs or networks. Ask another " +
			"source first in /settings, under Widgets."}
	case status >= http.StatusInternalServerError:
		return errors.New(service + " failed to answer (" + said + "). It is asked again at the next refresh.")
	}
	return nil
}

// One run of text in a widget's line, drawn in a theme role: primary, accent, text, muted, label, ok, error or warn
type Span struct {
	Text, Role string
	Bold       bool
}

// One line of a widget
type Line []Span

// Line of one span
func line(role, text string) Line { return Line{{Text: text, Role: role}} }

// A place the weather is of: its name, where it is, and its time zone, auto where none is known
type Place struct {
	Name                string
	Latitude, Longitude float64
	Zone                string
}

// The query alpha sends Open-Meteo's place search for a place by name: the first match, in English
func PlaceQuery(name string) url.Values {
	return url.Values{"count": {"1"}, "format": {"json"}, "language": {"en"}, "name": {name}}
}

// The first place Open-Meteo's search found. A search that found nothing gives an Unknown error
func ParsePlace(data []byte, asked string) (Place, error) {
	var found struct {
		Results []struct {
			Name      string  `json:"name"`
			Country   string  `json:"country"`
			Latitude  float64 `json:"latitude"`
			Longitude float64 `json:"longitude"`
			Timezone  string  `json:"timezone"`
		} `json:"results"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(data, &found); err != nil {
		return Place{}, fmt.Errorf("Open-Meteo's search answered in a way icebath can't read: %w", err)
	}
	if found.Reason != "" {
		return Place{}, errors.New("Open-Meteo's search refused " + asked + ": " + strings.TrimSuffix(found.Reason, ".") + ".")
	}
	if len(found.Results) == 0 {
		return Place{}, Unknown{"No place is called " + asked + "."}
	}
	at := found.Results[0]
	return Place{Name: strings.Trim(at.Name+", "+at.Country, ", "), Latitude: at.Latitude, Longitude: at.Longitude,
		Zone: either(at.Timezone, "auto")}, nil
}

// Place ipwho.is says this computer is in by its address. An error where it does not know
func ParseLocated(data []byte) (Place, error) {
	var here struct {
		Success   bool    `json:"success"`
		City      string  `json:"city"`
		Country   string  `json:"country"`
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Timezone  struct {
			ID string `json:"id"`
		} `json:"timezone"`
	}
	if err := json.Unmarshal(data, &here); err != nil {
		return Place{}, fmt.Errorf("ipwho.is answered in a way icebath can't read: %w", err)
	}
	if !here.Success {
		return Place{}, errors.New("ipwho.is could not locate this computer. Give a place to show, such as /weather Paris.")
	}
	return Place{Name: strings.Trim(here.City+", "+here.Country, ", "), Latitude: here.Latitude, Longitude: here.Longitude,
		Zone: either(here.Timezone.ID, "auto")}, nil
}

// The text, otherwise the fallback where it says nothing
func either(text, fallback string) string {
	if text != "" {
		return text
	}
	return fallback
}

// The query alpha sends Open-Meteo's forecast for the weather at a place now, in Fahrenheit and miles an hour for imperial units
func ForecastQuery(place Place, imperial bool) url.Values {
	query := url.Values{"latitude": {strconv.FormatFloat(place.Latitude, 'f', 4, 64)},
		"longitude": {strconv.FormatFloat(place.Longitude, 'f', 4, 64)}, "timezone": {either(place.Zone, "auto")},
		"current": {"temperature_2m,apparent_temperature,relative_humidity_2m,weather_code,wind_speed_10m"}}
	if imperial {
		query.Set("temperature_unit", "fahrenheit")
		query.Set("wind_speed_unit", "mph")
	}
	return query
}

// The address for Open-Meteo's paid plans when a key is set, otherwise the address unchanged. Open-Meteo's documentation says "the server
// URL uses the prefix customer-" (https://open-meteo.com/en/docs) and "requests include &apikey=abc123" (https://open-meteo.com/en/pricing)
func Customer(address, key string) string {
	parsed, err := url.Parse(address)
	if key == "" || err != nil {
		return address
	}
	parsed.Host = "customer-" + parsed.Host
	query := parsed.Query()
	query.Set("apikey", key)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}

// The weather at a place now, from Open-Meteo's forecast
type Weather struct {
	Place                        string
	Code                         int
	Temperature, Feels, Humidity float64
	Wind                         float64
	Imperial                     bool
}

// Weather now Open-Meteo's forecast answered for the place
func ParseWeather(data []byte, place string, imperial bool) (Weather, error) {
	var report struct {
		Current *struct {
			Temperature float64 `json:"temperature_2m"`
			Feels       float64 `json:"apparent_temperature"`
			Humidity    float64 `json:"relative_humidity_2m"`
			Code        int     `json:"weather_code"`
			Wind        float64 `json:"wind_speed_10m"`
		} `json:"current"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		return Weather{}, fmt.Errorf("Open-Meteo answered in a way icebath can't read: %w", err)
	}
	if report.Current == nil {
		return Weather{}, errors.New("Open-Meteo did not return the weather. " + either(report.Reason, "It did not give a reason."))
	}
	c := report.Current
	return Weather{Place: place, Code: c.Code, Temperature: c.Temperature, Feels: c.Feels, Humidity: c.Humidity, Wind: c.Wind,
		Imperial: imperial}, nil
}

// Words for each WMO weather code that Open-Meteo gives, taken from alpha
var conditions = map[int]string{0: "Clear sky", 1: "Mainly clear", 2: "Partly cloudy", 3: "Overcast", 45: "Fog", 48: "Rime fog",
	51: "Light drizzle", 53: "Drizzle", 55: "Heavy drizzle", 56: "Light freezing drizzle", 57: "Freezing drizzle", 61: "Light rain",
	63: "Rain", 65: "Heavy rain", 66: "Light freezing rain", 67: "Freezing rain", 71: "Light snow", 73: "Snow", 75: "Heavy snow",
	77: "Snow grains", 80: "Light rain showers", 81: "Rain showers", 82: "Heavy rain showers", 85: "Light snow showers",
	86: "Heavy snow showers", 95: "Thunderstorm", 96: "Thunderstorm with hail", 99: "Severe thunderstorm with hail"}

// Sky drawings in text from alpha, each row 13 columns wide
var art = map[string][]string{
	"sun":     {`    \   /    `, `     .-.     `, `  ― (   ) ―  `, "     `-'     ", `    /   \    `},
	"cloud":   {`             `, `     .--.    `, `  .-(    ).  `, ` (___.__)__) `, `             `},
	"fog":     {`             `, ` _ - _ - _ - `, `  _ - _ - _  `, ` _ - _ - _ - `, `             `},
	"rain":    {`     .-.     `, `    (   ).   `, `   (___(__)  `, `  ‚ʻ‚ʻ‚ʻ‚ʻ   `, `  ‚ʻ‚ʻ‚ʻ‚ʻ   `},
	"snow":    {`     .-.     `, `    (   ).   `, `   (___(__)  `, `   * * * *   `, `  * * * *    `},
	"thunder": {`     .-.     `, `    (   ).   `, `   (___(__)  `, `  ⚡‚ʻ⚡‚ʻ   `, `  ‚ʻ⚡‚ʻ⚡   `},
}

// Theme role for each sky drawing
var artRole = map[string]string{"cloud": "muted", "fog": "muted", "rain": "accent", "snow": "text", "sun": "primary", "thunder": "warn"}

const (
	// Width of a sky drawing in columns
	artCols = 13
	// Blank columns between a sky drawing and the facts beside it
	artGap = 3
	// Columns a sky drawing takes with the gap after it
	drawn = artCols + artGap
)

// Width in columns the facts need beside a drawing. A narrower widget shows the facts without the drawing
const beside = 20

// The sky drawing for a weather code, grouped the way alpha groups the codes
func drawing(code int) string {
	switch {
	case code == 0:
		return "sun"
	case code == 45 || code == 48:
		return "fog"
	case code >= 51 && code <= 67, code >= 80 && code <= 82:
		return "rain"
	case code >= 71 && code <= 77, code == 85 || code == 86:
		return "snow"
	case code >= 95:
		return "thunder"
	}
	return "cloud"
}

// Words for the weather code, or the code itself when alpha has no words for it
func (w Weather) Condition() string {
	if words := conditions[w.Code]; words != "" {
		return words
	}
	return "Weather code " + strconv.Itoa(w.Code)
}

// The weather as alpha's widget shows it, for a widget the width wide: the drawing of the sky beside the place, the sky, the
// temperature and how it feels, the wind and the humidity. The facts alone where the drawing leaves them too little room
func (w Weather) Lines(width int) []Line {
	degrees, speed := "°C", "km/h"
	if w.Imperial {
		degrees, speed = "°F", "mph"
	}
	facts := []string{w.Place, w.Condition(), fmt.Sprintf("%.0f%s, feels like %.0f%s", w.Temperature, degrees, w.Feels, degrees),
		fmt.Sprintf("wind %.0f %s", w.Wind, speed), fmt.Sprintf("humidity %.0f%%", w.Humidity)}
	kind := drawing(w.Code)
	var out []Line
	for i, fact := range facts {
		role := "text"
		if i == 0 {
			role = "label"
		}
		row := Line{{Text: fact, Role: role, Bold: i == 0}}
		if width >= drawn+beside {
			row = append(Line{{Text: art[kind][i] + strings.Repeat(" ", artGap), Role: artRole[kind]}}, row...)
		}
		out = append(out, row)
	}
	return out
}

// A symbol's price as one of the ticker's sources gave it (quotes.go): the source, the currency, the price now, the earlier price the change
// counts from (the last close, or for a market that never closes, the price a day ago), and the day's prices, oldest first
type Quote struct {
	Symbol, Source, Currency string
	Price, Previous          float64
	Series                   []float64
}

// Sparkline blocks from alpha, lowest to highest
var sparks = []rune("▁▂▃▄▅▆▇█")

// The series as one row of blocks scaled between its lowest and highest value, at most the width wide. A longer series is sampled: each
// block shows the last value in its share of the series
func Sparkline(series []float64, width int) string {
	if width <= 0 || len(series) == 0 {
		return ""
	}
	if len(series) > width {
		sampled := make([]float64, width)
		for i := range sampled {
			sampled[i] = series[(i+1)*len(series)/width-1]
		}
		series = sampled
	}
	lo, hi := series[0], series[0]
	for _, v := range series {
		lo, hi = min(lo, v), max(hi, v)
	}
	out := make([]rune, len(series))
	for i, v := range series {
		level := 0
		if hi > lo {
			level = int((v - lo) / (hi - lo) * float64(len(sparks)-1))
		}
		out[i] = sparks[level]
	}
	return string(out)
}

// Blank lines between two blocks in a widget
const blockGap = 1

// Apart returns the blocks of lines one after the other, blockGap blank lines apart, and leaves out an empty block.
func Apart(blocks ...[]Line) []Line {
	var out []Line
	for _, block := range blocks {
		if len(block) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, make([]Line, blockGap)...)
		}
		out = append(out, block...)
	}
	return out
}

// Lines returns a quote in alpha's ticker layout, for a widget the width wide: the symbol, the price and its change since the last
// close, up green and down red, then the day's prices as a sparkline blockGap blank lines under them, so the sparkline's blocks never
// touch the words. The sparkline is left out where spark is false.
func (q Quote) Lines(width int, spark bool) []Line {
	change := q.Price - q.Previous
	role, arrow := "ok", "▲"
	if change < 0 {
		role, arrow = "error", "▼"
	}
	percent := 0.0
	if q.Previous != 0 {
		percent = change / q.Previous * 100
	}
	price := strconv.FormatFloat(q.Price, 'f', 2, 64)
	if q.Currency != "" {
		price += " " + q.Currency
	}
	head := Line{{Text: q.Symbol + " ", Role: "label", Bold: true}, {Text: price + " ", Role: "text"},
		{Text: fmt.Sprintf("%s%.2f %+.2f%%", arrow, math.Abs(change), percent), Role: role}}
	if blocks := Sparkline(q.Series, width); spark && blocks != "" {
		return Apart([]Line{head}, []Line{line(role, blocks)})
	}
	return []Line{head}
}

// The line a widget shows in place of what it could not fetch: a warning mark and the reason
func Failed(reason string) []Line { return []Line{line("error", "⚠ "+reason)} }

// The line a widget shows under what it fetched earlier when a later fetch failed to refresh it
func Stale(reason string) []Line { return []Line{line("warn", "⚠ Not refreshed. "+reason)} }

// The row for a symbol without a price, in its place among the others: the symbol and the reason, for example the key that stock prices
// need
func Missing(symbol, why string) []Line {
	return []Line{{{Text: symbol + " ", Role: "label", Bold: true}, {Text: why, Role: "warn"}}}
}

// The line under the weather that credits Open-Meteo, since its data comes under the CC BY 4.0 license
func Credit() []Line { return []Line{line("muted", "Weather data by Open-Meteo.com, CC BY 4.0")} }

// The line under the quotes that names their sources, each once, in the order first met
func From(quotes []Quote) []Line {
	var titles []string
	for _, quote := range quotes {
		if quote.Source != "" && !slices.Contains(titles, quote.Source) {
			titles = append(titles, quote.Source)
		}
	}
	if len(titles) == 0 {
		return nil
	}
	return []Line{line("muted", "From "+strings.Join(titles, ", "))}
}
