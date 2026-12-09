package feeds

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// The lines as text: each line's spans joined, one line per row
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

// The answers from the services the widgets ask, each as fetched on 2026-12-01 at the address the widget asks (the log of item 133 quotes
// them), trimmed in the middle and never written again: Open-Meteo and ipwho.is for the weather, Yahoo Finance, CNBC and Coinbase for the
// ticker. Each is read into what the widget shows, and each refusal into the reason it gives, a symbol nobody knows told from a service
// that turns icebath away
func TestEachWidgetReadsItsService(t *testing.T) {
	place, err := ParsePlace([]byte(`{"results":[{"id":2988507,"name":"Paris","latitude":48.85341,"longitude":2.3488,"elevation":42.0,`+
		`"timezone":"Europe/Paris","country":"France","admin4":"Paris"}],"generationtime_ms":0.12040138}`), "Paris")
	if err != nil || place.Name != "Paris, France" || place.Zone != "Europe/Paris" || place.Latitude != 48.85341 {
		t.Fatalf("the place read is %+v, %v", place, err)
	}
	if _, err := ParsePlace([]byte(`{"generationtime_ms":0.12052059}`), "Nowhereville"); err == nil ||
		err.Error() != "No place is called Nowhereville." {
		t.Errorf("a search that found nothing says %v", err)
	} else if _, unknown := errors.AsType[Unknown](err); !unknown {
		t.Errorf("a place nobody knows came back as a service failure: %#v", err)
	}
	if _, err := ParsePlace([]byte(`<html>Bad gateway</html>`), "Paris"); err == nil {
		t.Error("an answer that is not JSON was read as a place")
	} else if _, unknown := errors.AsType[Unknown](err); unknown {
		t.Errorf("a broken answer came back as a place nobody knows: %v", err)
	}
	if query := ForecastQuery(place, false).Encode(); query != "current=temperature_2m%2Capparent_temperature%2Crelative_humidity_2m%2C"+
		"weather_code%2Cwind_speed_10m&latitude=48.8534&longitude=2.3488&timezone=Europe%2FParis" {
		t.Errorf("the forecast asked is %s", query)
	}
	if query := ForecastQuery(place, true); query.Get("temperature_unit") != "fahrenheit" || query.Get("wind_speed_unit") != "mph" {
		t.Errorf("the forecast in imperial units is asked as %v", query)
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
		t.Errorf("the weather shows\n%s", got)
	}
	if got := text(weather.Lines(24)); got != strings.Join(facts, "\n") {
		t.Errorf("the weather in a narrow widget shows\n%s", got)
	}
	if lines := weather.Lines(40); lines[0][1].Role != "label" || !lines[0][1].Bold || lines[3][0].Role != "muted" {
		t.Errorf("the weather is drawn as %+v", lines)
	}
	if credit := text(Credit()); credit != "Weather data by Open-Meteo.com, CC BY 4.0" {
		t.Errorf("Open-Meteo is credited as %q", credit)
	}
	// Assembled: Open-Meteo's own example of an error, its two fields as https://open-meteo.com/en/docs quotes them, which it answers with 400
	if _, err := ParseWeather([]byte(`{"error": true, "reason": "Cannot initialize WeatherVariable from invalid String value tempeture_2m `+
		`for key hourly"}`), "x", false); err == nil || !strings.Contains(err.Error(), "Cannot initialize WeatherVariable") {
		t.Errorf("an Open-Meteo refusal says %v", err)
	}
	if odd := (Weather{Code: 42}).Condition(); odd != "Weather code 42" {
		t.Errorf("a code alpha has no words for reads %q", odd)
	}
	here, err := ParseLocated([]byte("{\n    \"success\": true,\n    \"country\": \"United States\",\n    \"city\": \"Port Townsend\",\n" +
		"    \"latitude\": 48.1174234,\n    \"longitude\": -122.7607109,\n    \"timezone\": {\n        \"id\": \"America/Los_Angeles\",\n" +
		"        \"abbr\": \"PST\",\n        \"is_dst\": false,\n        \"offset\": -28800,\n        \"utc\": \"-08:00\"\n    }\n}"))
	if err != nil || here.Name != "Port Townsend, United States" || here.Zone != "America/Los_Angeles" || here.Longitude != -122.7607109 {
		t.Errorf("the place by address is %+v, %v", here, err)
	}
	if _, err := ParseLocated([]byte(`{"ip":"127.0.0.1","success":false,"message":"Reserved range"}`)); err == nil {
		t.Error("an address ipwho.is does not know was read as a place")
	}

	coinbase, _ := SourceNamed(SourceCoinbase)
	yahoo, _ := SourceNamed(SourceYahoo)
	cnbc, _ := SourceNamed(SourceCNBC)
	var names []string
	for _, source := range Sources {
		names = append(names, source.Name)
	}
	if strings.Join(names, " ") != "coinbase twelvedata finnhub alphavantage yahoo cnbc" {
		t.Errorf("the sources are asked in the order %v", names)
	}
	// Only the sources with terms that allow a program are asked unless the user switches one on. Each source with a key says where to get
	// the key
	for _, source := range Sources {
		forbidden := source.Name == SourceYahoo || source.Name == SourceCNBC
		keyed := source.Name == SourceTwelveData || source.Name == SourceFinnhub || source.Name == SourceAlphaVantage
		if source.Terms.Allowed == forbidden || source.Terms.Quoted == "" || !strings.HasPrefix(source.Terms.At, "https://") ||
			(source.KeyAt != "") != keyed {
			t.Errorf("%s has the terms %+v and the key address %q", source.Name, source.Terms, source.KeyAt)
		}
	}
	if address := yahoo.Price("AAPL", "").URL; address != "https://query1.finance.yahoo.com/v8/finance/chart/AAPL?interval=5m&range=1d" {
		t.Errorf("Yahoo Finance is asked at %s", address)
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
		t.Errorf("Yahoo Finance's AAPL shows %q", got)
	}
	if got := text(quote.Lines(30, false)); got != "AAPL 350.46 USD ▼3.54 -1.00%" {
		t.Errorf("the ticker with no room for the sparkline shows %q", got)
	}
	if lines := quote.Lines(30, true); lines[0][2].Role != "error" || lines[len(lines)-1][0].Role != "error" {
		t.Errorf("a fall shows %+v", lines)
	}
	quote, err = yahoo.Read("BTC-USD", Answer{Status: 200, Body: []byte(`{"chart":{"result":[{"meta":{"currency":"USD","symbol":"BTC-USD",` +
		`"exchangeName":"CCC","fullExchangeName":"CCC","regularMarketPrice":60790.0,"chartPreviousClose":59542.008,` +
		`"previousClose":59542.008},"indicators":{"quote":[{"close":[59339.55078125,59393.69921875,59471.94140625,60755.0,60838.609375,` +
		`60908.94921875,60851.48046875,60790.0]}]}}],"error":null}}`)}, nil)
	if got := text(quote.Lines(30, false)); err != nil || got != "BTC-USD 60790.00 USD ▲1247.99 +2.10%" || len(quote.Series) != 8 {
		t.Errorf("Yahoo Finance's BTC-USD shows %q, %v", got, err)
	}
	// For a symbol that does not exist, Yahoo Finance answered 404
	if _, err := yahoo.Read("ZZZZQQQX", Answer{Status: 404}, nil); err == nil || err.Error() != "Yahoo Finance has no prices for ZZZZQQQX." {
		t.Errorf("a symbol Yahoo Finance does not know says %v", err)
	} else if _, unknown := errors.AsType[Unknown](err); !unknown {
		t.Errorf("a symbol nobody knows came back as a service failure: %#v", err)
	}
	for _, status := range []int{401, 403, 429} {
		if _, err := yahoo.Read("AAPL", Answer{Status: status}, nil); err == nil {
			t.Errorf("a %d was read as prices", status)
		} else if _, turned := errors.AsType[Refused](err); !turned || !strings.Contains(err.Error(), "in /settings, under Widgets.") {
			t.Errorf("a %d says %v", status, err)
		}
	}
	if _, err := yahoo.Read("AAPL", Answer{Status: 503}, nil); err == nil || strings.Contains(err.Error(), "refused icebath") {
		t.Errorf("a service failure says %v", err)
	} else if _, unknown := errors.AsType[Unknown](err); unknown {
		t.Errorf("a service failure came back as a symbol nobody knows: %v", err)
	}

	if spelled, ok := cnbc.Spell("BTC-USD"); !ok || spelled != "BTC.CM=" {
		t.Errorf("CNBC spells BTC-USD %q, %v", spelled, ok)
	}
	if _, ok := cnbc.Spell("BTC-EUR"); ok {
		t.Error("CNBC was taken to have a pair paid in euros")
	}
	if address := cnbc.Price("BTC.CM=", "").URL; address != "https://quote.cnbc.com/quote-html-webservice/restQuote/symbolType/symbol?"+
		"symbols=BTC.CM%3D&requestMethod=itv&noform=1&partnerId=2&fund=1&exthrs=1&output=json" {
		t.Errorf("CNBC is asked at %s", address)
	}
	if address := cnbc.Series("AAPL", "").URL; address != "https://ts-api.cnbc.com/harmony/app/charts/1D.json?symbol=AAPL" {
		t.Errorf("CNBC's chart is asked at %s", address)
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
	// Assembled: CNBC's quote of AAPL, its fields as each was quoted from the answer, joined in this order with the rest left out
	quote, err = cnbc.Read("AAPL", Answer{Status: 200, Body: []byte(`{"FormattedQuoteResult":{"FormattedQuote":[{"symbol":"AAPL",` +
		`"symbolType":"symbol","code":0,"name":"Apple Inc.","last":"350.61","change":"-3.39","change_pct":"-0.96%",` +
		`"previous_day_closing":"354.00","currencyCode":"USD","ExtendedMktQuote":{"last":"350.90","change":"-3.10",` +
		`"change_pct":"-0.88%"}}]}}`)}, &chart)
	if got := text(quote.Lines(30, true)); err != nil || got != "AAPL 350.61 USD ▼3.39 -0.96%\n\n▁█▄" {
		t.Errorf("CNBC's AAPL with the day of its chart shows %q, %v", got, err)
	}
	// Assembled: CNBC's quote of BTC.CM=, asked beside MSFT, its fields as each was quoted from the answer, joined in this order
	quote, err = cnbc.Read("BTC-USD", Answer{Status: 200, Body: []byte(`{"FormattedQuoteResult":{"FormattedQuote":[{"symbol":"BTC.CM=",` +
		`"code":0,"last":"60,735.14","change":"+2,603.67","change_pct":"+4.48%","previous_day_closing":"58,131.47",` +
		`"currencyCode":"USD","type":"INDEX"}]}}`)}, nil)
	if got := text(quote.Lines(30, true)); err != nil || got != "BTC-USD 60735.14 USD ▲2603.67 +4.48%" {
		t.Errorf("CNBC's bitcoin with commas between the thousands shows %q, %v", got, err)
	}
	if _, err := cnbc.Read("ZZZZQQQX", Answer{Status: 200, Body: []byte(`{"FormattedQuoteResult":{"FormattedQuote":` +
		`[{"symbol":"ZZZZQQQX","code":1}]}}`)}, nil); err == nil || err.Error() != "CNBC has no prices for ZZZZQQQX." {
		t.Errorf("a symbol CNBC does not know says %v", err)
	} else if _, unknown := errors.AsType[Unknown](err); !unknown {
		t.Errorf("a symbol CNBC does not know came back as a failure: %#v", err)
	}

	if _, ok := coinbase.Spell("AAPL"); ok {
		t.Error("Coinbase was taken to trade a stock")
	}
	if coinbase.Price("BTC-USD", "").URL != "https://api.exchange.coinbase.com/products/BTC-USD/stats" ||
		coinbase.Series("BTC-USD", "").URL != "https://api.exchange.coinbase.com/products/BTC-USD/candles?granularity=300" {
		t.Errorf("Coinbase is asked at %s and %s", coinbase.Price("BTC-USD", "").URL, coinbase.Series("BTC-USD", "").URL)
	}
	candles := Answer{Status: 200, Body: []byte(`[[1796151300,60757.04,60855.99,60813.96,60777.76,13.00368757],` +
		`[1796151000,60804.14,60911.1,60819.99,60813.96,30.99504443],[1796046900,59026.51,59211.94,59151.69,59092.11,52.01974285],` +
		`[1796046600,59145.49,59259.99,59222.32,59151.7,18.17980663]]`)}
	quote, err = coinbase.Read("BTC-USD", Answer{Status: 200, Body: []byte(`{"open":"58013.15","high":"61435.11","low":"57776.64",` +
		`"last":"60736.36","volume":"12683.4096344"}`)}, &candles)
	if got := text(quote.Lines(30, true)); err != nil || got != "BTC-USD 60736.36 USD ▲2723.21 +4.69%\n\n█▁" {
		t.Errorf("Coinbase's BTC-USD, drawn from the last day's candles only, shows %q, %v", got, err)
	}
	// Coinbase answered 404 for a market it does not trade
	if _, err := coinbase.Read("ZZZQ-USD", Answer{Status: 404}, nil); err == nil || err.Error() != "Coinbase has no prices for ZZZQ-USD." {
		t.Errorf("a market Coinbase does not trade says %v", err)
	}
	twelveData, _ := SourceNamed(SourceTwelveData)
	finnhubSource, _ := SourceNamed(SourceFinnhub)
	alphaVantage, _ := SourceNamed(SourceAlphaVantage)
	if ask := twelveData.Price("BTC/USD", "k"); ask.URL != "https://api.twelvedata.com/quote?symbol=BTC%2FUSD" ||
		ask.Header["Authorization"] != "apikey k" {
		t.Errorf("Twelve Data is asked %+v", ask)
	}
	if spelled, ok := twelveData.Spell("BTC-USD"); !ok || spelled != "BTC/USD" {
		t.Errorf("Twelve Data spells BTC-USD %q", spelled)
	}
	// Assembled: Twelve Data's quote for AAPL, fetched with its demo key from https://api.twelvedata.com/quote?symbol=AAPL&apikey=demo. Its
	// first fields appear in full and the rest are quoted field by field
	quote, err = twelveData.Read("AAPL", Answer{Status: 200, Body: []byte(`{"symbol":"AAPL","name":"Apple Inc.","exchange":"NASDAQ",` +
		`"mic_code":"XNGS","currency":"USD","datetime":"2026-12-01","close":"350.76","previous_close":"354","is_market_open":true,` +
		`"change":"-3.24000","percent_change":"-0.91525424"}`)},
		// Assembled: Twelve Data's five-minute series, fetched with its demo key from https://api.twelvedata.com/time_series?symbol=AAPL&
		// interval=5min&outputsize=78&apikey=demo. The meta and the first two values appear in full, and the last value is quoted without
		// its open field
		&Answer{Status: 200, Body: []byte(`{"meta":{"symbol":"AAPL","interval":"5min","currency":"USD","exchange_timezone":` +
			`"America/New_York","exchange":"NASDAQ","mic_code":"XNGS","type":"Common Stock"},"values":[{"datetime":"2026-12-01 14:15:00",` +
			`"open":"350.59","high":"350.76","low":"350.46","close":"350.76","volume":"5297"},{"datetime":"2026-12-01 14:10:00",` +
			`"open":"350.66","high":"350.725","low":"350.48","close":"350.56","volume":"7122"},{"datetime":"2026-11-30 14:20:00",` +
			`"high":"355.4","low":"355.01","close":"355.040009","volume":"160445"}],"status":"ok"}`)})
	if got := text(quote.Lines(30, true)); err != nil || got != "AAPL 350.76 USD ▼3.24 -0.92%\n\n▁█" {
		t.Errorf("Twelve Data's AAPL with the day of its series shows %q, %v", got, err)
	}
	// To a key it does not take, and to its demo key outside its symbols, Twelve Data answered 401. Its documentation lists 429 for an
	// allowance spent and 404 for data it can't find
	if _, err := twelveData.Read("AAPL", Answer{Status: 401}, nil); err == nil {
		t.Error("a key Twelve Data does not take was read as prices")
	} else if _, wrong := errors.AsType[BadKey](err); !wrong {
		t.Errorf("a key Twelve Data does not take says %#v", err)
	}
	if _, err := twelveData.Read("AAPL", Answer{Status: 429}, nil); err == nil || !strings.Contains(err.Error(), "allowance") {
		t.Errorf("an allowance spent says %v", err)
	} else if _, turned := errors.AsType[Refused](err); !turned {
		t.Errorf("an allowance spent came back as %#v", err)
	}
	if _, err := twelveData.Read("ZZZZQQQX", Answer{Status: 404}, nil); err == nil {
		t.Error("data Twelve Data can't find was read as prices")
	} else if _, unknown := errors.AsType[Unknown](err); !unknown {
		t.Errorf("data Twelve Data can't find says %#v", err)
	}
	if ask := finnhubSource.Price("AAPL", "k"); ask.URL != "https://finnhub.io/api/v1/quote?symbol=AAPL" || ask.Header["X-Finnhub-Token"] != "k" {
		t.Errorf("Finnhub is asked %+v", ask)
	}
	if _, ok := finnhubSource.Spell("BTC-USD"); ok || finnhubSource.Series != nil {
		t.Error("Finnhub was taken to give crypto pairs or the day's prices, which its free plan does not")
	}
	// Finnhub's own example quote from https://finnhub.io/static/swagger.json, since no Finnhub key was available to fetch a real quote
	quote, err = finnhubSource.Read("AAPL", Answer{Status: 200, Body: []byte(`{ "c": 261.74, "h": 263.31, "l": 260.68, "o": 261.07, ` +
		`"pc": 259.45, "t": 1582641000 }`)}, nil)
	if got := text(quote.Lines(30, true)); err != nil || got != "AAPL 261.74 USD ▲2.29 +0.88%" {
		t.Errorf("Finnhub's quote shows %q, %v", got, err)
	}
	// Finnhub answered 401 to a key it does not take. Its documentation says "If your limit is exceeded, you will receive a response with
	// status code 429."
	if _, err := finnhubSource.Read("AAPL", Answer{Status: 401}, nil); err == nil {
		t.Error("a key Finnhub does not take was read as prices")
	} else if _, wrong := errors.AsType[BadKey](err); !wrong {
		t.Errorf("a key Finnhub does not take says %#v", err)
	}
	if _, err := finnhubSource.Read("AAPL", Answer{Status: 429}, nil); err == nil {
		t.Error("a limit exceeded was read as prices")
	} else if _, turned := errors.AsType[Refused](err); !turned {
		t.Errorf("an exceeded Finnhub limit says %#v", err)
	}
	if ask := alphaVantage.Price("IBM", "demo"); ask.URL != "https://www.alphavantage.co/query?function=GLOBAL_QUOTE&symbol=IBM&apikey=demo" {
		t.Errorf("Alpha Vantage is asked at %s", ask.URL)
	}
	// Assembled: Alpha Vantage's GLOBAL_QUOTE for IBM, fetched with its demo key from the example address in its documentation. The fields
	// are quoted with the spaces between them collapsed
	quote, err = alphaVantage.Read("IBM", Answer{Status: 200, Body: []byte(`{ "Global Quote": {"01. symbol": "IBM", "02. open": "247.0000", ` +
		`"03. high": "248.7100", "04. low": "245.0500", "05. price": "245.2400", "06. volume": "9357782", "07. latest trading day": ` +
		`"2026-11-30", "08. previous close": "248.0800", "09. change": "-2.8400", "10. change percent": "-1.1448%"} }`)}, nil)
	if got := text(quote.Lines(30, true)); err != nil || got != "IBM 245.24 ▼2.84 -1.14%" {
		t.Errorf("Alpha Vantage's quote shows %q, %v", got, err)
	}
	// The answer Alpha Vantage gives when asked with no key, cut after 90 characters of its message
	if _, err := alphaVantage.Read("IBM", Answer{Status: 200, Body: []byte(`{"Error Message": "the parameter apikey is invalid or missing. ` +
		`Please claim your free API key on (https://www"}`)}, nil); err == nil {
		t.Error("a key Alpha Vantage does not take was read as prices")
	} else if _, wrong := errors.AsType[BadKey](err); !wrong {
		t.Errorf("a key Alpha Vantage does not take says %#v", err)
	}
	// Assembled: the answer to Alpha Vantage's demo key for a symbol other than IBM, with its three sentences as quoted
	if _, err := alphaVantage.Read("ZZZZQQQX", Answer{Status: 200, Body: []byte(`{"Information": "The **demo** API key is for demo ` +
		`purposes only. Please claim your free API key at (https://www.alphavantage.co/support/#api-key) to explore our full API ` +
		`offerings. It takes fewer than 20 seconds."}`)}, nil); err == nil {
		t.Error("the demo key's refusal was read as prices")
	} else if _, turned := errors.AsType[Refused](err); !turned {
		t.Errorf("the demo key's refusal says %#v", err)
	}
	// How long each source keeps an answer so that a day of refreshes stays within its free plan, for twenty symbols and for one
	for _, kept := range []struct {
		source  Source
		symbols int
		want    time.Duration
	}{{twelveData, 20, 72 * time.Minute}, {twelveData, 1, 3*time.Minute + 36*time.Second}, {alphaVantage, 20, 19*time.Hour + 12*time.Minute},
		{alphaVantage, 1, 57*time.Minute + 36*time.Second}, {finnhubSource, 20, time.Second}, {coinbase, 20, 0}} {
		if got := Keep(kept.source.Budget, kept.source.Calls(), kept.symbols); got != kept.want {
			t.Errorf("%s for %d symbols keeps an answer %s, want %s", kept.source.Name, kept.symbols, got, kept.want)
		}
	}
	if got := Customer(Forecast+"?latitude=48.8534", "k"); got != "https://customer-api.open-meteo.com/v1/forecast?apikey=k&latitude=48.8534" {
		t.Errorf("Open-Meteo is asked as a customer at %s", got)
	}
	if got := Customer(Forecast+"?latitude=48.8534", ""); got != Forecast+"?latitude=48.8534" {
		t.Errorf("Open-Meteo is asked with no key at %s", got)
	}
	if missing := Missing("AAPL", "AAPL prices need a key."); text(missing) != "AAPL AAPL prices need a key." || missing[0][1].Role != "warn" {
		t.Errorf("a symbol with no price shows %+v", missing)
	}
	if from := text(From([]Quote{{Source: "Coinbase"}, {Source: "Yahoo Finance"}, {Source: "Coinbase"}})); from != "From Coinbase, Yahoo Finance" {
		t.Errorf("the sources are named %q", from)
	}

	if spark := Sparkline([]float64{1, 2, 3, 4, 5, 6, 7, 8}, 4); spark != "▁▃▅█" {
		t.Errorf("a series of eight in four columns shows %q", spark)
	}
	if flat := Sparkline([]float64{3, 3, 3}, 8); flat != "▁▁▁" {
		t.Errorf("a flat series shows %q", flat)
	}
	if failed := text(Failed("Open-Meteo did not answer.")); failed != "⚠ Open-Meteo did not answer." {
		t.Errorf("a failure shows %q", failed)
	}
	if stale := Stale("Open-Meteo did not answer."); stale[0][0].Role != "warn" || text(stale) != "⚠ Not refreshed. Open-Meteo did not answer." {
		t.Errorf("a stale reading shows %+v", stale)
	}
}
