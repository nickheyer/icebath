package extensions

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/feeds"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/service"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// How often the app asks a widget shown to refresh, each fetching again only once the refresh of its settings passed
const tick = 30 * time.Second

// The weather and the ticker, alpha's built-in widgets, beside the window by the very model of an extension's widget: the app lists them,
// opens them by their slash commands and refreshes them as it does any other
type widgets struct {
	fetcher *service.Service
}

func Register(registry *extensions.Registry, fetcher *service.Service) {
	registry.Register(widgets{fetcher: fetcher})
}

func (widgets) Runtimes() []extensions.Runtime { return nil }
func (widgets) Kinds() []extensions.Kind       { return nil }

func (w widgets) Builtins(*config.Config) []extensions.Builtin {
	return []extensions.Builtin{
		{Spec: &protocolv1.Widget{Id: service.WeatherID, Help: "The weather of a place now, from Open-Meteo", Usage: "[place]",
			Mode: protocolv1.Mode_MODE_AMBIENT, Zone: protocolv1.Zone_ZONE_TOP_RIGHT, Width: 44, Refresh: durationpb.New(tick), Tick: true},
			Serve: w.serve(service.WeatherID)},
		{Spec: &protocolv1.Widget{Id: service.TickerID, Help: "Prices of symbols over the day, from the sources of Widgets settings", Usage: "[symbol...]",
			Mode: protocolv1.Mode_MODE_AMBIENT, Zone: protocolv1.Zone_ZONE_TOP_RIGHT, Width: 36, Refresh: durationpb.New(tick), Tick: true},
			Serve: w.serve(service.TickerID)},
	}
}

// What a widget keeps between calls, which the app holds for it: what followed its command, what it fetched last, a row of the ticker for
// each symbol, and why the last fetch brought nothing new, the reading before it still shown
type state struct {
	Argument string         `json:"argument,omitempty"`
	Weather  *feeds.Weather `json:"weather,omitempty"`
	Symbols  []symbolRow    `json:"symbols,omitempty"`
	Failure  string         `json:"failure,omitempty"`
}

// One symbol of the ticker: its quote, and why the last fetch brought none, the quote before it kept
type symbolRow struct {
	Symbol string       `json:"symbol"`
	Quote  *feeds.Quote `json:"quote,omitempty"`
	Why    string       `json:"why,omitempty"`
}

// Answers the calls of a widget as an extension's code answers them: its open is refused while the widget is off and fetches at once, a
// tick fetches what the refresh of its settings lets through, and a render draws what the state holds for the size asked
func (w widgets) serve(id string) func(ctx context.Context, cfg *config.Config, request proto.Message) (proto.Message, error) {
	return func(ctx context.Context, cfg *config.Config, request proto.Message) (proto.Message, error) {
		switch asked := request.(type) {
		case *protocolv1.WidgetOpen:
			if err := w.fetcher.Off(cfg, id); err != nil {
				return nil, err
			}
			s := state{Argument: strings.TrimSpace(asked.GetArgument())}
			w.fetch(ctx, cfg, id, &s)
			return encode(s)
		case *protocolv1.WidgetTick:
			s, err := decode(asked.GetState())
			if err != nil {
				return nil, err
			}
			if off := w.fetcher.Off(cfg, id); off != nil {
				s.Failure = off.Error()
			} else {
				w.fetch(ctx, cfg, id, &s)
			}
			return encode(s)
		case *protocolv1.WidgetInput:
			// Beside the window they take no keys. One handed a key all the same stays as it was
			return &protocolv1.WidgetState{State: asked.GetState(), Open: true}, nil
		case *protocolv1.WidgetRender:
			s, err := decode(asked.GetState())
			if err != nil {
				return nil, err
			}
			return view(paint(s, int(asked.GetCols()), int(asked.GetRows()))), nil
		}
		return nil, fmt.Errorf("The %s widget of icebath does not answer %s.", id, extensions.KindOf(request))
	}
}

// Fetches what the widget shows into its state: a failure leaves what was shown before and says why
func (w widgets) fetch(ctx context.Context, cfg *config.Config, id string, s *state) {
	switch id {
	case service.WeatherID:
		weather, err := w.fetcher.Weather(ctx, cfg, s.Argument, false)
		if err != nil {
			s.Failure = err.Error()
			return
		}
		s.Weather, s.Failure = &weather, ""
	case service.TickerID:
		asked, err := w.fetcher.Quotes(ctx, cfg, service.Symbols(cfg, s.Argument), false)
		if err != nil {
			s.Failure = err.Error()
			return
		}
		var rows []symbolRow
		for _, symbol := range asked {
			row := symbolRow{Symbol: symbol.Symbol, Quote: symbol.Quote}
			if symbol.Quote == nil {
				row.Why = symbol.Why().Error()
				if at := slices.IndexFunc(s.Symbols, func(before symbolRow) bool { return before.Symbol == symbol.Symbol }); at >= 0 {
					row.Quote = s.Symbols[at].Quote
				}
			}
			rows = append(rows, row)
		}
		s.Symbols, s.Failure = rows, ""
	}
}

// Lines of what the state holds for a widget the columns wide and the rows high: the weather, or a row for each symbol in turn, its quote
// with the sparkline where every quote has room for one, or in its place why it has none, such as the key stocks need, and the sources
// the quotes came from. The reason of a failure under what was shown before, the failure alone where nothing was
func paint(s state, cols, rows int) []feeds.Line {
	var lines, notes []feeds.Line
	if s.Failure != "" {
		notes = feeds.Stale(s.Failure)
	}
	var quotes []feeds.Quote
	needed := len(notes)
	for _, row := range s.Symbols {
		if row.Quote != nil {
			quotes = append(quotes, *row.Quote)
			needed += 2
		}
		if row.Why != "" {
			needed++
		}
	}
	switch {
	case s.Weather != nil:
		lines = append(s.Weather.Lines(cols), feeds.Credit()...)
	case len(s.Symbols) > 0:
		from := feeds.From(quotes)
		spark := needed+len(from) <= rows
		for _, row := range s.Symbols {
			switch {
			case row.Quote != nil:
				lines = append(lines, row.Quote.Lines(cols, spark)...)
				if row.Why != "" {
					lines = append(lines, feeds.Stale(row.Why)...)
				}
			default:
				lines = append(lines, feeds.Missing(row.Symbol, row.Why)...)
			}
		}
		lines = append(lines, from...)
	case s.Failure != "":
		return feeds.Failed(s.Failure)
	}
	return append(lines, notes...)
}

func encode(s state) (*protocolv1.WidgetState, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return &protocolv1.WidgetState{State: data, Open: true}, nil
}

func decode(data []byte) (state, error) {
	var s state
	if len(data) == 0 {
		return s, nil
	}
	return s, json.Unmarshal(data, &s)
}

// Roles of the theme a span names, as the app draws them
var roles = map[string]protocolv1.Role{"primary": protocolv1.Role_ROLE_PRIMARY, "accent": protocolv1.Role_ROLE_ACCENT,
	"text": protocolv1.Role_ROLE_TEXT, "muted": protocolv1.Role_ROLE_MUTED, "label": protocolv1.Role_ROLE_LABEL, "ok": protocolv1.Role_ROLE_OK,
	"error": protocolv1.Role_ROLE_ERROR, "warn": protocolv1.Role_ROLE_WARN}

// Lines as the app reads a widget's view
func view(lines []feeds.Line) *protocolv1.WidgetView {
	out := &protocolv1.WidgetView{}
	for _, line := range lines {
		row := &protocolv1.WidgetLine{}
		for _, span := range line {
			row.Spans = append(row.Spans, &protocolv1.Span{Text: span.Text, Role: roles[span.Role], Bold: span.Bold})
		}
		out.Lines = append(out.Lines, row)
	}
	return out
}
