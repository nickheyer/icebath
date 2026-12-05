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

	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
)

// Addresses the weather asks: Open-Meteo's search of places and its forecast, as alpha's weather asks them, and ipwho.is, which says where
// this computer is by its address, asked only once the user turned that on. The ticker's are those of its sources (quotes.go)
const (
	Geocoding = "https://geocoding-api.open-meteo.com/v1/search"
	Forecast  = "https://api.open-meteo.com/v1/forecast"
	Locate    = "https://ipwho.is/?fields=success,city,country,latitude,longitude,timezone"
)

// A place or a symbol the service knows nothing of, told from a service that failed to answer or refused to
type Unknown struct{ Said string }

func (u Unknown) Error() string { return u.Said }

// Refused is a service that refused icebath, because icebath asked too often or the service answers only some programs or networks. It is
// kept apart from an unknown symbol, because asking another source or asking less often is the fix.
type Refused struct{ Said string }

func (r Refused) Error() string { return r.Said }

// A key set for a source that the source does not take, told from a symbol it does not know and from an allowance spent
type BadKey struct{ Said string }

func (b BadKey) Error() string { return b.Said }

// A symbol no source switched on covers: a stock where no source with a key has one set, and those whose terms forbid programs are off
type Uncovered struct{ Said string }

func (u Uncovered) Error() string { return u.Said }

// What a service answered: its status and its body
type Answer struct {
	Status int
	Body   []byte
}

// Why a service answered nothing to read by its status, nil for an answer to read, a refusal or a question it could not make out among
// them: a refusal for 401, 403 and 429, the service's own failure from 500, said with what helps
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

// One run of text of a widget's line in a role of the theme: primary, accent, text, muted, label, ok, error or warn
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

// Query of Open-Meteo's search for the place by its name, alpha's: the first match, in English
func PlaceQuery(name string) url.Values {
	return url.Values{"count": {"1"}, "format": {"json"}, "language": {"en"}, "name": {name}}
}

// Place Open-Meteo's search answered, the first it found. An error that says none is called so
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

// Query of Open-Meteo's forecast of the place now, alpha's, in Fahrenheit and miles an hour for imperial units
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

// An address of Open-Meteo as a customer with a key asks it, the address itself with none: its documentation says "the server URL uses
// the prefix customer-" (https://open-meteo.com/en/docs) and "requests include &apikey=abc123" (https://open-meteo.com/en/pricing)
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

// The weather of a place now, as Open-Meteo gives it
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

// Words of each WMO weather code Open-Meteo gives, as alpha names them
var conditions = map[int]string{0: "Clear sky", 1: "Mainly clear", 2: "Partly cloudy", 3: "Overcast", 45: "Fog", 48: "Rime fog",
	51: "Light drizzle", 53: "Drizzle", 55: "Heavy drizzle", 56: "Light freezing drizzle", 57: "Freezing drizzle", 61: "Light rain",
	63: "Rain", 65: "Heavy rain", 66: "Light freezing rain", 67: "Freezing rain", 71: "Light snow", 73: "Snow", 75: "Heavy snow",
	77: "Snow grains", 80: "Light rain showers", 81: "Rain showers", 82: "Heavy rain showers", 85: "Light snow showers",
	86: "Heavy snow showers", 95: "Thunderstorm", 96: "Thunderstorm with hail", 99: "Severe thunderstorm with hail"}

// Drawings of the sky in text, alpha's, each row 13 columns, and the role each is drawn in
var art = map[string][]string{
	"sun":     {`    \   /    `, `     .-.     `, `  ― (   ) ―  `, "     `-'     ", `    /   \    `},
	"cloud":   {`             `, `     .--.    `, `  .-(    ).  `, ` (___.__)__) `, `             `},
	"fog":     {`             `, ` _ - _ - _ - `, `  _ - _ - _  `, ` _ - _ - _ - `, `             `},
	"rain":    {`     .-.     `, `    (   ).   `, `   (___(__)  `, `  ‚ʻ‚ʻ‚ʻ‚ʻ   `, `  ‚ʻ‚ʻ‚ʻ‚ʻ   `},
	"snow":    {`     .-.     `, `    (   ).   `, `   (___(__)  `, `   * * * *   `, `  * * * *    `},
	"thunder": {`     .-.     `, `    (   ).   `, `   (___(__)  `, `  ⚡‚ʻ⚡‚ʻ   `, `  ‚ʻ⚡‚ʻ⚡   `},
}

var artRole = map[string]string{"cloud": "muted", "fog": "muted", "rain": "accent", "snow": "text", "sun": "primary", "thunder": "warn"}

// artCols is a drawing's width in columns, and drawn is that width plus the gap before the facts beside the drawing, the gap between two
// cells on a row.
const (
	artCols = 13
	drawn   = artCols + render.ColumnGap
)

// Fewest columns the facts beside a drawing get: below, the facts show alone
const beside = 20

// Which of alpha's drawings of the sky a weather code is shown with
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

// Words of the weather code, the code itself for one alpha has no words for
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
			row = append(Line{{Text: art[kind][i] + strings.Repeat(" ", render.ColumnGap), Role: artRole[kind]}}, row...)
		}
		out = append(out, row)
	}
	return out
}

// The price of a symbol as a source of the ticker gave it (quotes.go): the source, the currency, the price now and the one the change is
// counted from, the last close or, for a market that never closes, the price a day ago, and the prices of the day, oldest first
type Quote struct {
	Symbol, Source, Currency string
	Price, Previous          float64
	Series                   []float64
}

// Blocks of a sparkline from the lowest to the highest, alpha's
var sparks = []rune("▁▂▃▄▅▆▇█")

// The series as one row of blocks scaled between its lowest and highest value, at most the width: a longer series is shown whole, each
// block the last value of its share of the series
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

// Apart returns the blocks of lines one after the other, space.Gap blank lines apart, leaving out an empty block.
func Apart(blocks ...[]Line) []Line {
	var out []Line
	for _, block := range blocks {
		if len(block) == 0 {
			continue
		}
		if len(out) > 0 {
			out = append(out, make([]Line, space.Gap)...)
		}
		out = append(out, block...)
	}
	return out
}

// Lines returns a quote in alpha's ticker layout, for a widget the width wide: the symbol, the price and its change since the last
// close, up green and down red, then the day's prices as a sparkline space.Gap lines under them, so the sparkline's blocks never touch
// the words. The sparkline is left out where spark is false.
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

// Line a widget shows in place of what it could not fetch, a mark and the reason
func Failed(reason string) []Line { return []Line{line("error", "⚠ "+reason)} }

// Line a widget shows under what it fetched before, which a fetch since could not bring again
func Stale(reason string) []Line { return []Line{line("warn", "⚠ Not refreshed. "+reason)} }

// Row of a symbol the ticker has no price of, in its place among the others: the symbol, and why, such as the key prices of stocks need
func Missing(symbol, why string) []Line {
	return []Line{{{Text: symbol + " ", Role: "label", Bold: true}, {Text: why, Role: "warn"}}}
}

// Line under the weather that credits Open-Meteo, whose terms give its data under CC BY 4.0
func Credit() []Line { return []Line{line("muted", "Weather data by Open-Meteo.com, CC BY 4.0")} }

// Line under the quotes that names the sources they came from, each once in the order first met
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
