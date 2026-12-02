package status

import (
	"context"
	"strings"
	"time"

	widgetsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/widgets/service"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	fetcher *service.Service
}

func Register(registry *status.Registry, fetcher *service.Service) {
	registry.Register(report{fetcher: fetcher})
}

// Whether the weather and the ticker may ask their services and of what at every depth; in the full report how the last fetch of each
// went, when and what it showed or why it could not
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	weather := status.Row{Label: "Weather", Value: "Off", Mark: status.Off}
	if cfg.GetBool(widgetsconfig.WeatherOn) {
		place := strings.TrimSpace(cfg.GetString(widgetsconfig.Place))
		switch {
		case place != "":
			weather.Value = "On, of " + place
		case cfg.GetBool(widgetsconfig.Locate):
			weather.Value = "On, of where ipwho.is says this computer is"
		default:
			weather.Value = "On, of the place each /weather names"
		}
		weather.Value += ", in " + cfg.GetString(widgetsconfig.Units) + " units, asked every " +
			strs.Span(cfg.GetDuration(widgetsconfig.WeatherEvery))
		weather.Mark = status.Good
	}
	ticker := status.Row{Label: "Ticker", Value: "Off", Mark: status.Off}
	if cfg.GetBool(widgetsconfig.TickerOn) {
		ticker.Value, ticker.Mark = "On, of the symbols each /ticker names", status.Good
		if symbols := service.Symbols(cfg, ""); len(symbols) > 0 {
			ticker.Value = "On, of " + strings.Join(symbols, ", ")
		}
		var titles []string
		for _, source := range service.Sources(cfg) {
			titles = append(titles, source.Title)
		}
		ticker.Value += ", from " + strs.Filled(strings.Join(titles, ", then "), "no source") + ", asked every " +
			strs.Span(cfg.GetDuration(widgetsconfig.TickerEvery))
		// Each source listed, asked or passed over with why: one that needs a key with where to get one free
		for _, source := range service.Listed(cfg) {
			row := status.Row{Label: source.Title, Value: "Asked", Mark: status.Good}
			switch service.Passed(cfg, source) {
			case service.NeedsKey:
				row.Value, row.Mark, row.Notes = "Needs a key", status.Off, []string{"A free key is at " + source.KeyAt + "."}
			case service.SwitchedOff:
				row.Value, row.Mark, row.Notes = "Switched off", status.Off, []string{"The terms say: \"" + source.Terms.Quoted + "\"."}
			}
			ticker.Rows = append(ticker.Rows, row)
		}
	}
	if ask.Depth != status.Brief {
		r.last(&weather, cfg.Profile(), service.WeatherID)
		r.last(&ticker, cfg.Profile(), service.TickerID)
	}
	return []status.Section{{Name: "widgets", Title: "Widgets", Order: 855, Rows: []status.Row{weather, ticker}}}
}

// How the last fetch of the widget went, under its row: when, and what it showed or why it could not
func (r report) last(row *status.Row, profile, id string) {
	outcome, ok := r.fetcher.Last(profile, id)
	if !ok {
		return
	}
	last := status.Row{Label: "Last fetched", Value: outcome.At.Format(time.DateTime)}
	switch {
	case outcome.Err != nil && outcome.Shown == "":
		last.Value += ", nothing came"
		last.Mark, last.Notes = status.Bad, []string{strs.Full(outcome.Err.Error())}
	case outcome.Err != nil:
		last.Value += ", " + outcome.Shown + " came"
		last.Mark, last.Notes = status.Warn, []string{strs.Full(outcome.Err.Error())}
	default:
		last.Value += ", " + outcome.Shown
		last.Mark = status.Good
	}
	row.Rows = append(row.Rows, last)
}
