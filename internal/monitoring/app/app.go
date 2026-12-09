package app

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	monitoringv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/monitoring/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/monitoring/v1/monitoringv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the app ID for the Monitoring screen
const Screen = "monitoring"

// monitoringContext is the keymap context for the monitoring rows
const monitoringContext = "monitoring"

// refresh is the interval between monitoring reads while the page is on screen
const refresh = 5 * time.Second

// eventsShown is the maximum number of events the page shows, newest first
const eventsShown = 100

var monitoringKeys = []keys.Action{
	{ID: "monitoring.test", Context: monitoringContext, Label: "test", Doc: "Send a test to the collector now, whether the export is on or not",
		Default: []string{"t"}},
	{ID: "monitoring.token", Context: monitoringContext, Label: "token", Doc: "Copy the /metrics token, creating one if needed",
		Default: []string{"c"}},
	{ID: "monitoring.settings", Context: monitoringContext, Label: "settings", Doc: "Open the monitoring settings",
		Default: []string{"s"}},
	{ID: "monitoring.details", Context: monitoringContext, Label: "show all", Doc: "Show or hide individual metrics and recent events",
		Default: []string{"tab"}},
}

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := monitoringv1connect.NewMonitoringServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupApp,
		Order:   67,
		Title:   "Monitoring",
		Short:   "View telemetry, current metrics and recent events",
		Slash:   []string{"monitoring"},
		Usage:   "[measures | events]",
		Actions: monitoringKeys,
		Where:   map[string]string{monitoringContext: "monitoring"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			return (&page{kit: kit, service: service, start: strings.ToLower(strings.TrimSpace(argument))}).open()
		},
	}}
}

// line is one page row: its group heading, its cells, the detail lines and facts shown under the list while the row is current, and the
// words that the filter searches
type line struct {
	group  string
	cells  []string
	detail []string
	facts  []render.Fact
	words  string
}

// page is the Monitoring page: the export and the result for each signal, the scrape address, the IDs and labels that leave this
// computer, the current measures and the recent events. It reads them again while the page is on screen
type page struct {
	kit     *tui.Kit
	service monitoringv1connect.MonitoringServiceClient
	// start is the opening argument. The word measures or events puts the cursor on that group
	start    string
	detailed bool
	hub      *cards.Hub
	list     *cards.List
	// overview, measures and events come from the last read
	overview *monitoringv1.OverviewResponse
	measures []*monitoringv1.Measure
	events   []*monitoringv1.Event
	loaded   bool
	err      error
	// The rows made from it, made again at each read
	lines []line
	rows  [][]string
	// Reads asked and the newest shown, so a read that answers after a later one is dropped
	asked, heard int
	watching     bool
	placed       bool
	// reading is the number of the busy note that shows while the user waits for a read
	reading int
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.detailed = p.start == "measures" || p.start == "events"
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Monitoring",
		Glyph:   t.Glyphs.Metrics,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{monitoringContext},
		Columns: []render.Column{{}, {Flex: 1}},
		Rows:    func() [][]string { return p.rows },
		Group: func(i int) string {
			if i < 0 || i >= len(p.lines) {
				return ""
			}
			return p.lines[i].group
		},
		Words: func(i int) string {
			if i < 0 || i >= len(p.lines) {
				return ""
			}
			return p.lines[i].words
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.lines) {
				return nil
			}
			return p.lines[i].detail
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.lines) {
				return nil
			}
			return p.lines[i].facts
		},
		// The line over the rows is static, whether the export is on sits in the frame's trailer, and why it is off or incomplete shows
		// under each export row, so no row moves when monitoring is read again
		Intro:   func() []string { return []string{privacy} },
		Status:  p.status,
		Empty:   func() string { return tui.Waiting(p.loaded, p.err, "No measures yet.") },
		OnFocus: func(*cards.List) tea.Cmd { return p.watch() },
		Free:    map[string]bool{"hub.refresh": true, "monitoring.test": true, "monitoring.token": true, "monitoring.settings": true, "monitoring.details": true},
		Hints: func(*cards.List, int) []wm.Hint {
			details := "show all"
			if p.detailed {
				details = "overview"
			}
			return []wm.Hint{{Action: "monitoring.test", Label: "test"}, {Action: "monitoring.token", Label: "token"},
				{Action: "monitoring.settings", Label: "settings"}, {Action: "monitoring.details", Label: details}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"monitoring.test": func(l *cards.List, _ int) tea.Cmd {
				where := "the collector"
				if p.overview != nil && len(p.overview.GetSignals()) > 0 {
					where = p.overview.GetSignals()[0].GetWhere()
				}
				l.Confirm(cards.Question{Text: "Send the current metrics and a test event to " + where + " now?", Verb: "Send"}, p.test)
				return nil
			},
			"monitoring.token": func(*cards.List, int) tea.Cmd { return p.token() },
			"monitoring.settings": func(*cards.List, int) tea.Cmd {
				return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, monitoringconfig.ExportKey))
			},
			"monitoring.details": func(*cards.List, int) tea.Cmd {
				p.detailed = !p.detailed
				if p.overview != nil {
					p.made()
					p.list.Refresh()
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.reading = p.hub.Busy("Reading monitoring...")
				return p.load()
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.reading = p.hub.Busy("Reading monitoring...")
	return tea.Batch(cmd, p.load(), p.watch())
}

// privacy is the line over the rows about what never leaves this computer.
const privacy = "Prompts, messages, tool input and output, paths and user-chosen names are never sent. Profiles, jobs and boards are " +
	"sent as ids, listed below."

// status returns the frame's trailer: whether the export is on and how often it sends metrics.
func (p *page) status() string {
	switch o := p.overview; {
	case o == nil:
		return ""
	case o.GetOn():
		return "Export on, metrics every " + strs.Span(o.GetInterval().AsDuration())
	}
	return "Export off"
}

// exported returns the lines under each export row: whether the export is on and where it goes, otherwise why not, and what keeps it from
// being complete.
func (p *page) exported() []string {
	t := p.kit.Env.Theme
	o := p.overview
	lines := []string{render.Dim(o.GetOff(), t)}
	if o.GetOn() {
		lines = []string{"This " + o.GetKind() + " sends metrics every " + strs.Span(o.GetInterval().AsDuration()) + " and events immediately."}
	}
	for _, problem := range o.GetProblems() {
		lines = append(lines, render.Warm(problem, t))
	}
	return lines
}

// load reads what the page shows again and ends a reading's busy note. A read that answers after one asked later is dropped. A failed
// read raises a toast with the reason when the failure is new or the user asked for the read.
func (p *page) load() tea.Cmd {
	p.asked++
	at := p.asked
	noted := p.hub.Waiting()
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		ctx := p.kit.Env.Ctx
		overview, err := p.service.Overview(ctx, &monitoringv1.OverviewRequest{})
		var measures *monitoringv1.MeasuresResponse
		var events *monitoringv1.EventsResponse
		if err == nil {
			measures, err = p.service.Measures(ctx, &monitoringv1.MeasuresRequest{})
		}
		if err == nil {
			events, err = p.service.Events(ctx, &monitoringv1.EventsRequest{})
		}
		return func() tea.Cmd {
			if at <= p.heard {
				return nil
			}
			p.heard = at
			p.hub.Over(p.reading)
			fresh := err != nil && (p.err == nil || lang.Reason(err) != lang.Reason(p.err))
			p.loaded, p.err = true, err
			if err == nil {
				p.overview, p.measures, p.events = overview, measures.GetMeasures(), events.GetEvents()
				p.made()
			}
			p.list.Refresh()
			if fresh || (err != nil && noted) {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// watch reads monitoring again every few seconds while the page is on screen
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !p.hub.Shown():
				p.watching = false
				return nil
			case p.hub.Waiting():
				return p.tick()
			}
			return tea.Batch(p.load(), p.tick())
		}
	})
}

// Sends a test and says how each signal went
func (p *page) test() tea.Cmd {
	p.hub.Busy("Sending a test to the collector...")
	return tui.Call(p.hub, func() (*monitoringv1.TestResponse, error) {
		return p.service.Test(p.kit.Env.Ctx, &monitoringv1.TestRequest{})
	}, func(response *monitoringv1.TestResponse) tea.Cmd {
		var went, failed []string
		for _, tried := range response.GetTried() {
			switch {
			case tried.GetSkipped():
			case tried.GetWent():
				went = append(went, tried.GetSignal())
			default:
				failed = append(failed, strs.Capital(tried.GetSignal())+": "+tried.GetSaid())
			}
		}
		if len(failed) > 0 {
			return tea.Batch(p.hub.Fail(strings.Join(failed, " ")), p.load())
		}
		if len(went) == 0 {
			return tea.Batch(p.hub.Fail("No signals were sent. Enable at least one signal in Collector export, then try again."), p.load())
		}
		return tea.Batch(p.hub.Done("The collector accepted the test signals: "+strs.And(went)+"."), p.load())
	})
}

// token copies the /metrics token, and the server creates the token first when it is missing
func (p *page) token() tea.Cmd {
	p.hub.Busy("Reading the token...")
	return tui.Call(p.hub, func() (*monitoringv1.TokenResponse, error) {
		return p.service.Token(p.kit.Env.Ctx, &monitoringv1.TokenRequest{})
	}, func(response *monitoringv1.TokenResponse) tea.Cmd {
		return tea.Batch(clip.Copy(response.GetToken()), p.hub.Done("Copied the /metrics token, stored as "+response.GetVariable()+
			" in the server profile's .env."), p.load())
	})
}

// Makes the rows again from what was read last
func (p *page) made() {
	t := p.kit.Env.Theme
	o := p.overview
	var lines []line
	export := "Export to a collector"
	exported := p.exported()
	for _, signal := range o.GetSignals() {
		state := ""
		switch {
		case !signal.GetSent():
			state = render.Dim("Left out by the settings", t)
		case signal.GetFailure() != "":
			state = render.Bad("Failing: "+signal.GetFailure(), t)
		case signal.GetLast() != nil:
			state = render.Good("Taken "+strs.Relative(signal.GetLast().AsTime()), t)
		case !o.GetOn():
			state = render.Dim("Not sent, the export is off", t)
		default:
			state = render.Dim("Nothing sent yet", t)
		}
		where := signal.GetWhere()
		if signal.GetStandard() {
			where += ", the standard address because none is set"
		}
		facts := []render.Fact{{Label: "Address", Value: where}, {Label: "Protocol", Value: protocol(signal.GetProtocol())},
			{Label: "Compression", Value: compressed(signal.GetCompression())}, {Label: "Headers", Value: strs.And(signal.GetHeaders())}}
		if signal.GetTried() != nil {
			// The counts run from this process's start
			facts = append(facts, render.Fact{Label: "Last tried", Value: strs.Relative(signal.GetTried().AsTime())},
				render.Fact{Label: "Taken", Value: strs.Number(float64(signal.GetTaken()))},
				render.Fact{Label: "Refused", Value: strs.Number(float64(signal.GetRefused()))},
				render.Fact{Label: "Lost in failed sends", Value: strs.Number(float64(signal.GetLost()))},
				render.Fact{Label: "Failed sends", Value: strs.Number(float64(signal.GetFailures()))})
		}
		lines = append(lines, line{group: export, cells: []string{strs.Capital(signal.GetName()), state}, detail: exported, facts: facts,
			words: signal.GetWhere()})
	}
	queued := strs.Count(int(o.GetQueued()), "event") + ", limit " + strs.Number(float64(o.GetQueue()))
	if o.GetDropped() > 0 {
		queued += render.Warm(", "+strs.Number(float64(o.GetDropped()))+" dropped as too many waited", t)
	}
	lines = append(lines, line{group: export, cells: []string{"Events waiting", queued}, detail: exported,
		facts: []render.Fact{{Label: "Request timeout", Value: strs.Span(o.GetTimeout().AsDuration())},
			{Label: "Retried for", Value: strs.Span(o.GetRetry().AsDuration())}, {Label: "Totals", Value: temporality(o.GetDelta())}}})
	scrape := render.Dim("Not served", t)
	detail := []string{render.Dim("Turn on Served under Monitoring in the settings to serve the measures for Prometheus.", t)}
	if o.GetScrape() {
		at := o.GetScrapeAt()
		if at == "" {
			at = "/metrics on icebath server"
		}
		scrape = render.Good("Served at "+at+", "+access(o.GetAccess()), t)
		detail = []string{render.Dim("Prometheus reads it with a scrape job for this address"+tokenWords(o.GetAccess(), o.GetToken())+".", t)}
	}
	lines = append(lines, line{group: "Scraping", cells: []string{"/metrics", scrape}, detail: detail})
	for _, id := range o.GetIds() {
		lines = append(lines, line{group: "Ids that leave this computer", cells: []string{id.GetWhat(), id.GetId()}, words: id.GetWhat(),
			detail: []string{render.Dim("Sent instead of the name, derived from a key in the settings folder.", t)}})
	}
	for _, attribute := range o.GetResource() {
		lines = append(lines, line{group: "Labels on every request", cells: []string{attribute.GetKey(), attribute.GetValue()}})
	}
	for _, unsent := range o.GetUnsent() {
		lines = append(lines, line{group: "Labels on every request", cells: []string{"Not sent", render.Warm(unsent, t)}})
	}
	totalPoints := 0
	for _, measure := range p.measures {
		totalPoints += len(measure.GetPoints())
	}
	if !p.detailed {
		if totalPoints > 0 || len(p.events) > 0 {
			hint := []string{render.Dim("Press Tab to inspect every metric and recent event.", t)}
			lines = append(lines,
				line{group: "Activity", cells: []string{"Metrics", strs.Count(totalPoints, "metric") + " recorded"}, detail: hint,
					words: "metrics measures"},
				line{group: "Activity", cells: []string{"Recent events", strs.Count(len(p.events), "event")}, detail: hint,
					words: "recent events"},
			)
		}
	} else {
		for _, measure := range p.measures {
			for _, point := range measure.GetPoints() {
				name := measure.GetName() + labels(point.GetLabels())
				lines = append(lines, line{group: "Measures", cells: []string{name, valued(point.GetValue(), measure.GetUnit())},
					detail: []string{render.Dim(strs.Full(measure.GetAbout())+" A "+measure.GetKind()+".", t)}, words: measure.GetAbout()})
			}
		}
		shown := 0
		for i := len(p.events) - 1; i >= 0 && shown < eventsShown; i-- {
			event := p.events[i]
			shown++
			said := event.GetName() + labels(event.GetLabels())
			if event.GetCause() != "" {
				said += ", " + event.GetCause()
			}
			cell := render.Dim(said, t)
			switch event.GetSeverity() {
			case "warning":
				cell = render.Warm(said, t)
			case "error":
				cell = render.Bad(said, t)
			}
			var values []render.Fact
			for _, value := range event.GetValues() {
				values = append(values, render.Fact{Label: value.GetName(), Value: strs.Number(value.GetValue())})
			}
			lines = append(lines, line{group: "Events, the newest first", cells: []string{event.GetAt().AsTime().Local().Format(time.TimeOnly), cell},
				facts: values, words: event.GetName()})
		}
	}
	p.lines = lines
	p.rows = make([][]string, len(lines))
	for i, l := range lines {
		p.rows[i] = l.cells
	}
	if !p.placed && p.start != "" {
		p.placed = true
		for i, l := range lines {
			if strings.HasPrefix(strings.ToLower(l.group), p.start) {
				p.list.Select(i)
				break
			}
		}
	}
}

// labels returns the labels for a point or an event in a form the user reads: each local value, with the sent value beside it when the
// two values differ
func labels(given []*monitoringv1.Label) string {
	if len(given) == 0 {
		return ""
	}
	parts := make([]string, len(given))
	for i, label := range given {
		parts[i] = label.GetName() + "=" + label.GetValue()
		if label.GetSent() != label.GetValue() {
			parts[i] += " (" + label.GetSent() + ")"
		}
	}
	return " {" + strings.Join(parts, ", ") + "}"
}

// valued returns a measure value in words for its unit
func valued(value float64, unit string) string {
	switch unit {
	case "By":
		return strs.Size(value)
	case "s":
		return strs.Rounded(time.Duration(value * float64(time.Second)))
	case "1", "":
		return strs.Number(value)
	}
	return strs.Number(value) + " " + strings.Trim(unit, "{}")
}

// protocol returns the protocol name in words for the user
func protocol(name string) string {
	switch name {
	case monitoringconfig.JSON:
		return "HTTP with JSON"
	case monitoringconfig.GRPC:
		return "gRPC"
	}
	return "HTTP"
}

// compressed returns whether the requests are compressed, in words.
func compressed(compression string) string {
	if compression == monitoringconfig.Gzip {
		return "gzip"
	}
	return "None"
}

// temporality returns how totals are sent, in words.
func temporality(delta bool) string {
	if delta {
		return "Growth since the last send"
	}
	return "Cumulative since the process started"
}

// Who may read /metrics, in words
func access(given string) string {
	switch given {
	case monitoringconfig.Open:
		return "open to anyone who reaches the server"
	case monitoringconfig.Local:
		return "local access without a token, remote access with one"
	}
	return "token required"
}

// tokenWords returns the words for the token that a scrape job sends, or an empty string when /metrics is open
func tokenWords(given string, set bool) string {
	switch {
	case given == monitoringconfig.Open:
		return ""
	case !set:
		return " and an access token, generated on first use (copy it here)"
	}
	return " and a Bearer token (copy it here)"
}
