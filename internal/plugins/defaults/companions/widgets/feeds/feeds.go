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
	"sync"
)

// Weather API endpoints (Open-Meteo geocoding/forecast and ipwho.is IP geolocation). Ticker endpoints live in quotes.go.
const (
	Geocoding = "https://geocoding-api.open-meteo.com/v1/search"
	Forecast  = "https://api.open-meteo.com/v1/forecast"
	Locate    = "https://ipwho.is/?fields=success,city,country,latitude,longitude,timezone"
)

// Unknown indicates a location or symbol that the upstream service does not recognize.
type Unknown struct{ Said string }

func (u Unknown) Error() string { return u.Said }

// Refused indicates that an upstream service rejected or rate-limited the request.
type Refused struct{ Said string }

func (r Refused) Error() string { return r.Said }

// BadKey indicates that the upstream service rejected the configured API key.
type BadKey struct{ Said string }

func (b BadKey) Error() string { return b.Said }

// Uncovered indicates that no enabled source supports the requested symbol.
type Uncovered struct{ Said string }

func (u Uncovered) Error() string { return u.Said }

// Answer stores a raw HTTP status code and response body from an upstream feed.
type Answer struct {
	Status int
	Body   []byte
}

// Turned maps HTTP 401, 403, 429, and 5xx responses to user-facing Refused or transient errors, returning nil for other statuses.
func Turned(service string, status int) error {
	said := strconv.Itoa(status) + " " + http.StatusText(status)
	switch {
	case status == http.StatusTooManyRequests:
		return Refused{service + " rate-limited icebath (" + said + "). Increase the refresh interval in /settings under Widgets."}
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return Refused{service + " denied access (" + said + "), possibly due to automated request filtering. Prioritize another " +
			"source in /settings under Widgets."}
	case status >= http.StatusInternalServerError:
		return errors.New(service + " returned a server error (" + said + "). Will retry on the next refresh.")
	}
	return nil
}

// Span is a styled text run within a widget line.
type Span struct {
	Text, Role string
	Bold       bool
}

// Line is a sequence of styled spans representing one widget row.
type Line []Span

// line builds a single-span Line with the given theme role and text.
func line(role, text string) Line { return Line{{Text: text, Role: role}} }

// Place stores resolved coordinates and timezone for a weather location.
type Place struct {
	Name                string
	Latitude, Longitude float64
	Zone                string
}

// PlaceQuery builds Open-Meteo geocoding query parameters for a single English match.
func PlaceQuery(name string) url.Values {
	return url.Values{"count": {"1"}, "format": {"json"}, "language": {"en"}, "name": {name}}
}

// ParsePlace parses the top geocoding result from Open-Meteo, returning Unknown if no match is found.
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
		return Place{}, fmt.Errorf("Failed to parse Open-Meteo geocoding response: %w", err)
	}
	if found.Reason != "" {
		return Place{}, errors.New("Open-Meteo geocoding rejected " + asked + ": " + strings.TrimSuffix(found.Reason, ".") + ".")
	}
	if len(found.Results) == 0 {
		return Place{}, Unknown{"Location not found: " + asked + "."}
	}
	at := found.Results[0]
	return Place{Name: strings.Trim(at.Name+", "+at.Country, ", "), Latitude: at.Latitude, Longitude: at.Longitude,
		Zone: either(at.Timezone, "auto")}, nil
}

// ParseLocated parses an ipwho.is geolocation response into a Place.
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
		return Place{}, fmt.Errorf("Failed to parse ipwho.is response: %w", err)
	}
	if !here.Success {
		return Place{}, errors.New("ipwho.is could not determine your location. Specify a place, such as /weather Paris.")
	}
	return Place{Name: strings.Trim(here.City+", "+here.Country, ", "), Latitude: here.Latitude, Longitude: here.Longitude,
		Zone: either(here.Timezone.ID, "auto")}, nil
}

// either returns text if non-empty, otherwise fallback.
func either(text, fallback string) string {
	if text != "" {
		return text
	}
	return fallback
}

// ForecastQuery builds Open-Meteo current-weather query parameters for place.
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

// Customer rewrites an Open-Meteo URL to use the paid customer- prefix and apikey query parameter when key is non-empty.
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

// Weather stores current weather observations from Open-Meteo.
type Weather struct {
	Place                        string
	Code                         int
	Temperature, Feels, Humidity float64
	Wind                         float64
	Imperial                     bool
}

// ParseWeather parses Open-Meteo current weather JSON into a Weather struct.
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
		return Weather{}, fmt.Errorf("Failed to parse Open-Meteo weather response: %w", err)
	}
	if report.Current == nil {
		return Weather{}, errors.New("Open-Meteo returned no weather data. " + either(report.Reason, "No reason provided."))
	}
	c := report.Current
	return Weather{Place: place, Code: c.Code, Temperature: c.Temperature, Feels: c.Feels, Humidity: c.Humidity, Wind: c.Wind,
		Imperial: imperial}, nil
}

// conditions maps WMO weather codes to human-readable descriptions, built on first use.
var conditions = sync.OnceValue(func() map[int]string {
	return map[int]string{0: "Clear sky", 1: "Mainly clear", 2: "Partly cloudy", 3: "Overcast", 45: "Fog", 48: "Rime fog",
		51: "Light drizzle", 53: "Drizzle", 55: "Heavy drizzle", 56: "Light freezing drizzle", 57: "Freezing drizzle", 61: "Light rain",
		63: "Rain", 65: "Heavy rain", 66: "Light freezing rain", 67: "Freezing rain", 71: "Light snow", 73: "Snow", 75: "Heavy snow",
		77: "Snow grains", 80: "Light rain showers", 81: "Rain showers", 82: "Heavy rain showers", 85: "Light snow showers",
		86: "Heavy snow showers", 95: "Thunderstorm", 96: "Thunderstorm with hail", 99: "Severe thunderstorm with hail"}
})

// art defines 13-column ASCII sky icons by weather category, built on first use.
var art = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		"sun":     {`    \   /    `, `     .-.     `, `  ― (   ) ―  `, "     `-'     ", `    /   \    `},
		"cloud":   {`             `, `     .--.    `, `  .-(    ).  `, ` (___.__)__) `, `             `},
		"fog":     {`             `, ` _ - _ - _ - `, `  _ - _ - _  `, ` _ - _ - _ - `, `             `},
		"rain":    {`     .-.     `, `    (   ).   `, `   (___(__)  `, `  ‚ʻ‚ʻ‚ʻ‚ʻ   `, `  ‚ʻ‚ʻ‚ʻ‚ʻ   `},
		"snow":    {`     .-.     `, `    (   ).   `, `   (___(__)  `, `   * * * *   `, `  * * * *    `},
		"thunder": {`     .-.     `, `    (   ).   `, `   (___(__)  `, `  ⚡‚ʻ⚡‚ʻ   `, `  ‚ʻ⚡‚ʻ⚡   `},
	}
})

// artRole returns the theme color role for a sky icon category.
func artRole(kind string) string {
	switch kind {
	case "cloud", "fog":
		return "muted"
	case "rain":
		return "accent"
	case "snow":
		return "text"
	case "sun":
		return "primary"
	case "thunder":
		return "warn"
	}
	return ""
}

const (
	// artCols is the fixed width of each sky icon in columns.
	artCols = 13
	// artGap is the spacing between the sky icon and the weather details.
	artGap = 3
	// drawn is the total horizontal space reserved for the icon and its gap.
	drawn = artCols + artGap
)

// beside is the minimum columns required to render weather details beside the icon.
const beside = 20

// drawing maps a WMO weather code to a sky icon category.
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

// Condition returns the description for the WMO weather code, or a numeric fallback.
func (w Weather) Condition() string {
	if words := conditions()[w.Code]; words != "" {
		return words
	}
	return "Weather code " + strconv.Itoa(w.Code)
}

// Lines formats the weather observation for the given widget width, omitting the ASCII icon when space is tight.
func (w Weather) Lines(width int) []Line {
	degrees, speed := "°C", "km/h"
	if w.Imperial {
		degrees, speed = "°F", "mph"
	}
	facts := []string{w.Place, w.Condition(), fmt.Sprintf("%.0f%s, feels like %.0f%s", w.Temperature, degrees, w.Feels, degrees),
		fmt.Sprintf("wind %.0f %s", w.Wind, speed), fmt.Sprintf("humidity %.0f%%", w.Humidity)}
	kind := drawing(w.Code)
	var out []Line
	icon, tint := art()[kind], artRole(kind)
	for i, fact := range facts {
		role := "text"
		if i == 0 {
			role = "label"
		}
		row := Line{{Text: fact, Role: role, Bold: i == 0}}
		if width >= drawn+beside {
			row = append(Line{{Text: icon[i] + strings.Repeat(" ", artGap), Role: tint}}, row...)
		}
		out = append(out, row)
	}
	return out
}

// Quote stores a symbol price quote and optional intraday series from a ticker source.
type Quote struct {
	Symbol, Source, Currency string
	Price, Previous          float64
	Series                   []float64
}

// sparks defines Unicode block characters from lowest to highest for sparklines.
var sparks = []rune("▁▂▃▄▅▆▇█")

// Sparkline renders series as a single row of block characters up to width columns wide, sampling when longer.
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

// blockGap is the number of blank lines separating widget blocks.
const blockGap = 1

// Apart concatenates non-empty line blocks separated by blockGap blank lines.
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

// Lines formats a quote as a header line with optional sparkline below it.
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

// Failed renders an error line when no prior widget data exists.
func Failed(reason string) []Line { return []Line{line("error", "⚠ "+reason)} }

// Stale renders a warning line below previously fetched widget data when a refresh fails.
func Stale(reason string) []Line { return []Line{line("warn", "⚠ Not refreshed. "+reason)} }

// Missing renders a warning row for a symbol without a quote.
func Missing(symbol, why string) []Line {
	return []Line{{{Text: symbol + " ", Role: "label", Bold: true}, {Text: why, Role: "warn"}}}
}

// Credit returns the CC BY 4.0 attribution line required by Open-Meteo.
func Credit() []Line { return []Line{line("muted", "Weather data by Open-Meteo.com, CC BY 4.0")} }

// From returns an attribution line listing unique quote sources in order of appearance.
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
