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
	"time"
)

// A service the ticker asks for the price of a symbol: its name in the settings and its title, what it covers, what its terms say of a
// program asking, the key it needs, the allowance of calls its free plan gives, the questions it is asked and how it reads what they
// answer. Each was fetched in the session that wrote it, its answers and terms quoted with their addresses in the log of item 133
type Source struct {
	Name, Title string
	// What it covers and what it asks of a person, as the option of Ticker sources says it
	About string
	Terms Terms
	// KeyAt is the address where a user gets a key, for a source that needs a key. It is empty when the source does not need a key
	KeyAt  string
	Budget Budget
	// The symbol as the source spells it, false for one it does not cover
	Spell func(symbol string) (string, bool)
	// Price and Series build the request for the symbol's price as spelled, with the key when the source needs a key, and the request
	// for the day's prices when a second request returns them. Series is nil when the first answer has the day's prices or the free plan
	// does not include them
	Price, Series func(spelled, key string) Ask
	// Least time the prices of the day are kept before they are asked again, as the source asks
	SeriesEvery time.Duration
	// The quote of the symbol, as the user wrote it, read from the answers, series nil where it has none or its fetch failed
	Read func(symbol string, price Answer, series *Answer) (Quote, error)
}

// What the terms of a source say of a program asking it for prices: allowed, or forbidden in the words quoted from the address given
type Terms struct {
	Allowed bool
	Quoted  string
	At      string
}

// The calls a source's free plan allows, a minute and a day, zero where its documentation sets none
type Budget struct {
	PerMinute, PerDay int
}

// A question a source is asked: its address, and the headers that carry a key where the source takes it so, out of the address
type Ask struct {
	URL    string
	Header map[string]string
}

// Calls a refresh makes of the source for one symbol: the price, and the prices of the day where they are asked apart
func (s Source) Calls() int {
	if s.Series != nil {
		return 2
	}
	return 1
}

// Least time an answer of a source is kept for the symbols it is asked, so a day of refreshes never spends more than its free plan
// allows: the calls of one refresh spread over a minute's allowance and over a day's, whichever asks the longer wait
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

// Names of the sources in the settings
const (
	SourceCoinbase     = "coinbase"
	SourceTwelveData   = "twelvedata"
	SourceFinnhub      = "finnhub"
	SourceAlphaVantage = "alphavantage"
	SourceYahoo        = "yahoo"
	SourceCNBC         = "cnbc"
)

// The sources in the order they are asked unless Ticker sources says another. Coinbase's market data is public. Twelve Data, Finnhub and
// Alpha Vantage give it to the holder of a free key for personal use. Yahoo Finance and CNBC forbid programs collecting their data, so they
// are asked only once the user switched each on
var Sources = []Source{
	{Name: SourceCoinbase, Title: "Coinbase", About: "Crypto pairs such as BTC-USD, public market data",
		Terms: Terms{Allowed: true, Quoted: "Market Data APIs provide market data and are public.",
			At: "https://docs.cdp.coinbase.com/exchange/docs/rest-rate-limits"},
		Spell: pair, Price: func(product, _ string) Ask { return Ask{URL: coinbase + url.PathEscape(product) + "/stats"} },
		Series: func(product, _ string) Ask {
			return Ask{URL: coinbase + url.PathEscape(product) + "/candles?granularity=300"}
		},
		SeriesEvery: 5 * time.Minute, Read: readCoinbase},
	{Name: SourceTwelveData, Title: "Twelve Data", About: "US stocks, funds, currencies and crypto, needs a free key",
		Terms: Terms{Allowed: true, Quoted: "licensed for personal or internal use", At: "https://twelvedata.com/pricing"},
		KeyAt: "https://twelvedata.com/pricing", Budget: Budget{PerMinute: 8, PerDay: 800},
		Spell: slashed, Price: func(symbol, key string) Ask {
			return Ask{URL: twelve + "quote?symbol=" + url.QueryEscape(symbol), Header: map[string]string{"Authorization": "apikey " + key}}
		}, Series: func(symbol, key string) Ask {
			return Ask{URL: twelve + "time_series?symbol=" + url.QueryEscape(symbol) + "&interval=5min&outputsize=78",
				Header: map[string]string{"Authorization": "apikey " + key}}
		}, Read: readTwelve},
	{Name: SourceFinnhub, Title: "Finnhub", About: "US stocks, the price without the day's chart, needs a free key",
		Terms: Terms{Allowed: true, Quoted: "All plan listed on Finnhub website is strictly for personal use unless explicitly stated otherwise.",
			At: "https://finnhub.io/terms-of-service"},
		KeyAt: "https://finnhub.io/register", Budget: Budget{PerMinute: 30 * 60},
		Spell: stock, Price: func(symbol, key string) Ask {
			return Ask{URL: finnhub + "quote?symbol=" + url.QueryEscape(symbol), Header: map[string]string{"X-Finnhub-Token": key}}
		}, Read: readFinnhub},
	{Name: SourceAlphaVantage, Title: "Alpha Vantage", About: "Stocks, the price without the day's chart, 25 a day on a free key",
		Terms: Terms{Allowed: true, Quoted: "for personal, non-commercial use", At: "https://www.alphavantage.co/terms_of_service/"},
		KeyAt: "https://www.alphavantage.co/support/#api-key", Budget: Budget{PerDay: 25},
		Spell: stock, Price: func(symbol, key string) Ask {
			return Ask{URL: alpha + "?function=GLOBAL_QUOTE&symbol=" + url.QueryEscape(symbol) + "&apikey=" + url.QueryEscape(key)}
		}, Read: readAlpha},
	{Name: SourceYahoo, Title: "Yahoo Finance", About: "Stocks, funds, indices, currencies, crypto, terms forbid programs",
		Terms: Terms{Quoted: "access or collect data, or attempt to access or collect data, from our Services using any automated means",
			At: "https://legal.yahoo.com/us/en/yahoo/terms/otos/index.html"},
		Spell: func(symbol string) (string, bool) { return symbol, symbol != "" },
		Price: func(symbol, _ string) Ask { return Ask{URL: yahoo + url.PathEscape(symbol) + "?interval=5m&range=1d"} }, Read: readYahoo},
	{Name: SourceCNBC, Title: "CNBC", About: "Stocks, funds, indices, bitcoin and the like, terms forbid programs",
		Terms: Terms{Quoted: "You may not use any software robots, spider, crawlers, or other data gathering or extraction tools",
			At: "https://www.versantmedia.com/terms/prohibited-actions"},
		Spell: cnbcSpelling, Price: func(symbol, _ string) Ask {
			return Ask{URL: cnbcQuote + "?symbols=" + url.QueryEscape(symbol) + "&requestMethod=itv&noform=1&partnerId=2&fund=1&exthrs=1&output=json"}
		}, Series: func(symbol, _ string) Ask { return Ask{URL: cnbcChart + "?symbol=" + url.QueryEscape(symbol)} }, Read: readCNBC},
}

// Source of the name, false for none
func SourceNamed(name string) (Source, bool) {
	at := slices.IndexFunc(Sources, func(s Source) bool { return s.Name == name })
	if at < 0 {
		return Source{}, false
	}
	return Sources[at], true
}

// Addresses of the sources
const (
	coinbase  = "https://api.exchange.coinbase.com/products/"
	twelve    = "https://api.twelvedata.com/"
	finnhub   = "https://finnhub.io/api/v1/"
	alpha     = "https://www.alphavantage.co/query"
	yahoo     = "https://query1.finance.yahoo.com/v8/finance/chart/"
	cnbcQuote = "https://quote.cnbc.com/quote-html-webservice/restQuote/symbolType/symbol"
	cnbcChart = "https://ts-api.cnbc.com/harmony/app/charts/1D.json"
)

// A crypto pair as Coinbase and Yahoo Finance write it: what is bought, a dash, what it is paid in
var pairShape = regexp.MustCompile(`^([A-Z0-9]{2,10})-([A-Z]{3,5})$`)

// A pair as Coinbase names its market, the same words
func pair(symbol string) (string, bool) { return symbol, pairShape.MatchString(symbol) }

// A stock as written, no crypto pair
func stock(symbol string) (string, bool) {
	return symbol, symbol != "" && !pairShape.MatchString(symbol)
}

// A symbol as Twelve Data writes it: a pair with a slash, as its EUR/USD and ETH/BTC, anything else as written
func slashed(symbol string) (string, bool) {
	if parts := pairShape.FindStringSubmatch(symbol); parts != nil {
		return parts[1] + "/" + parts[2], true
	}
	return symbol, symbol != ""
}

// A symbol as CNBC spells it: a pair paid in dollars by Coin Metrics' rate, such as BTC.CM= for BTC-USD, anything else as written
func cnbcSpelling(symbol string) (string, bool) {
	if parts := pairShape.FindStringSubmatch(symbol); parts != nil {
		return parts[1] + ".CM=", parts[2] == "USD"
	}
	return symbol, symbol != ""
}

// What the status of the answer of a source says before its body is read: no prices known of a 404; for a source with a key, a key it does
// not take of a 401; a refusal or a failure as Turned says. A question it did not take of any other 4xx
func gave(source, symbol string, keyed bool, answer Answer) error {
	switch {
	case answer.Status == http.StatusNotFound:
		return Unknown{source + " has no prices for " + symbol + "."}
	case keyed && answer.Status == http.StatusUnauthorized:
		return wrongKey(source)
	}
	if err := Turned(source, answer.Status); err != nil {
		return err
	}
	if answer.Status >= http.StatusBadRequest {
		return fmt.Errorf("%s did not take the question for %s (%d %s).", source, symbol, answer.Status, http.StatusText(answer.Status))
	}
	return nil
}

// The key set for the source is one it does not take
func wrongKey(source string) error {
	return BadKey{source + " does not take the key set for it. Set it again in /settings, under Widgets."}
}

// The source's allowance of calls is spent
func spent(source string) error {
	return Refused{source + " says the allowance of the key is spent. The ticker asks again later, set Ticker refresh longer in /settings, " +
		"under Widgets, if it keeps saying so."}
}

// An answer that is not what the source answers, said with the source
func unreadable(source string, err error) error {
	return fmt.Errorf("%s answered in a way icebath can't read: %w", source, err)
}

// Yahoo Finance's chart of the day, a price every five minutes, as fetched for AAPL and BTC-USD: chart.result[0].meta holds symbol,
// currency, regularMarketPrice, chartPreviousClose and previousClose, indicators.quote[0].close the prices, chart.error null. A symbol it
// does not know answers 404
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
			return Quote{}, Unknown{"Yahoo Finance has no prices for " + symbol + ": " +
				strings.TrimSuffix(either(chart.Chart.Error.Description, chart.Chart.Error.Code), ".") + "."}
		}
		return Quote{}, err
	}
	if err := json.Unmarshal(price.Body, &chart); err != nil {
		return Quote{}, unreadable("Yahoo Finance", err)
	}
	if failure := chart.Chart.Error; failure != nil {
		return Quote{}, Unknown{"Yahoo Finance has no prices for " + symbol + ": " +
			strings.TrimSuffix(either(failure.Description, failure.Code), ".") + "."}
	}
	if len(chart.Chart.Result) == 0 {
		return Quote{}, Unknown{"Yahoo Finance has no prices for " + symbol + "."}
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

// CNBC's quote, as fetched for AAPL, MSFT and BTC.CM=: FormattedQuoteResult.FormattedQuote[0] with code 0 and last, previous_day_closing
// and currencyCode as text such as "60,735.14". A symbol it does not know answers code 1 and nothing more. Its chart of 1D holds a bar a
// minute over two days, before hours included, barData.priceBars with close as text and tradeTime as 20261201135800: the prices of the
// day are those of the day of the last bar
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
		return Quote{}, Unknown{"CNBC has no prices for " + symbol + "."}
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

// A number written as text, its thousands set off by commas and a rise marked with a plus
func figure(text string) (float64, error) {
	return strconv.ParseFloat(strings.NewReplacer(",", "", "+", "", "%", "").Replace(strings.TrimSpace(text)), 64)
}

// Coinbase's stats of a market, as fetched for BTC-USD: open (the price a day ago), high, low, last and volume as text. A market it does
// not trade answers 404. Its candles of five minutes, newest first, each [time, low, high, open, close, volume], 300 at most: the prices of
// the last day are their closes, oldest first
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

// Twelve Data's quote and time series of five minutes, as fetched with its demo key for AAPL: the quote's close, previous_close and
// currency as text. The series' values newest first, each with close as text, status "ok". Its errors, as its documentation lists them,
// carry code and message with status "error": 401 a key it does not take, 404 data it can't find, 429 the allowance spent, 403 a plan the
// key lacks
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
		return Quote{}, Refused{"Twelve Data's plan of the key set does not cover " + symbol + ". " + strings.TrimSuffix(quote.Message, ".") + "."}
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

// Finnhub's quote, as its documentation gives the example: c the current price, pc the previous close, d and dp the change, h, l and o of
// the day, t the time. A key it does not take answered 401 when fetched. Its documentation says a limit exceeded answers 429. A quote with
// neither a price nor a time is taken as none, as no symbol has a price of nothing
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
		return Quote{}, Unknown{"Finnhub has no prices for " + symbol + "."}
	}
	return Quote{Symbol: symbol, Currency: "USD", Price: quote.Current, Previous: quote.Previous}, nil
}

// Alpha Vantage's GLOBAL_QUOTE, as fetched with its demo key for IBM: "Global Quote" with "05. price" and "08. previous close" as text.
// Every refusal answers 200 with its words: "Error Message" for a key it does not take ("the parameter apikey is invalid or missing",
// fetched with none), "Information" for a key it does not serve the question to, as its demo key outside IBM, or an allowance spent; a
// symbol it does not know an empty quote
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
		return Quote{}, Unknown{"Alpha Vantage has no prices for " + symbol + "."}
	case quote.Information != "" || quote.Note != "":
		return Quote{}, Refused{"Alpha Vantage gave no price of " + symbol + ": " + strings.TrimSuffix(either(quote.Information, quote.Note),
			".") + "."}
	case quote.Quote.Price == "":
		return Quote{}, Unknown{"Alpha Vantage has no prices for " + symbol + "."}
	}
	last, err := figure(quote.Quote.Price)
	if err != nil {
		return Quote{}, unreadable("Alpha Vantage", err)
	}
	previous, _ := figure(quote.Quote.Previous)
	// The quote names no currency: a symbol of another market is priced in its own
	return Quote{Symbol: symbol, Price: last, Previous: previous}, nil
}
