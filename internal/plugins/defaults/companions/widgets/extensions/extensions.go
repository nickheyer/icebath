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

// How often the app asks a shown widget to refresh. Each widget fetches again only after the refresh interval in its settings has passed
const tick = 30 * time.Second

// The weather and the ticker, alpha's built-in widgets, shown beside the window through the same contract an extension's widget uses: the
// app lists them, opens them by their slash commands and refreshes them like any other widget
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
		{Spec: &protocolv1.Widget{Id: service.WeatherID, Help: "Current weather for a place, from Open-Meteo", Usage: "[place]",
			Mode: protocolv1.Mode_MODE_AMBIENT, Zone: protocolv1.Zone_ZONE_TOP_RIGHT, Width: 44, Refresh: durationpb.New(tick), Tick: true},
			Serve: w.serve(service.WeatherID)},
		{Spec: &protocolv1.Widget{Id: service.TickerID, Help: "Symbol prices over the day, from the sources set in Widgets settings", Usage: "[symbol...]",
			Mode: protocolv1.Mode_MODE_AMBIENT, Zone: protocolv1.Zone_ZONE_TOP_RIGHT, Width: 36, Refresh: durationpb.New(tick), Tick: true},
			Serve: w.serve(service.TickerID)},
	}
}

// The state a widget keeps between calls, stored by the app: the text after its command, the last data it fetched, a ticker row for each
// symbol, and the reason the last fetch brought nothing new while the earlier reading stays on screen
type state struct {
	Argument string         `json:"argument,omitempty"`
	Weather  *feeds.Weather `json:"weather,omitempty"`
	Symbols  []symbolRow    `json:"symbols,omitempty"`
	Failure  string         `json:"failure,omitempty"`
}

// One ticker symbol: its quote, and the reason the last fetch failed for it, when the quote is the earlier one
type symbolRow struct {
	Symbol string       `json:"symbol"`
	Quote  *feeds.Quote `json:"quote,omitempty"`
	Why    string       `json:"why,omitempty"`
}

// Answers a widget's calls the way an extension's code answers them: an open is refused while the widget is off and fetches at once
// otherwise, a tick fetches when the refresh interval in its settings allows, and a render draws the state at the size asked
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
			// Widgets beside the window do not take keys. A key sent to one anyway leaves the state unchanged
			return &protocolv1.WidgetState{State: asked.GetState(), Open: true}, nil
		case *protocolv1.WidgetRender:
			s, err := decode(asked.GetState())
			if err != nil {
				return nil, err
			}
			return view(paint(s, int(asked.GetCols()), int(asked.GetRows()))), nil
		}
		return nil, fmt.Errorf("The built-in %s widget does not answer %s.", id, extensions.KindOf(request))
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

// paint returns a widget's lines for the state, at most cols columns wide and rows rows tall: the weather, or a block for each symbol in
// turn, then the quote sources' names, with feeds.Apart putting blank lines between the blocks. A symbol's block is its quote, with the
// sparkline when every quote has room for one, or else the reason for the missing quote, such as a missing key for stocks. A failure's
// reason goes under the earlier lines, or alone when there are no earlier lines.
func paint(s state, cols, rows int) []feeds.Line {
	var notes []feeds.Line
	if s.Failure != "" {
		notes = feeds.Stale(s.Failure)
	}
	switch {
	case s.Weather != nil:
		return feeds.Apart(s.Weather.Lines(cols), feeds.Credit(), notes)
	case len(s.Symbols) > 0:
		var quotes []feeds.Quote
		for _, row := range s.Symbols {
			if row.Quote != nil {
				quotes = append(quotes, *row.Quote)
			}
		}
		from := feeds.From(quotes)
		symbols := func(spark bool) []feeds.Line {
			blocks := make([][]feeds.Line, 0, len(s.Symbols)+2)
			for _, row := range s.Symbols {
				switch {
				case row.Quote != nil && row.Why != "":
					blocks = append(blocks, feeds.Apart(row.Quote.Lines(cols, spark), feeds.Stale(row.Why)))
				case row.Quote != nil:
					blocks = append(blocks, row.Quote.Lines(cols, spark))
				default:
					blocks = append(blocks, feeds.Missing(row.Symbol, row.Why))
				}
			}
			return feeds.Apart(append(blocks, from, notes)...)
		}
		// The sparklines show where every quote has room for one
		if lines := symbols(true); len(lines) <= rows {
			return lines
		}
		return symbols(false)
	case s.Failure != "":
		return feeds.Failed(s.Failure)
	}
	return notes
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

// Wire role for each role name in a span
var roles = map[string]protocolv1.Role{"primary": protocolv1.Role_ROLE_PRIMARY, "accent": protocolv1.Role_ROLE_ACCENT,
	"text": protocolv1.Role_ROLE_TEXT, "muted": protocolv1.Role_ROLE_MUTED, "label": protocolv1.Role_ROLE_LABEL, "ok": protocolv1.Role_ROLE_OK,
	"error": protocolv1.Role_ROLE_ERROR, "warn": protocolv1.Role_ROLE_WARN}

// The lines in the view the app reads for a widget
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
