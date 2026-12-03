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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of monitoring
const Screen = "monitoring"

// Keymap context of the rows of monitoring
const monitoringContext = "monitoring"

// How often what monitoring shows is read again while it is in view
const refresh = 5 * time.Second

// Events shown, the newest first
const eventsShown = 100

var monitoringKeys = []keys.Action{
	{ID: "monitoring.test", Context: monitoringContext, Label: "test", Doc: "Send a test to the collector now, whether the export is on or not",
		Default: []string{"t"}},
	{ID: "monitoring.token", Context: monitoringContext, Label: "token", Doc: "Copy the token /metrics takes, made when there is none",
		Default: []string{"c"}},
	{ID: "monitoring.settings", Context: monitoringContext, Label: "settings", Doc: "Open the settings of monitoring",
		Default: []string{"s"}},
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
		Short:   "What icebath sends to a collector, the measures as they stand and the last events",
		Slash:   []string{"monitoring"},
		Usage:   "[measures | events]",
		Actions: monitoringKeys,
		Where:   map[string]string{monitoringContext: "monitoring"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			return (&page{kit: kit, service: service, start: strings.ToLower(strings.TrimSpace(argument))}).open()
		},
	}}
}

// One row of the page: the group it sits under, its cells, the lines shown under the list while it is in hand, and the words a filter reads
type line struct {
	group  string
	cells  []string
	detail []string
	words  string
}

// Monitoring as the page shows it: the export and how each signal went, the scrape, the ids and labels that leave this computer, the
// measures as they stand and the events told lately, read again while in view
type page struct {
	kit     *tui.Kit
	service monitoringv1connect.MonitoringServiceClient
	// What the page was opened on: measures or events puts the cursor there
	start string
	hub   *cards.Hub
	list  *cards.List
	// What was read last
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
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Monitoring",
		Glyph:   t.Glyphs.Metrics,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{monitoringContext},
		Columns: []render.Column{{Max: 48}, {Flex: 1}},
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
		Intro: p.intro,
		Banner: func() string {
			if p.err != nil {
				return render.Bad(tui.Reason(p.err), p.kit.Env.Theme)
			}
			return ""
		},
		Empty:   func() string { return tui.Waiting(p.loaded, p.err, "Nothing to show yet.") },
		OnFocus: func(*cards.List) tea.Cmd { return p.watch() },
		Free:    map[string]bool{"hub.refresh": true, "monitoring.test": true, "monitoring.token": true, "monitoring.settings": true},
		Hints: func(*cards.List, int) []wm.Hint {
			return []wm.Hint{{Action: "monitoring.test", Label: "test"}, {Action: "monitoring.token", Label: "token"},
				{Action: "monitoring.settings", Label: "settings"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"monitoring.test": func(l *cards.List, _ int) tea.Cmd {
				where := "the collector"
				if p.overview != nil && len(p.overview.GetSignals()) > 0 {
					where = p.overview.GetSignals()[0].GetWhere()
				}
				l.Confirm(cards.Question{Text: "Send the measures as they stand and a test event to " + where + " now?", Verb: "Send"}, p.test)
				return nil
			},
			"monitoring.token": func(*cards.List, int) tea.Cmd { return p.token() },
			"monitoring.settings": func(*cards.List, int) tea.Cmd {
				return tea.Batch(p.hub.Leave(), p.kit.Open(configapp.Settings, monitoringconfig.ExportKey))
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading monitoring...")
				return p.load()
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Reading monitoring...")
	return tea.Batch(cmd, p.load(), p.watch())
}

// Lines above the rows: whether the export is on and where it goes, else why not, and what keeps it from being whole
func (p *page) intro() []string {
	t := p.kit.Env.Theme
	o := p.overview
	if o == nil {
		return nil
	}
	var lines []string
	switch {
	case o.GetOn():
		lines = append(lines, render.Good("The export is on: this "+o.GetKind()+" sends what it measures and tells every "+
			strs.Span(o.GetInterval().AsDuration())+", and its events as they come.", t))
	default:
		lines = append(lines, render.Dim(o.GetOff()+" "+p.kit.Env.Keys.Display("monitoring.test")+" sends a test all the same.", t))
	}
	for _, problem := range o.GetProblems() {
		lines = append(lines, render.Warm(problem, t))
	}
	lines = append(lines, render.Dim("Prompts, messages, what tools read or write, paths and names a person gave never leave: a profile, a job "+
		"or a board leaves as an id, listed below.", t))
	return lines
}

// Reads what the page shows again; a read that answers after one asked later is dropped
func (p *page) load() tea.Cmd {
	p.asked++
	at := p.asked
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
			p.hub.Quiet()
			p.loaded, p.err = true, err
			if err == nil {
				p.overview, p.measures, p.events = overview, measures.GetMeasures(), events.GetEvents()
				p.made()
			}
			p.list.Refresh()
			return nil
		}
	})
}

// Reads again every little while, while the page is in view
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
			return tea.Batch(p.hub.Fail("The settings leave every signal out, so nothing was sent."), p.load())
		}
		return tea.Batch(p.hub.Done("The collector took the test: "+strs.And(went)+"."), p.load())
	})
}

// Copies the token /metrics takes, made when there is none
func (p *page) token() tea.Cmd {
	p.hub.Busy("Reading the token...")
	return tui.Call(p.hub, func() (*monitoringv1.TokenResponse, error) {
		return p.service.Token(p.kit.Env.Ctx, &monitoringv1.TokenRequest{})
	}, func(response *monitoringv1.TokenResponse) tea.Cmd {
		return tea.Batch(clip.Copy(response.GetToken()), p.hub.Done("Copied the token of /metrics, kept as "+response.GetVariable()+
			" in the .env of the profile the server runs on."), p.load())
	})
}

// Makes the rows anew from what was read last
func (p *page) made() {
	t := p.kit.Env.Theme
	o := p.overview
	var lines []line
	export := "Export to a collector"
	for _, signal := range o.GetSignals() {
		state := ""
		switch {
		case !signal.GetSent():
			state = render.Dim("Left out by the settings", t)
		case signal.GetFailure() != "":
			state = render.Bad("Failing: "+signal.GetFailure(), t)
		case signal.GetLast() != nil:
			state = render.Good("Taken "+render.Relative(signal.GetLast().AsTime()), t)
		case !o.GetOn():
			state = render.Dim("Not sent, the export is off", t)
		default:
			state = render.Dim("Nothing sent yet", t)
		}
		where := signal.GetWhere()
		if signal.GetStandard() {
			where += ", the standard address as none is set"
		}
		detail := []string{render.Dim("To "+where+" over "+protocol(signal.GetProtocol())+", "+compressed(signal.GetCompression())+".", t)}
		if headers := signal.GetHeaders(); len(headers) > 0 {
			detail = append(detail, render.Dim("Each request carries the headers "+strs.And(headers)+".", t))
		}
		if signal.GetTried() != nil {
			detail = append(detail, render.Dim("Last tried "+render.Relative(signal.GetTried().AsTime())+". Since this process started: "+
				strs.Number(float64(signal.GetTaken()))+" taken, "+strs.Number(float64(signal.GetRefused()))+" refused, "+
				strs.Number(float64(signal.GetLost()))+" dropped as their send failed, "+strs.Count(int(signal.GetFailures()), "failed send")+".", t))
		}
		lines = append(lines, line{group: export, cells: []string{strs.Capital(signal.GetName()), state}, detail: detail,
			words: signal.GetWhere()})
	}
	queued := strs.Count(int(o.GetQueued()), "event") + " waiting of " + strs.Number(float64(o.GetQueue()))
	if o.GetDropped() > 0 {
		queued += render.Warm(", "+strs.Number(float64(o.GetDropped()))+" dropped as too many waited", t)
	}
	lines = append(lines, line{group: export, cells: []string{"Events waiting", queued},
		detail: []string{render.Dim("Requests may take "+strs.Span(o.GetTimeout().AsDuration())+"; a failed batch is tried again for "+
			strs.Span(o.GetRetry().AsDuration())+". Totals are sent "+temporality(o.GetDelta())+".", t)}})
	scrape := render.Dim("Not served", t)
	detail := []string{render.Dim("Turn on Served under Monitoring in the settings to serve the measures for Prometheus.", t)}
	if o.GetScrape() {
		at := o.GetScrapeAt()
		if at == "" {
			at = "/metrics of icebath server"
		}
		scrape = render.Good("Served at "+at+", "+access(o.GetAccess()), t)
		detail = []string{render.Dim("Prometheus reads it with a scrape job of this address"+tokenWords(o.GetAccess(), o.GetToken())+".", t)}
	}
	lines = append(lines, line{group: "Scraping", cells: []string{"/metrics", scrape}, detail: detail})
	for _, id := range o.GetIds() {
		lines = append(lines, line{group: "Ids that leave this computer", cells: []string{id.GetWhat(), id.GetId()}, words: id.GetWhat(),
			detail: []string{render.Dim("What leaves in place of the name, made with a key kept in the settings folder.", t)}})
	}
	for _, attribute := range o.GetResource() {
		lines = append(lines, line{group: "Labels of every request", cells: []string{attribute.GetKey(), attribute.GetValue()}})
	}
	for _, unsent := range o.GetUnsent() {
		lines = append(lines, line{group: "Labels of every request", cells: []string{"Not sent", render.Warm(unsent, t)}})
	}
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
		var values []string
		for _, value := range event.GetValues() {
			values = append(values, value.GetName()+" "+strs.Number(value.GetValue()))
		}
		var detail []string
		if len(values) > 0 {
			detail = append(detail, render.Dim(strings.Join(values, " · "), t))
		}
		lines = append(lines, line{group: "Events, the newest first", cells: []string{event.GetAt().AsTime().Local().Format(time.TimeOnly), cell},
			detail: detail, words: event.GetName()})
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

// Labels of a point or an event as a person reads them, each value as it is here, the one it leaves as beside it when that differs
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

// A value of a measure in the words of its unit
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

// A protocol as a person reads it
func protocol(name string) string {
	switch name {
	case monitoringconfig.JSON:
		return "HTTP with JSON"
	case monitoringconfig.GRPC:
		return "gRPC"
	}
	return "HTTP"
}

// Whether the requests are compressed, in words
func compressed(compression string) string {
	if compression == monitoringconfig.Gzip {
		return "gzipped"
	}
	return "not compressed"
}

// How totals are sent, in words
func temporality(delta bool) string {
	if delta {
		return "as what they grew by since the last send"
	}
	return "as they stand since the process started"
}

// Who may read /metrics, in words
func access(given string) string {
	switch given {
	case monitoringconfig.Open:
		return "open to anyone who reaches the server"
	case monitoringconfig.Local:
		return "open to this computer, the token from any other"
	}
	return "with the token"
}

// What a scrape job carries, in words
func tokenWords(given string, set bool) string {
	switch {
	case given == monitoringconfig.Open:
		return ""
	case !set:
		return " and the token, made the first time it is asked for: copy it here"
	}
	return " and the token as a bearer token: copy it here"
}
