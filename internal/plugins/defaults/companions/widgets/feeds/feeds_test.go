package feeds

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// text joins widget lines into a newline-delimited string for test assertions.
func text(lines []Line) string {
	var out []string
	for _, l := range lines {
		var b strings.Builder
		for _, span := range l {
			b.WriteString(span.Text)
		}
		out = append(out, b.String())
	}
	return strings.Join(out, "\n")
}

// TestEachWidgetReadsItsService verifies feed parsing, formatting, and error classification for Open-Meteo, ipwho.is, Yahoo Finance, CNBC, Coinbase, Twelve Data, Finnhub, and Alpha Vantage.
func TestEachWidgetReadsItsService(t *testing.T) {
	place, err := ParsePlace([]byte(`{"results":[{"id":2988507,"name":"Paris","latitude":48.85341,"longitude":2.3488,"elevation":42.0,`+
		`"timezone":"Europe/Paris","country":"France","admin4":"Paris"}],"generationtime_ms":0.12040138}`), "Paris")
	if err != nil || place.Name != "Paris, France" || place.Zone != "Europe/Paris" || place.Latitude != 48.85341 {
		t.Fatalf("parsed place = %+v, err = %v", place, err)
	}
	if _, err := ParsePlace([]byte(`{"generationtime_ms":0.12052059}`), "Nowhereville"); err == nil ||
		err.Error() != "Location not found: Nowhereville." {
		t.Errorf("empty search returned error %v", err)
	} else if _, unknown := errors.AsType[Unknown](err); !unknown {
		t.Errorf("unknown place did not return Unknown error: %#v", err)
	}
	if _, err := ParsePlace([]byte(`<html>Bad gateway</html>`), "Paris"); err == nil {
		t.Error("expected error for non-JSON geocoding response")
	} else if _, unknown := errors.AsType[Unknown](err); unknown {
		t.Errorf("malformed response returned Unknown error: %v", err)
	}
	if query := ForecastQuery(place, false).Encode(); query != "current=temperature_2m%2Capparent_temperature%2Crelative_humidity_2m%2C"+
		"weather_code%2Cwind_speed_10m&latitude=48.8534&longitude=2.3488&timezone=Europe%2FParis" {
		t.Errorf("metric forecast query = %s", query)
	}
	if query := ForecastQuery(place, true); query.Get("temperature_unit") != "fahrenheit" || query.Get("wind_speed_unit") != "mph" {
		t.Errorf("imperial forecast query = %v", query)
	}
	weather, err := ParseWeather([]byte(`{"latitude":48.853382,"longitude":2.355208,"generationtime_ms":0.16939640045166016,`+
		`"current_units":{"time":"iso8601","interval":"seconds","temperature_2m":"°C","apparent_temperature":"°C",`+
		`"relative_humidity_2m":"%","weather_code":"wmo code","wind_speed_10m":"km/h"},`+
		`"current":{"time":"2026-12-01T20:00","interval":900,"temperature_2m":6.9,"apparent_temperature":4.3,`+
		`"relative_humidity_2m":90,"weather_code":3,"wind_speed_10m":9.9}}`), place.Name, false)
	if err != nil {
		t.Fatal(err)
	}
	cloud := []string{`             `, `     .--.    `, `  .-(    ).  `, ` (___.__)__) `, `             `}
	facts := []string{"Paris, France", "Overcast", "7°C, feels like 4°C", "wind 10 km/h", "humidity 90%"}
	var rows []string
	for i := range facts {
		rows = append(rows, cloud[i]+strings.Repeat(" ", artGap)+facts[i])
	}
	if got := text(weather.Lines(40)); got != strings.Join(rows, "\n") {
		t.Errorf("wide weather lines =\n%s", got)
	}
	if got := text(weather.Lines(24)); got != strings.Join(facts, "\n") {
		t.Errorf("narrow weather lines =\n%s", got)
	}
	if lines := weather.Lines(40); lines[0][1].Role != "label" || !lines[0][1].Bold || lines[3][0].Role != "muted" {
		t.Errorf("weather span styles = %+v", lines)
	}
	if credit := text(Credit()); credit != "Weather data by Open-Meteo.com, CC BY 4.0" {
		t.Errorf("Open-Meteo credit = %q", credit)
	}
	// Example Open-Meteo error payload (HTTP 400).
	if _, err := ParseWeather([]byte(`{"error": true, "reason": "Cannot initialize WeatherVariable from invalid String value tempeture_2m `+
		`for key hourly"}`), "x", false); err == nil || !strings.Contains(err.Error(), "Cannot initialize WeatherVariable") {
		t.Errorf("Open-Meteo error = %v", err)
	}
	if odd := (Weather{Code: 42}).Condition(); odd != "Weather code 42" {
		t.Errorf("unmapped weather code condition = %q", odd)
	}
	here, err := ParseLocated([]byte("{\n    \"success\": true,\n    \"country\": \"United States\",\n    \"city\": \"Port Townsend\",\n" +
		"    \"latitude\": 48.1174234,\n    \"longitude\": -122.7607109,\n    \"timezone\": {\n        \"id\": \"America/Los_Angeles\",\n" +
		"        \"abbr\": \"PST\",\n        \"is_dst\": false,\n        \"offset\": -28800,\n        \"utc\": \"-08:00\"\n    }\n}"))
	if err != nil || here.Name != "Port Townsend, United States" || here.Zone != "America/Los_Angeles" || here.Longitude != -122.7607109 {
		t.Errorf("parsed located place = %+v, err = %v", here, err)
	}
	if _, err := ParseLocated([]byte(`{"ip":"127.0.0.1","success":false,"message":"Reserved range"}`)); err == nil {
		t.Error("expected error when ipwho.is returns success=false")
	}

	coinbase, _ := SourceNamed(SourceCoinbase)
	yahoo, _ := SourceNamed(SourceYahoo)
	cnbc, _ := SourceNamed(SourceCNBC)
	var names []string
	for _, source := range Sources {
		names = append(names, source.Name)
	}
	if strings.Join(names, " ") != "coinbase twelvedata finnhub alphavantage yahoo cnbc" {
		t.Errorf("source order = %v", names)
	}
	// Verify terms flags and KeyAt URLs for all configured sources.
	for _, source := range Sources {
		forbidden := source.Name == SourceYahoo || source.Name == SourceCNBC
		keyed := source.Name == SourceTwelveData || source.Name == SourceFinnhub || source.Name == SourceAlphaVantage
		if source.Terms.Allowed == forbidden || source.Terms.Quoted == "" || !strings.HasPrefix(source.Terms.At, "https://") ||
			(source.KeyAt != "") != keyed {
			t.Errorf("%s terms=%+v KeyAt=%q", source.Name, source.Terms, source.KeyAt)
		}
	}
	if address := yahoo.Price("AAPL", "").URL; address != "https://query1.finance.yahoo.com/v8/finance/chart/AAPL?interval=5m&range=1d" {
		t.Errorf("Yahoo Finance URL = %s", address)
	}
	quote, err := yahoo.Read("AAPL", Answer{Status: 200, Body: []byte(`{"chart":{"result":[{"meta":{"currency":"USD","symbol":"AAPL",` +
		`"exchangeName":"NMS","fullExchangeName":"NasdaqGS","exchangeTimezoneName":"America/New_York","regularMarketPrice":350.46,` +
		`"chartPreviousClose":354.0,"previousClose":354.0},"indicators":{"quote":[{"open":[348.5199890136719,350.30999755859375,` +
		`351.0400085449219],"close":[350.3215026855469,351.0400085449219,350.7250061035156,350.9200134277344,350.36279296875,` +
		`350.32000732421875,350.4599914550781]}]}}],"error":null}}`)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := text(quote.Lines(30, true)); got != "AAPL 350.46 USD ▼3.54 -1.00%\n\n▁█▄▆▁▁▂" {
		t.Errorf("Yahoo Finance AAPL with sparkline = %q", got)
	}
	if got := text(quote.Lines(30, false)); got != "AAPL 350.46 USD ▼3.54 -1.00%" {
		t.Errorf("Yahoo Finance AAPL without sparkline = %q", got)
	}
	if lines := quote.Lines(30, true); lines[0][2].Role != "error" || lines[len(lines)-1][0].Role != "error" {
		t.Errorf("negative quote styles = %+v", lines)
	}
	quote, err = yahoo.Read("BTC-USD", Answer{Status: 200, Body: []byte(`{"chart":{"result":[{"meta":{"currency":"USD","symbol":"BTC-USD",` +
		`"exchangeName":"CCC","fullExchangeName":"CCC","regularMarketPrice":60790.0,"chartPreviousClose":59542.008,` +
		`"previousClose":59542.008},"indicators":{"quote":[{"close":[59339.55078125,59393.69921875,59471.94140625,60755.0,60838.609375,` +
		`60908.94921875,60851.48046875,60790.0]}]}}],"error":null}}`)}, nil)
	if got := text(quote.Lines(30, false)); err != nil || got != "BTC-USD 60790.00 USD ▲1247.99 +2.10%" || len(quote.Series) != 8 {
		t.Errorf("Yahoo Finance BTC-USD = %q, err = %v", got, err)
	}
	// Yahoo Finance returns 404 for unknown symbols.
	if _, err := yahoo.Read("ZZZZQQQX", Answer{Status: 404}, nil); err == nil || err.Error() != "Yahoo Finance returned no prices for ZZZZQQQX." {
		t.Errorf("Yahoo Finance 404 error = %v", err)
	} else if _, unknown := errors.AsType[Unknown](err); !unknown {
		t.Errorf("Yahoo Finance 404 did not return Unknown: %#v", err)
	}
	for _, status := range []int{401, 403, 429} {
		if _, err := yahoo.Read("AAPL", Answer{Status: status}, nil); err == nil {
			t.Errorf("expected error for HTTP %d", status)
		} else if _, refused := errors.AsType[Refused](err); !refused || !strings.Contains(err.Error(), "with /settings widgets.") {
			t.Errorf("HTTP %d error = %v", status, err)
		}
	}
	if _, err := yahoo.Read("AAPL", Answer{Status: 503}, nil); err == nil || strings.Contains(err.Error(), "denied access") {
		t.Errorf("HTTP 503 error = %v", err)
	} else if _, unknown := errors.AsType[Unknown](err); unknown {
		t.Errorf("HTTP 503 returned Unknown error: %v", err)
	}

	if spelled, ok := cnbc.Spell("BTC-USD"); !ok || spelled != "BTC.CM=" {
		t.Errorf("CNBC BTC-USD spelling = %q, ok = %v", spelled, ok)
	}
	if _, ok := cnbc.Spell("BTC-EUR"); ok {
		t.Error("expected CNBC to reject non-USD crypto pairs")
	}
	if address := cnbc.Price("BTC.CM=", "").URL; address != "https://quote.cnbc.com/quote-html-webservice/restQuote/symbolType/symbol?"+
		"symbols=BTC.CM%3D&requestMethod=itv&noform=1&partnerId=2&fund=1&exthrs=1&output=json" {
		t.Errorf("CNBC quote URL = %s", address)
	}
	if address := cnbc.Series("AAPL", "").URL; address != "https://ts-api.cnbc.com/harmony/app/charts/1D.json?symbol=AAPL" {
		t.Errorf("CNBC chart URL = %s", address)
	}
	chart := Answer{Status: 200, Body: []byte(`{"barData":{"priceBars":[{"open":"358.9000","high":"359.4143","low":"358.5600","close":"358.6500",` +
		`"volume":4164,"tradeTime":"20261130040000","tradeTimeinMills":1796029200000},` +
		`{"open":"358.5900","high":"359.3600","low":"358.5500","close":"358.8200",` +
		`"volume":8175,"tradeTime":"20261130040100","tradeTimeinMills":1796029260000},` +
		`{"open":"350.3400","high":"350.4900","low":"350.3000","close":"350.4000",` +
		`"volume":29372,"tradeTime":"20261201135600","tradeTimeinMills":1796151360000},` +
		`{"open":"350.4000","high":"350.4750","low":"350.4000","close":"350.4750",` +
		`"volume":15026,"tradeTime":"20261201135700","tradeTimeinMills":1796151420000},` +
		`{"open":"350.4800","high":"350.4800","low":"350.4000","close":"350.4400",` +
		`"volume":21364,"tradeTime":"20261201135800","tradeTimeinMills":1796151480000}` +
		`],"symbol":"AAPL.O","companyName":"Apple Inc.","exchange":{"id":385,"name":"NASDAQ",` +
		`"country":"US","display":"NSQ","timeZone":"EST","offset":-5,"exchangeCloseTime":"16:00:00",` +
		`"exchangeOpenTime":"09:30:00"}},"requestDetails":{"symbol":"AAPL","startTime":"20261129135900",` +
		`"endTime":"20261201135959","adjusted":"ADJUSTED"}}`)}
	// CNBC AAPL quote sample.
	quote, err = cnbc.Read("AAPL", Answer{Status: 200, Body: []byte(`{"FormattedQuoteResult":{"FormattedQuote":[{"symbol":"AAPL",` +
		`"symbolType":"symbol","code":0,"name":"Apple Inc.","last":"350.61","change":"-3.39","change_pct":"-0.96%",` +
		`"previous_day_closing":"354.00","currencyCode":"USD","ExtendedMktQuote":{"last":"350.90","change":"-3.10",` +
		`"change_pct":"-0.88%"}}]}}`)}, &chart)
	if got := text(quote.Lines(30, true)); err != nil || got != "AAPL 350.61 USD ▼3.39 -0.96%\n\n▁█▄" {
		t.Errorf("CNBC AAPL with chart = %q, err = %v", got, err)
	}
	// CNBC BTC.CM= quote sample.
	quote, err = cnbc.Read("BTC-USD", Answer{Status: 200, Body: []byte(`{"FormattedQuoteResult":{"FormattedQuote":[{"symbol":"BTC.CM=",` +
		`"code":0,"last":"60,735.14","change":"+2,603.67","change_pct":"+4.48%","previous_day_closing":"58,131.47",` +
		`"currencyCode":"USD","type":"INDEX"}]}}`)}, nil)
	if got := text(quote.Lines(30, true)); err != nil || got != "BTC-USD 60735.14 USD ▲2603.67 +4.48%" {
		t.Errorf("CNBC BTC-USD = %q, err = %v", got, err)
	}
	if _, err := cnbc.Read("ZZZZQQQX", Answer{Status: 200, Body: []byte(`{"FormattedQuoteResult":{"FormattedQuote":` +
		`[{"symbol":"ZZZZQQQX","code":1}]}}`)}, nil); err == nil || err.Error() != "CNBC returned no prices for ZZZZQQQX." {
		t.Errorf("CNBC unknown symbol error = %v", err)
	} else if _, unknown := errors.AsType[Unknown](err); !unknown {
		t.Errorf("CNBC unknown symbol did not return Unknown: %#v", err)
	}

	if _, ok := coinbase.Spell("AAPL"); ok {
		t.Error("expected Coinbase to reject stock symbols")
	}
	if coinbase.Price("BTC-USD", "").URL != "https://api.exchange.coinbase.com/products/BTC-USD/stats" ||
		coinbase.Series("BTC-USD", "").URL != "https://api.exchange.coinbase.com/products/BTC-USD/candles?granularity=300" {
		t.Errorf("Coinbase URLs = %s and %s", coinbase.Price("BTC-USD", "").URL, coinbase.Series("BTC-USD", "").URL)
	}
	candles := Answer{Status: 200, Body: []byte(`[[1796151300,60757.04,60855.99,60813.96,60777.76,13.00368757],` +
		`[1796151000,60804.14,60911.1,60819.99,60813.96,30.99504443],[1796046900,59026.51,59211.94,59151.69,59092.11,52.01974285],` +
		`[1796046600,59145.49,59259.99,59222.32,59151.7,18.17980663]]`)}
	quote, err = coinbase.Read("BTC-USD", Answer{Status: 200, Body: []byte(`{"open":"58013.15","high":"61435.11","low":"57776.64",` +
		`"last":"60736.36","volume":"12683.4096344"}`)}, &candles)
	if got := text(quote.Lines(30, true)); err != nil || got != "BTC-USD 60736.36 USD ▲2723.21 +4.69%\n\n█▁" {
		t.Errorf("Coinbase BTC-USD = %q, err = %v", got, err)
	}
	if _, err := coinbase.Read("ZZZQ-USD", Answer{Status: 404}, nil); err == nil || err.Error() != "Coinbase returned no prices for ZZZQ-USD." {
		t.Errorf("Coinbase 404 error = %v", err)
	}
	twelveData, _ := SourceNamed(SourceTwelveData)
	finnhubSource, _ := SourceNamed(SourceFinnhub)
	alphaVantage, _ := SourceNamed(SourceAlphaVantage)
	if ask := twelveData.Price("BTC/USD", "k"); ask.URL != "https://api.twelvedata.com/quote?symbol=BTC%2FUSD" ||
		ask.Header["Authorization"] != "apikey k" {
		t.Errorf("Twelve Data Ask = %+v", ask)
	}
	if spelled, ok := twelveData.Spell("BTC-USD"); !ok || spelled != "BTC/USD" {
		t.Errorf("Twelve Data BTC-USD spelling = %q", spelled)
	}
	// Twelve Data AAPL quote and 5-minute series sample.
	quote, err = twelveData.Read("AAPL", Answer{Status: 200, Body: []byte(`{"symbol":"AAPL","name":"Apple Inc.","exchange":"NASDAQ",` +
		`"mic_code":"XNGS","currency":"USD","datetime":"2026-12-01","close":"350.76","previous_close":"354","is_market_open":true,` +
		`"change":"-3.24000","percent_change":"-0.91525424"}`)},
		&Answer{Status: 200, Body: []byte(`{"meta":{"symbol":"AAPL","interval":"5min","currency":"USD","exchange_timezone":` +
			`"America/New_York","exchange":"NASDAQ","mic_code":"XNGS","type":"Common Stock"},"values":[{"datetime":"2026-12-01 14:15:00",` +
			`"open":"350.59","high":"350.76","low":"350.46","close":"350.76","volume":"5297"},{"datetime":"2026-12-01 14:10:00",` +
			`"open":"350.66","high":"350.725","low":"350.48","close":"350.56","volume":"7122"},{"datetime":"2026-11-30 14:20:00",` +
			`"high":"355.4","low":"355.01","close":"355.040009","volume":"160445"}],"status":"ok"}`)})
	if got := text(quote.Lines(30, true)); err != nil || got != "AAPL 350.76 USD ▼3.24 -0.92%\n\n▁█" {
		t.Errorf("Twelve Data AAPL = %q, err = %v", got, err)
	}
	// Twelve Data error codes: 401 (bad key), 429 (rate limit), 404 (not found).
	if _, err := twelveData.Read("AAPL", Answer{Status: 401}, nil); err == nil {
		t.Error("expected error for Twelve Data 401")
	} else if _, wrong := errors.AsType[BadKey](err); !wrong {
		t.Errorf("Twelve Data 401 did not return BadKey: %#v", err)
	}
	if _, err := twelveData.Read("AAPL", Answer{Status: 429}, nil); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Errorf("Twelve Data 429 error = %v", err)
	} else if _, refused := errors.AsType[Refused](err); !refused {
		t.Errorf("Twelve Data 429 did not return Refused: %#v", err)
	}
	if _, err := twelveData.Read("ZZZZQQQX", Answer{Status: 404}, nil); err == nil {
		t.Error("expected error for Twelve Data 404")
	} else if _, unknown := errors.AsType[Unknown](err); !unknown {
		t.Errorf("Twelve Data 404 did not return Unknown: %#v", err)
	}
	if ask := finnhubSource.Price("AAPL", "k"); ask.URL != "https://finnhub.io/api/v1/quote?symbol=AAPL" || ask.Header["X-Finnhub-Token"] != "k" {
		t.Errorf("Finnhub Ask = %+v", ask)
	}
	if _, ok := finnhubSource.Spell("BTC-USD"); ok || finnhubSource.Series != nil {
		t.Error("expected Finnhub to reject crypto pairs and omit series")
	}
	// Finnhub quote sample.
	quote, err = finnhubSource.Read("AAPL", Answer{Status: 200, Body: []byte(`{ "c": 261.74, "h": 263.31, "l": 260.68, "o": 261.07, ` +
		`"pc": 259.45, "t": 1582641000 }`)}, nil)
	if got := text(quote.Lines(30, true)); err != nil || got != "AAPL 261.74 USD ▲2.29 +0.88%" {
		t.Errorf("Finnhub AAPL = %q, err = %v", got, err)
	}
	if _, err := finnhubSource.Read("AAPL", Answer{Status: 401}, nil); err == nil {
		t.Error("expected error for Finnhub 401")
	} else if _, wrong := errors.AsType[BadKey](err); !wrong {
		t.Errorf("Finnhub 401 did not return BadKey: %#v", err)
	}
	if _, err := finnhubSource.Read("AAPL", Answer{Status: 429}, nil); err == nil {
		t.Error("expected error for Finnhub 429")
	} else if _, refused := errors.AsType[Refused](err); !refused {
		t.Errorf("Finnhub 429 did not return Refused: %#v", err)
	}
	if ask := alphaVantage.Price("IBM", "demo"); ask.URL != "https://www.alphavantage.co/query?function=GLOBAL_QUOTE&symbol=IBM&apikey=demo" {
		t.Errorf("Alpha Vantage URL = %s", ask.URL)
	}
	// Alpha Vantage IBM quote sample.
	quote, err = alphaVantage.Read("IBM", Answer{Status: 200, Body: []byte(`{ "Global Quote": {"01. symbol": "IBM", "02. open": "247.0000", ` +
		`"03. high": "248.7100", "04. low": "245.0500", "05. price": "245.2400", "06. volume": "9357782", "07. latest trading day": ` +
		`"2026-11-30", "08. previous close": "248.0800", "09. change": "-2.8400", "10. change percent": "-1.1448%"} }`)}, nil)
	if got := text(quote.Lines(30, true)); err != nil || got != "IBM 245.24 ▼2.84 -1.14%" {
		t.Errorf("Alpha Vantage IBM = %q, err = %v", got, err)
	}
	if _, err := alphaVantage.Read("IBM", Answer{Status: 200, Body: []byte(`{"Error Message": "the parameter apikey is invalid or missing. ` +
		`Please claim your free API key on (https://www"}`)}, nil); err == nil {
		t.Error("expected BadKey for missing Alpha Vantage API key")
	} else if _, wrong := errors.AsType[BadKey](err); !wrong {
		t.Errorf("Alpha Vantage missing key did not return BadKey: %#v", err)
	}
	if _, err := alphaVantage.Read("ZZZZQQQX", Answer{Status: 200, Body: []byte(`{"Information": "The **demo** API key is for demo ` +
		`purposes only. Please claim your free API key at (https://www.alphavantage.co/support/#api-key) to explore our full API ` +
		`offerings. It takes fewer than 20 seconds."}`)}, nil); err == nil {
		t.Error("expected Refused for Alpha Vantage demo key rejection")
	} else if _, refused := errors.AsType[Refused](err); !refused {
		t.Errorf("Alpha Vantage demo key rejection did not return Refused: %#v", err)
	}
	// Verify Keep cache duration calculation for 20 symbols and 1 symbol.
	for _, kept := range []struct {
		source  Source
		symbols int
		want    time.Duration
	}{{twelveData, 20, 72 * time.Minute}, {twelveData, 1, 3*time.Minute + 36*time.Second}, {alphaVantage, 20, 19*time.Hour + 12*time.Minute},
		{alphaVantage, 1, 57*time.Minute + 36*time.Second}, {finnhubSource, 20, time.Second}, {coinbase, 20, 0}} {
		if got := Keep(kept.source.Budget, kept.source.Calls(), kept.symbols); got != kept.want {
			t.Errorf("Keep(%s, %d) = %s, want %s", kept.source.Name, kept.symbols, got, kept.want)
		}
	}
	if got := Customer(Forecast+"?latitude=48.8534", "k"); got != "https://customer-api.open-meteo.com/v1/forecast?apikey=k&latitude=48.8534" {
		t.Errorf("Customer with key = %s", got)
	}
	if got := Customer(Forecast+"?latitude=48.8534", ""); got != Forecast+"?latitude=48.8534" {
		t.Errorf("Customer without key = %s", got)
	}
	if missing := Missing("AAPL", "AAPL requires an API key."); text(missing) != "AAPL AAPL requires an API key." || missing[0][1].Role != "warn" {
		t.Errorf("Missing line = %+v", missing)
	}
	if from := text(From([]Quote{{Source: "Coinbase"}, {Source: "Yahoo Finance"}, {Source: "Coinbase"}})); from != "From Coinbase, Yahoo Finance" {
		t.Errorf("From line = %q", from)
	}

	if spark := Sparkline([]float64{1, 2, 3, 4, 5, 6, 7, 8}, 4); spark != "▁▃▅█" {
		t.Errorf("sampled sparkline = %q", spark)
	}
	if flat := Sparkline([]float64{3, 3, 3}, 8); flat != "▁▁▁" {
		t.Errorf("flat sparkline = %q", flat)
	}
	if failed := text(Failed("Open-Meteo did not respond.")); failed != "⚠ Open-Meteo did not respond." {
		t.Errorf("Failed line = %q", failed)
	}
	if stale := Stale("Open-Meteo did not respond."); stale[0][0].Role != "warn" || text(stale) != "⚠ Not refreshed. Open-Meteo did not respond." {
		t.Errorf("Stale line = %+v", stale)
	}
}
