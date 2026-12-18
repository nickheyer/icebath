package feeds

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Source describes a ticker price provider, its terms, rate limits, request builders, and response parser.
type Source struct {
	Name, Title string
	// About describes coverage and requirements for Ticker sources settings.
	About string
	Terms Terms
	// KeyAt is the URL to obtain an API key, or empty if no key is required.
	KeyAt  string
	Budget Budget
	// Spell converts a ticker symbol to the provider's format, returning false if unsupported.
	Spell func(symbol string) (string, bool)
	// Price and Series build requests for the current quote and optional intraday series.
	Price, Series func(spelled, key string) Ask
	// SeriesEvery is the minimum interval between intraday series fetches.
	SeriesEvery time.Duration
	// Read parses quote and optional series responses into a Quote.
	Read func(symbol string, price Answer, series *Answer) (Quote, error)
}

// Terms records whether automated queries are allowed and quotes the source's terms of service.
type Terms struct {
	Allowed bool
	Quoted  string
	At      string
}

// Budget defines a source's free-tier per-minute and per-day call limits (0 means unlimited).
type Budget struct {
	PerMinute, PerDay int
}

// Ask describes an HTTP GET request URL and optional headers.
type Ask struct {
	URL    string
	Header map[string]string
}

// Calls returns the number of HTTP requests per symbol refresh (1 or 2).
func (s Source) Calls() int {
	if s.Series != nil {
		return 2
	}
	return 1
}

// Keep calculates the minimum cache TTL per symbol to stay within budget across a full day.
func Keep(budget Budget, calls, symbols int) time.Duration {
	n := time.Duration(calls * symbols)
	var keep time.Duration
	if budget.PerMinute > 0 {
		keep = max(keep, n*time.Minute/time.Duration(budget.PerMinute))
	}
	if budget.PerDay > 0 {
		keep = max(keep, n*24*time.Hour/time.Duration(budget.PerDay))
	}
	return keep.Round(time.Second)
}

// Ticker source identifiers used in settings.
const (
	SourceCoinbase     = "coinbase"
	SourceTwelveData   = "twelvedata"
	SourceFinnhub      = "finnhub"
	SourceAlphaVantage = "alphavantage"
	SourceYahoo        = "yahoo"
	SourceCNBC         = "cnbc"
)

// Sources lists ticker providers in default priority order.
var Sources = []Source{
	{Name: SourceCoinbase, Title: "Coinbase", About: "Crypto pairs such as BTC-USD, public market data",
		Terms: Terms{Allowed: true, Quoted: "Market Data APIs provide market data and are public.",
			At: "https://docs.cdp.coinbase.com/exchange/docs/rest-rate-limits"},
		Spell: pair, Price: func(product, _ string) Ask { return Ask{URL: coinbase + url.PathEscape(product) + "/stats"} },
		Series: func(product, _ string) Ask {
			return Ask{URL: coinbase + url.PathEscape(product) + "/candles?granularity=300"}
		},
		SeriesEvery: 5 * time.Minute, Read: readCoinbase},
	{Name: SourceTwelveData, Title: "Twelve Data", About: "US stocks, funds, currencies, and crypto via free API key",
		Terms: Terms{Allowed: true, Quoted: "licensed for personal or internal use", At: "https://twelvedata.com/pricing"},
		KeyAt: "https://twelvedata.com/pricing", Budget: Budget{PerMinute: 8, PerDay: 800},
		Spell: slashed, Price: func(symbol, key string) Ask {
			return Ask{URL: twelve + "quote?symbol=" + url.QueryEscape(symbol), Header: map[string]string{"Authorization": "apikey " + key}}
		}, Series: func(symbol, key string) Ask {
			return Ask{URL: twelve + "time_series?symbol=" + url.QueryEscape(symbol) + "&interval=5min&outputsize=78",
				Header: map[string]string{"Authorization": "apikey " + key}}
		}, Read: readTwelve},
	{Name: SourceFinnhub, Title: "Finnhub", About: "US stocks, current price only, requires a free API key",
		Terms: Terms{Allowed: true, Quoted: "All plan listed on Finnhub website is strictly for personal use unless explicitly stated otherwise.",
			At: "https://finnhub.io/terms-of-service"},
		KeyAt: "https://finnhub.io/register", Budget: Budget{PerMinute: 30 * 60},
		Spell: stock, Price: func(symbol, key string) Ask {
			return Ask{URL: finnhub + "quote?symbol=" + url.QueryEscape(symbol), Header: map[string]string{"X-Finnhub-Token": key}}
		}, Read: readFinnhub},
	{Name: SourceAlphaVantage, Title: "Alpha Vantage", About: "Stocks, current price only, 25 calls/day on a free API key",
		Terms: Terms{Allowed: true, Quoted: "for personal, non-commercial use", At: "https://www.alphavantage.co/terms_of_service/"},
		KeyAt: "https://www.alphavantage.co/support/#api-key", Budget: Budget{PerDay: 25},
		Spell: stock, Price: func(symbol, key string) Ask {
			return Ask{URL: alpha + "?function=GLOBAL_QUOTE&symbol=" + url.QueryEscape(symbol) + "&apikey=" + url.QueryEscape(key)}
		}, Read: readAlpha},
	{Name: SourceYahoo, Title: "Yahoo Finance", About: "Stocks, funds, indices, and crypto, terms prohibit automation",
		Terms: Terms{Quoted: "access or collect data, or attempt to access or collect data, from our Services using any automated means",
			At: "https://legal.yahoo.com/us/en/yahoo/terms/otos/index.html"},
		Spell: func(symbol string) (string, bool) { return symbol, symbol != "" },
		Price: func(symbol, _ string) Ask { return Ask{URL: yahoo + url.PathEscape(symbol) + "?interval=5m&range=1d"} }, Read: readYahoo},
	{Name: SourceCNBC, Title: "CNBC", About: "Stocks, indices, and bitcoin, terms prohibit automation",
		Terms: Terms{Quoted: "You may not use any software robots, spider, crawlers, or other data gathering or extraction tools",
			At: "https://www.versantmedia.com/terms/prohibited-actions"},
		Spell: cnbcSpelling, Price: func(symbol, _ string) Ask {
			return Ask{URL: cnbcQuote + "?symbols=" + url.QueryEscape(symbol) + "&requestMethod=itv&noform=1&partnerId=2&fund=1&exthrs=1&output=json"}
		}, Series: func(symbol, _ string) Ask { return Ask{URL: cnbcChart + "?symbol=" + url.QueryEscape(symbol)} }, Read: readCNBC},
}

// SourceNamed returns the Source matching name, or false if not found.
func SourceNamed(name string) (Source, bool) {
	at := slices.IndexFunc(Sources, func(s Source) bool { return s.Name == name })
	if at < 0 {
		return Source{}, false
	}
	return Sources[at], true
}

// Base URLs for ticker providers.
const (
	coinbase  = "https://api.exchange.coinbase.com/products/"
	twelve    = "https://api.twelvedata.com/"
	finnhub   = "https://finnhub.io/api/v1/"
	alpha     = "https://www.alphavantage.co/query"
	yahoo     = "https://query1.finance.yahoo.com/v8/finance/chart/"
	cnbcQuote = "https://quote.cnbc.com/quote-html-webservice/restQuote/symbolType/symbol"
	cnbcChart = "https://ts-api.cnbc.com/harmony/app/charts/1D.json"
)

// pairShape matches crypto pairs formatted as BASE-QUOTE (e.g. BTC-USD), compiled on first use.
var pairShape = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^([A-Z0-9]{2,10})-([A-Z]{3,5})$`) })

// pair accepts crypto pairs for Coinbase as-is.
func pair(symbol string) (string, bool) { return symbol, pairShape().MatchString(symbol) }

// stock accepts non-pair ticker symbols.
func stock(symbol string) (string, bool) {
	return symbol, symbol != "" && !pairShape().MatchString(symbol)
}

// slashed formats crypto pairs with a slash for Twelve Data (e.g. BTC/USD).
func slashed(symbol string) (string, bool) {
	if parts := pairShape().FindStringSubmatch(symbol); parts != nil {
		return parts[1] + "/" + parts[2], true
	}
	return symbol, symbol != ""
}

// cnbcSpelling converts USD crypto pairs to Coin Metrics format (e.g. BTC.CM=).
func cnbcSpelling(symbol string) (string, bool) {
	if parts := pairShape().FindStringSubmatch(symbol); parts != nil {
		return parts[1] + ".CM=", parts[2] == "USD"
	}
	return symbol, symbol != ""
}

// gave checks an HTTP status code before decoding the body, returning Unknown, BadKey, Refused, or an error for 4xx/5xx responses.
func gave(source, symbol string, keyed bool, answer Answer) error {
	switch {
	case answer.Status == http.StatusNotFound:
		return Unknown{source + " returned no prices for " + symbol + "."}
	case keyed && answer.Status == http.StatusUnauthorized:
		return wrongKey(source)
	}
	if err := Turned(source, answer.Status); err != nil {
		return err
	}
	if answer.Status >= http.StatusBadRequest {
		return fmt.Errorf("%s rejected the request for %s (%d %s).", source, symbol, answer.Status, http.StatusText(answer.Status))
	}
	return nil
}

// wrongKey returns a BadKey error instructing the user to update the API key in settings.
func wrongKey(source string) error {
	return BadKey{source + " rejected the configured API key. Update it in /settings under Widgets."}
}

// spent returns a rate-limit Refused error for a keyed source.
func spent(source string) error {
	return Refused{source + " rate limit exceeded for the configured API key. Increase Ticker refresh in /settings under Widgets if " +
		"this persists."}
}

// unreadable wraps a JSON decode error with the source name.
func unreadable(source string, err error) error {
	return fmt.Errorf("Failed to parse %s response: %w", source, err)
}

// readYahoo parses Yahoo Finance 5-minute intraday chart JSON into a Quote.
func readYahoo(symbol string, price Answer, _ *Answer) (Quote, error) {
	var chart struct {
		Chart struct {
			Result []struct {
				Meta struct {
					Currency           string  `json:"currency"`
					RegularMarketPrice float64 `json:"regularMarketPrice"`
					ChartPreviousClose float64 `json:"chartPreviousClose"`
					PreviousClose      float64 `json:"previousClose"`
				} `json:"meta"`
				Indicators struct {
					Quote []struct {
						Close []*float64 `json:"close"`
					} `json:"quote"`
				} `json:"indicators"`
			} `json:"result"`
			Error *struct {
				Code        string `json:"code"`
				Description string `json:"description"`
			} `json:"error"`
		} `json:"chart"`
	}
	if err := gave("Yahoo Finance", symbol, false, price); err != nil {
		if _, unknown := err.(Unknown); unknown && json.Unmarshal(price.Body, &chart) == nil && chart.Chart.Error != nil {
			return Quote{}, Unknown{"Yahoo Finance returned no prices for " + symbol + ": " +
				strings.TrimSuffix(either(chart.Chart.Error.Description, chart.Chart.Error.Code), ".") + "."}
		}
		return Quote{}, err
	}
	if err := json.Unmarshal(price.Body, &chart); err != nil {
		return Quote{}, unreadable("Yahoo Finance", err)
	}
	if failure := chart.Chart.Error; failure != nil {
		return Quote{}, Unknown{"Yahoo Finance returned no prices for " + symbol + ": " +
			strings.TrimSuffix(either(failure.Description, failure.Code), ".") + "."}
	}
	if len(chart.Chart.Result) == 0 {
		return Quote{}, Unknown{"Yahoo Finance returned no prices for " + symbol + "."}
	}
	result := chart.Chart.Result[0]
	q := Quote{Symbol: symbol, Currency: result.Meta.Currency, Price: result.Meta.RegularMarketPrice, Previous: result.Meta.ChartPreviousClose}
	if q.Previous == 0 {
		q.Previous = result.Meta.PreviousClose
	}
	if len(result.Indicators.Quote) > 0 {
		for _, value := range result.Indicators.Quote[0].Close {
			if value != nil && !math.IsNaN(*value) && !math.IsInf(*value, 0) {
				q.Series = append(q.Series, *value)
			}
		}
	}
	return q, nil
}

// readCNBC parses CNBC quote and optional 1D bar chart JSON into a Quote.
func readCNBC(symbol string, price Answer, series *Answer) (Quote, error) {
	if err := gave("CNBC", symbol, false, price); err != nil {
		return Quote{}, err
	}
	var quote struct {
		FormattedQuoteResult struct {
			FormattedQuote []struct {
				Code     int    `json:"code"`
				Last     string `json:"last"`
				Previous string `json:"previous_day_closing"`
				Currency string `json:"currencyCode"`
			} `json:"FormattedQuote"`
		} `json:"FormattedQuoteResult"`
	}
	if err := json.Unmarshal(price.Body, &quote); err != nil {
		return Quote{}, unreadable("CNBC", err)
	}
	found := quote.FormattedQuoteResult.FormattedQuote
	if len(found) == 0 || found[0].Code != 0 || found[0].Last == "" {
		return Quote{}, Unknown{"CNBC returned no prices for " + symbol + "."}
	}
	last, err := figure(found[0].Last)
	if err != nil {
		return Quote{}, unreadable("CNBC", err)
	}
	previous, _ := figure(found[0].Previous)
	q := Quote{Symbol: symbol, Currency: found[0].Currency, Price: last, Previous: previous}
	if series == nil || series.Status != http.StatusOK {
		return q, nil
	}
	var chart struct {
		BarData struct {
			PriceBars []struct {
				Close     string `json:"close"`
				TradeTime string `json:"tradeTime"`
			} `json:"priceBars"`
		} `json:"barData"`
	}
	if json.Unmarshal(series.Body, &chart) != nil || len(chart.BarData.PriceBars) == 0 {
		return q, nil
	}
	bars := chart.BarData.PriceBars
	day := bars[len(bars)-1].TradeTime[:min(8, len(bars[len(bars)-1].TradeTime))]
	for _, bar := range bars {
		if strings.HasPrefix(bar.TradeTime, day) {
			if value, err := figure(bar.Close); err == nil {
				q.Series = append(q.Series, value)
			}
		}
	}
	return q, nil
}

// figure parses a formatted number string containing commas, plus signs, or percent signs.
func figure(text string) (float64, error) {
	return strconv.ParseFloat(strings.NewReplacer(",", "", "+", "", "%", "").Replace(strings.TrimSpace(text)), 64)
}

// readCoinbase parses Coinbase Exchange stats and 5-minute candle JSON into a Quote.
func readCoinbase(product string, price Answer, series *Answer) (Quote, error) {
	if err := gave("Coinbase", product, false, price); err != nil {
		return Quote{}, err
	}
	var stats struct {
		Open string `json:"open"`
		Last string `json:"last"`
	}
	if err := json.Unmarshal(price.Body, &stats); err != nil {
		return Quote{}, unreadable("Coinbase", err)
	}
	last, err := strconv.ParseFloat(stats.Last, 64)
	if err != nil {
		return Quote{}, unreadable("Coinbase", err)
	}
	open, _ := strconv.ParseFloat(stats.Open, 64)
	q := Quote{Symbol: product, Currency: product[strings.LastIndexByte(product, '-')+1:], Price: last, Previous: open}
	if series == nil || series.Status != http.StatusOK {
		return q, nil
	}
	var candles [][]float64
	if json.Unmarshal(series.Body, &candles) != nil || len(candles) == 0 || len(candles[0]) < 5 {
		return q, nil
	}
	since := candles[0][0] - 24*60*60
	for _, candle := range slices.Backward(candles) {
		if len(candle) >= 5 && candle[0] > since {
			q.Series = append(q.Series, candle[4])
		}
	}
	return q, nil
}

// readTwelve parses Twelve Data quote and 5-minute time series JSON into a Quote.
func readTwelve(symbol string, price Answer, series *Answer) (Quote, error) {
	var quote struct {
		Close    string `json:"close"`
		Previous string `json:"previous_close"`
		Currency string `json:"currency"`
		Code     int    `json:"code"`
		Message  string `json:"message"`
		Status   string `json:"status"`
	}
	read := json.Unmarshal(price.Body, &quote)
	status := price.Status
	if read == nil && quote.Status == "error" && quote.Code != 0 {
		status = quote.Code
	}
	switch status {
	case http.StatusTooManyRequests:
		return Quote{}, spent("Twelve Data")
	case http.StatusForbidden:
		return Quote{}, Refused{"The configured Twelve Data plan does not cover " + symbol + ". " + strings.TrimSuffix(quote.Message, ".") + "."}
	}
	if err := gave("Twelve Data", symbol, true, Answer{Status: status}); err != nil {
		return Quote{}, err
	}
	if read != nil {
		return Quote{}, unreadable("Twelve Data", read)
	}
	last, err := figure(quote.Close)
	if err != nil {
		return Quote{}, unreadable("Twelve Data", err)
	}
	previous, _ := figure(quote.Previous)
	q := Quote{Symbol: symbol, Currency: quote.Currency, Price: last, Previous: previous}
	if series == nil || series.Status != http.StatusOK {
		return q, nil
	}
	var day struct {
		Values []struct {
			Datetime string `json:"datetime"`
			Close    string `json:"close"`
		} `json:"values"`
		Status string `json:"status"`
	}
	if json.Unmarshal(series.Body, &day) != nil || day.Status != "ok" || len(day.Values) == 0 {
		return q, nil
	}
	newest := day.Values[0].Datetime[:min(10, len(day.Values[0].Datetime))]
	for _, value := range slices.Backward(day.Values) {
		if strings.HasPrefix(value.Datetime, newest) {
			if at, err := figure(value.Close); err == nil {
				q.Series = append(q.Series, at)
			}
		}
	}
	return q, nil
}

// readFinnhub parses Finnhub quote JSON into a Quote (0 price and 0 timestamp indicate an unknown symbol).
func readFinnhub(symbol string, price Answer, _ *Answer) (Quote, error) {
	if price.Status == http.StatusTooManyRequests {
		return Quote{}, spent("Finnhub")
	}
	if err := gave("Finnhub", symbol, true, price); err != nil {
		return Quote{}, err
	}
	var quote struct {
		Current  float64 `json:"c"`
		Previous float64 `json:"pc"`
		At       int64   `json:"t"`
	}
	if err := json.Unmarshal(price.Body, &quote); err != nil {
		return Quote{}, unreadable("Finnhub", err)
	}
	if quote.Current == 0 && quote.At == 0 {
		return Quote{}, Unknown{"Finnhub returned no prices for " + symbol + "."}
	}
	return Quote{Symbol: symbol, Currency: "USD", Price: quote.Current, Previous: quote.Previous}, nil
}

// readAlpha parses Alpha Vantage GLOBAL_QUOTE JSON into a Quote, mapping HTTP 200 error payloads to BadKey, Refused, or Unknown.
func readAlpha(symbol string, price Answer, _ *Answer) (Quote, error) {
	if err := gave("Alpha Vantage", symbol, true, price); err != nil {
		return Quote{}, err
	}
	var quote struct {
		Quote struct {
			Price    string `json:"05. price"`
			Previous string `json:"08. previous close"`
		} `json:"Global Quote"`
		Error       string `json:"Error Message"`
		Information string `json:"Information"`
		Note        string `json:"Note"`
	}
	if err := json.Unmarshal(price.Body, &quote); err != nil {
		return Quote{}, unreadable("Alpha Vantage", err)
	}
	switch {
	case strings.Contains(strings.ToLower(quote.Error), "apikey"):
		return Quote{}, wrongKey("Alpha Vantage")
	case quote.Error != "":
		return Quote{}, Unknown{"Alpha Vantage returned no prices for " + symbol + "."}
	case quote.Information != "" || quote.Note != "":
		return Quote{}, Refused{"Alpha Vantage returned no price for " + symbol + ": " + strings.TrimSuffix(either(quote.Information, quote.Note),
			".") + "."}
	case quote.Quote.Price == "":
		return Quote{}, Unknown{"Alpha Vantage returned no prices for " + symbol + "."}
	}
	last, err := figure(quote.Quote.Price)
	if err != nil {
		return Quote{}, unreadable("Alpha Vantage", err)
	}
	previous, _ := figure(quote.Quote.Previous)
	// Alpha Vantage does not return a currency field for quotes.
	return Quote{Symbol: symbol, Price: last, Previous: previous}, nil
}
