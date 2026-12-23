package status

import (
	"context"
	"strings"
	"time"

	widgetsconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/widgets/service"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	fetcher *service.Service
}

func Register(registry *status.Registry, fetcher *service.Service) {
	registry.Register(report{fetcher: fetcher})
}

// Sections reports weather and ticker configuration and, in full mode, each widget's latest fetch outcome.
func (r report) Sections(_ context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	weather := status.Row{Label: "Weather", Value: "Off", Mark: status.Off}
	if cfg.GetBool(widgetsconfig.WeatherOn) {
		place := strings.TrimSpace(cfg.GetString(widgetsconfig.Place))
		switch {
		case place != "":
			weather.Value = "On, for " + place
		case cfg.GetBool(widgetsconfig.Locate):
			weather.Value = "On, using IP geolocation (ipwho.is)"
		default:
			weather.Value = "On, for each /weather location"
		}
		weather.Value += ", in " + cfg.GetString(widgetsconfig.Units) + " units, every " +
			strs.Span(cfg.GetDuration(widgetsconfig.WeatherEvery))
		weather.Mark = status.Good
	}
	ticker := status.Row{Label: "Ticker", Value: "Off", Mark: status.Off}
	if cfg.GetBool(widgetsconfig.TickerOn) {
		ticker.Value, ticker.Mark = "On, for each /ticker symbol", status.Good
		if symbols := service.Symbols(cfg, ""); len(symbols) > 0 {
			ticker.Value = "On, for " + strings.Join(symbols, ", ")
		}
		var titles []string
		for _, source := range service.Sources(cfg) {
			titles = append(titles, source.Title)
		}
		ticker.Value += ", via " + strs.Filled(strings.Join(titles, ", then "), "no source") + ", every " +
			strs.Span(cfg.GetDuration(widgetsconfig.TickerEvery))
		// Include status and skip reasons for each configured ticker source.
		for _, source := range service.Listed(cfg) {
			row := status.Row{Label: source.Title, Value: "Enabled", Mark: status.Good}
			switch service.Passed(cfg, source) {
			case service.NeedsKey:
				row.Value, row.Mark, row.Notes = "Needs API key", status.Off, []string{"Free API key at " + source.KeyAt + "."}
			case service.SwitchedOff:
				row.Value, row.Mark, row.Notes = "Disabled", status.Off, []string{`Terms: "` + source.Terms.Quoted + `".`}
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

// last appends a sub-row describing the most recent fetch timestamp, output, and any error.
func (r report) last(row *status.Row, profile, id string) {
	outcome, ok := r.fetcher.Last(profile, id)
	if !ok {
		return
	}
	last := status.Row{Label: "Last fetched", Value: outcome.At.Format(time.DateTime)}
	switch {
	case outcome.Err != nil && outcome.Shown == "":
		last.Value += ", failed"
		last.Mark, last.Notes = status.Bad, []string{strs.Full(outcome.Err.Error())}
	case outcome.Err != nil:
		last.Value += ", " + outcome.Shown + " (partial)"
		last.Mark, last.Notes = status.Warn, []string{strs.Full(outcome.Err.Error())}
	default:
		last.Value += ", " + outcome.Shown
		last.Mark = status.Good
	}
	row.Rows = append(row.Rows, last)
}
