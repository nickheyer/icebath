package app

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/nickheyer/icebath/v2/internal/profile"
	sessionscli "github.com/nickheyer/icebath/v2/internal/sessions/cli"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Insights is the screen ID for profile usage insights. insightsContext is its keymap context.
const (
	Insights        = "insights"
	insightsContext = "insights"
)

// insightSpans lists selectable day spans cycled by the days action.
var insightSpans = []int{7, 30, 90, 365}

const insightDefault = 30
const insightBar = 30
const insightWidth = 110

// everyPlace represents all session sources in the source picker.
const everyPlace = ""

func insightsScreen(service sessionsv1connect.SessionServiceClient) tui.Screen {
	return tui.Screen{
		ID:    Insights,
		Group: tui.GroupSessions,
		Order: 45,
		Title: "Insights",
		Short: "View recent agent usage",
		Slash: []string{"insights"},
		Usage: "[@profile] [days] [source]",
		Where: map[string]string{insightsContext: "insights page"},
		Actions: []keys.Action{
			{ID: "insights.days", Context: insightsContext, Label: "days", Doc: "Show a longer or shorter stretch of days", Default: []string{"d"}},
			{ID: "insights.place", Context: insightsContext, Label: "source", Doc: "Filter sessions by source",
				Default: []string{"s"}},
			{ID: "insights.open", Context: insightsContext, Label: "longest session", Doc: "Open the longest session in the period",
				Default: []string{"o"}},
			{ID: "insights.export", Context: insightsContext, Label: "export", Doc: "Save the insights to a text or JSON file",
				Default: []string{"e"}},
		},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			days, place := insightDefault, everyPlace
			for _, word := range strings.Fields(rest) {
				if n, err := strconv.Atoi(word); err == nil {
					if n <= 0 {
						return kit.WM.Toast("/insights requires at least 1 day.", wm.Warn, wm.DefaultToastTTL)
					}
					days = n
					continue
				}
				if place != everyPlace {
					return kit.WM.Toast("/insights accepts at most one source filter.", wm.Warn, wm.DefaultToastTTL)
				}
				place = word
			}
			return (&insightsPage{kit: kit, service: service, profile: name, days: days, place: place}).open()
		},
	}
}

// insightsPage is the insights page for one profile over a span of days.
type insightsPage struct {
	kit     *tui.Kit
	service sessionsv1connect.SessionServiceClient
	// profile selects the profile for the sessions to read. Empty selects the profile in use.
	profile string
	days    int
	// place limits the counts to sessions from this source. Empty counts sessions from every source.
	place string
	hub   *cards.Hub
	page  *cards.Page
	found *sessionsv1.InsightsResponse
	// reading tracks the active busy indicator ID, gen discards stale responses, and stop cancels the in-flight request.
	reading int
	gen     int
	stop    context.CancelFunc
	// drawn caches rendered lines for the last (found, width, theme) tuple.
	drawn struct {
		found *sessionsv1.InsightsResponse
		width int
		look  theme.ID
		lines []string
	}
}

func (p *insightsPage) open() tea.Cmd {
	p.page = cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   p.title(),
		Key:     Insights,
		Context: insightsContext,
		Lines:   p.lines,
		Hints: func(*cards.Page) []wm.Hint {
			hints := []wm.Hint{{Action: "insights.days", Label: "last " + strs.Count(p.next(), "day")}, {Action: "insights.place", Label: "source"}}
			if p.found.GetLongest() != nil {
				hints = append(hints, wm.Hint{Action: "insights.open", Label: "longest session"})
			}
			if p.found != nil {
				hints = append(hints, wm.Hint{Action: "insights.export", Label: "export"})
			}
			return hints
		},
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"insights.days": func(*cards.Page) tea.Cmd {
				p.days = p.next()
				return p.load()
			},
			"insights.place": func(*cards.Page) tea.Cmd { return p.pickPlace() },
			"insights.open": func(*cards.Page) tea.Cmd {
				longest := p.found.GetLongest()
				if longest == nil {
					return nil
				}
				return tea.Batch(p.hub.Leave(), p.kit.OpenSession(longest.GetProfile(), longest.GetId()))
			},
			"insights.export": func(*cards.Page) tea.Cmd { return p.export() },
			"hub.refresh":     func(*cards.Page) tea.Cmd { return p.load() },
		},
	})
	p.hub = p.kit.Hub(Insights, p.page)
	p.hub.OnClose(func() tea.Cmd {
		p.end()
		return nil
	})
	return tea.Batch(p.kit.WM.ShowOverlay(p.hub), p.load())
}

// end cancels any in-flight request and advances gen so stale responses are ignored.
func (p *insightsPage) end() {
	p.gen++
	if p.stop != nil {
		p.stop()
		p.stop = nil
	}
}

func (p *insightsPage) title() string {
	title := "Insights"
	if p.profile != "" {
		title += " · " + p.profile
	}
	if p.place != everyPlace {
		title += " · " + p.placeTitle(p.place)
	}
	return title
}

// placeTitle returns the sanitized display title for source name, falling back to sanitized name.
func (p *insightsPage) placeTitle(name string) string {
	return placeTitleFor(p.found, name)
}

func placeTitleFor(found *sessionsv1.InsightsResponse, name string) string {
	for _, source := range found.GetSources() {
		if strings.EqualFold(source.GetName(), name) || strings.EqualFold(source.GetTitle(), name) {
			return cmp.Or(plain(source.GetTitle()), plain(source.GetName()))
		}
	}
	return plain(name)
}

// next returns the next day span in insightSpans after p.days.
func (p *insightsPage) next() int {
	for i, days := range insightSpans {
		if days == p.days {
			return insightSpans[(i+1)%len(insightSpans)]
		}
	}
	return insightSpans[0]
}

// pickPlace prompts the user to select a source filter or clear it to show all sources.
func (p *insightsPage) pickPlace() tea.Cmd {
	choices := p.places()
	if len(choices) == 0 {
		return p.hub.Say("No sources to filter by.", cards.NoteInfo)
	}
	show := func(place string) tea.Cmd {
		p.place = place
		p.page.Retitle(p.title())
		return p.load()
	}
	ask := tui.Ask{Empty: func() tea.Cmd { return show(everyPlace) }}
	return p.kit.PickAsked(p.hub, ask, "Source", nil, "show", choices, p.place, func(choice tui.Choice) tea.Cmd { return show(choice.ID) })
}

// places builds sanitized source picker choices, retaining the active filter even if absent from the current span.
func (p *insightsPage) places() []tui.Choice {
	var choices []tui.Choice
	for _, source := range p.found.GetSources() {
		choices = append(choices, tui.Choice{ID: source.GetName(), Title: cmp.Or(plain(source.GetTitle()), plain(source.GetName())),
			Detail: strs.Count(int(source.GetCount()), "session") + ", " + strs.Count(int(source.GetMessages()), "message")})
	}
	if p.place != everyPlace && !slices.ContainsFunc(choices, func(choice tui.Choice) bool { return choice.ID == p.place }) {
		choices = append(choices, tui.Choice{ID: p.place, Title: p.placeTitle(p.place)})
	}
	return choices
}

// load fetches insights asynchronously, canceling any previous request and preserving existing data on error.
func (p *insightsPage) load() tea.Cmd {
	p.end()
	gen, days, place := p.gen, p.days, p.place
	ctx, stop := context.WithCancel(p.kit.Env.Ctx)
	p.stop = stop
	p.reading = p.hub.Busy("Loading insights for the last " + strs.Count(days, "day") + "...")
	return tui.Async(func() func() tea.Cmd {
		defer stop()
		found, err := p.service.Insights(ctx, &sessionsv1.InsightsRequest{Profile: p.profile, Days: int32(days), Source: place})
		return func() tea.Cmd {
			if gen != p.gen {
				return nil
			}
			p.stop = nil
			p.hub.Over(p.reading)
			p.reading = 0
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			p.found = found
			// Canonicalize p.place to the resolved source name returned by the server.
			p.place = found.GetSource()
			p.page.Retitle(p.title())
			return nil
		}
	})
}

// lines returns cached rendered lines for width w and the active theme.
func (p *insightsPage) lines(w int) []string {
	t := p.kit.Env.Theme
	if p.drawn.found != p.found || p.drawn.width != w || p.drawn.look != t.ID() {
		p.drawn.found, p.drawn.width, p.drawn.look, p.drawn.lines = p.found, w, t.ID(), p.body(p.found, w, t)
	}
	return p.drawn.lines
}

// body renders the insights report lines for found at width w, or nil if found is nil.
func (p *insightsPage) body(found *sessionsv1.InsightsResponse, w int, t theme.Theme) []string {
	if found == nil {
		return nil
	}
	// Sanitize stored text fields (profile, sources, models, tools, skills, folders, titles) for safe terminal rendering.
	scope := plain(found.GetProfile()) + ", last " + strs.Count(int(found.GetDays()), "day")
	if found.GetSource() != "" {
		scope += ", " + placeTitleFor(found, found.GetSource()) + " only"
	}
	head := []string{render.Heading(scope, t)}
	if found.GetSessions() == 0 {
		return render.Blocks(head, []string{"No sessions in this period."})
	}
	lines := []string{
		fmt.Sprintf("%s across %s · %s · %s", strs.Count(int(found.GetSessions()), "session"), strs.Count(int(found.GetActiveDays()), "day"),
			strs.Count(int(found.GetMessages()), "message"), strs.Count(int(found.GetToolCalls()), "tool call")),
		fmt.Sprintf("Tokens: %s in, %s out (%s · %s cache read, %s cache write, %s reasoning)",
			render.Tokens(int(found.GetInput())), render.Tokens(int(found.GetOutput())), strs.Count(int(found.GetCalls()), "model call"),
			render.Tokens(int(found.GetCached())), render.Tokens(int(found.GetCacheWrite())), render.Tokens(int(found.GetReasoning())))}
	if by := found.GetUserMessages() + found.GetAssistantMessages() + found.GetToolMessages(); by > 0 {
		said := fmt.Sprintf("Messages: %s user, %s assistant, %s tool results", strs.Number(float64(found.GetUserMessages())),
			strs.Number(float64(found.GetAssistantMessages())), strs.Number(float64(found.GetToolMessages())))
		if found.GetSkillsRead() < found.GetSessions() {
			said += " (sampled from newest " + strs.Count(int(found.GetSkillsRead()), "session") + ")"
		}
		lines = append(lines, said)
	}
	if stored, shown := found.GetStoredMessages(), found.GetUserMessages()+found.GetAssistantMessages()+found.GetToolMessages(); stored > shown {
		said := fmt.Sprintf("Stored: %s, %s user, %s assistant, %s tool results, including rewound and hidden",
			strs.Count(int(stored), "message"), strs.Number(float64(found.GetStoredUserMessages())),
			strs.Number(float64(found.GetStoredAssistantMessages())), strs.Number(float64(found.GetStoredToolMessages())))
		if found.GetSkillsRead() < found.GetSessions() {
			said += " (sampled from newest " + strs.Count(int(found.GetSkillsRead()), "session") + ")"
		}
		lines = append(lines, render.Dim(said, t))
	}
	if finished := found.GetFinished(); finished > 0 {
		active := time.Duration(found.GetActiveHours() * float64(time.Hour))
		lines = append(lines, fmt.Sprintf("Completed duration: %s total, %s avg", strs.Elapsed(active),
			strs.Elapsed(active/time.Duration(finished))))
	}
	lines = append(lines, costLines(found, t)...)
	if longest := found.GetLongest(); longest != nil {
		lines = append(lines, render.Dim("Most messages: "+cmp.Or(sessionscli.Title(longest), sessionscli.ID(longest))+" ("+
			strs.Count(int(longest.GetMessages()), "message")+")", t))
	}
	days := weekdays(found.GetWeekdays(), w, t)
	if found.GetStreak() > 1 {
		days = append(days, render.Dim("Longest streak: "+strs.Count(int(found.GetStreak()), "day")+" consecutive", t))
	}
	blocks := [][]string{head, lines, render.Section("Daily sessions", perDay(found.GetPerDay(), w, t), t),
		render.Section("Start hour", hours(found.GetHours(), t), t), render.Section("Day of the week", days, t),
		modelTable(found.GetModels(), w, t)}
	places := make([]*sessionsv1.Tally, len(found.GetSources()))
	for i, source := range found.GetSources() {
		places[i] = &sessionsv1.Tally{Name: cmp.Or(plain(source.GetTitle()), plain(source.GetName())), Count: source.GetCount(),
			Tokens: source.GetTokens(), Cost: source.GetCost()}
	}
	tools := tallied("Tools", found.GetTools(), "Tool", "Calls", false, w, t)
	results := tallied("Stored tool results", found.GetToolResults(), "Tool", "Results", false, w, t)
	if found.GetToolsRead() < found.GetSessions() {
		sampled := render.Dim("Sampled from the newest "+strs.Count(int(found.GetToolsRead()), "session")+".", t)
		if len(tools) > 0 {
			tools = append(tools, sampled)
		}
		if len(results) > 0 {
			results = append(results, sampled)
		}
	}
	blocks = append(blocks, tallied("Sources", places, "Source", "Sessions", true, w, t), tools, results)
	blocks = append(blocks, skillLines(found.GetSkills(), w, t)...)
	folders := make([]*sessionsv1.Tally, len(found.GetDirectories()))
	for i, folder := range found.GetDirectories() {
		folders[i] = &sessionsv1.Tally{Name: plain(fsx.Tilde(folder.GetName())), Count: folder.GetCount(), Tokens: folder.GetTokens(),
			Cost: folder.GetCost()}
	}
	blocks = append(blocks, tallied("Folders", folders, "Folder", "Sessions", true, w, t), notableLines(found.GetNotable(), w, t))
	return render.Blocks(blocks...)
}

// costLines formats estimated cost, provider-billed cost, and notes for unpriced or subscription-covered calls.
func costLines(found *sessionsv1.InsightsResponse, t theme.Theme) []string {
	var lines []string
	if found.GetCost() > 0 {
		lines = append(lines, "Estimated cost: "+strs.Money(found.GetCost())+" (at per-call model rates)")
	}
	if found.GetActual() > 0 {
		lines = append(lines, "Provider billed: "+strs.Money(found.GetActual())+" (reported)")
	}
	if n := found.GetUnpriced(); n > 0 {
		lines = append(lines, render.Dim("Pricing unavailable for "+strs.Count(int(n), "call")+" across "+
			strs.Count(int(found.GetUnpricedSessions()), "session")+", so their cost is excluded.", t))
	}
	if n := found.GetIncluded(); n > 0 {
		lines = append(lines, render.Dim("Covered by subscription: "+strs.Count(int(n), "call")+" across "+
			strs.Count(int(found.GetIncludedSessions()), "session")+" (no per-token billing).", t))
	}
	return lines
}

// modelCost formats the table cost cell and reports whether only some calls had known pricing.
func modelCost(m *sessionsv1.ModelInsight) (string, bool) {
	switch {
	case m.GetCalls() > 0 && m.GetUnpriced() >= m.GetCalls():
		return "", false
	case m.GetCalls() > 0 && m.GetIncluded() >= m.GetCalls() && m.GetCost() == 0:
		return "included", false
	case m.GetUnpriced() > 0:
		return strs.Money(m.GetCost()) + "*", true
	}
	return strs.Money(m.GetCost()), false
}

// modelTable renders per-model usage and cost breakdown.
func modelTable(models []*sessionsv1.ModelInsight, w int, t theme.Theme) []string {
	if len(models) == 0 {
		return nil
	}
	columns := []render.Column{{Title: "Model"}, {Title: "Provider"}, {Title: "Sessions", Right: true, Rank: -1}, {Title: "Calls", Right: true, Rank: -2},
		{Title: "In", Right: true}, {Title: "Out", Right: true}, {Title: "Cached", Right: true, Rank: -3}, {Title: "Reasoning", Right: true, Rank: -4},
		{Title: "Cost", Right: true, Rank: 1}}
	var rows [][]string
	part := false
	for _, m := range models {
		cost, some := modelCost(m)
		part = part || some
		model := plain(m.GetModel())
		if tasks := m.GetTasks(); len(tasks) > 0 {
			named := make([]string, len(tasks))
			for i, task := range tasks {
				named[i] = plain(task)
			}
			model += " (" + strings.Join(named, ", ") + ")"
		}
		rows = append(rows, []string{model, plain(m.GetProvider()), strs.Number(float64(m.GetSessions())), strs.Number(float64(m.GetCalls())),
			render.Tokens(int(m.GetInput())), render.Tokens(int(m.GetOutput())), render.Tokens(int(m.GetCacheRead())),
			render.Tokens(int(m.GetReasoning())), cost})
	}
	lines := strings.Split(render.Table(columns, rows, w, t), "\n")
	if part {
		lines = append(lines, render.Dim("* Some calls to this model have unknown pricing and are excluded from the cost.", t))
	}
	return render.Section("Models", lines, t)
}

// skillLines renders used skills with trend sparklines and unused skills.
func skillLines(skills *sessionsv1.SkillsInsight, w int, t theme.Theme) [][]string {
	var lines []string
	if used := skills.GetUsed(); len(used) > 0 {
		columns := []render.Column{{Title: "Skill"}, {Title: "Loads", Right: true}, {Title: "Changes", Right: true},
			{Title: "Share", Right: true}, {Title: "Sessions", Right: true}, {Title: "Last"}, {Title: "Trend", Flex: 1}}
		var rows [][]string
		for _, skill := range used {
			rows = append(rows, []string{plain(skill.GetName()), strs.Number(float64(skill.GetLoads())), strs.Number(float64(skill.GetEdits())),
				fmt.Sprintf("%.1f%%", skill.GetShare()), strs.Number(float64(skill.GetSessionCount())), strs.When(skill.GetLast().AsTime()),
				render.Cool(render.Spark(skill.GetTrend(), t), t)})
		}
		lines = append(lines, strings.Split(render.Table(columns, rows, w, t), "\n")...)
		said := fmt.Sprintf("%s and %s across %s.", strs.Count(int(skills.GetLoads()), "load"), strs.Count(int(skills.GetEdits()), "change"),
			strs.Count(len(used), "skill"))
		if step := skills.GetStep(); step > 1 {
			said += " Each trend step covers " + strs.Count(int(step), "day") + "."
		}
		lines = append(lines, render.Dim(said, t))
	}
	unused := skills.GetUnused()
	if !skills.GetRead() || len(unused) == 0 {
		return [][]string{render.Section("Skills", lines, t)}
	}
	var rows [][]string
	for _, skill := range unused {
		last := "Never used"
		if at := skill.GetLast(); at != nil {
			last = "Last used " + strs.When(at.AsTime()) + ", " + strs.Count(int(skill.GetUses()), "use") + " total"
		}
		rows = append(rows, []string{plain(skill.GetName()), render.Dim(last, t)})
	}
	idle := strings.Split(render.Table([]render.Column{{}, {Flex: 1}}, rows, w, t), "\n")
	return [][]string{render.Section("Skills", lines, t), render.Section("Unused skills", idle, t)}
}

// notableLines renders the notable sessions table (longest, most messages, most tokens, most tool calls).
func notableLines(notable []*sessionsv1.NotableSession, w int, t theme.Theme) []string {
	if len(notable) == 0 {
		return nil
	}
	var rows [][]string
	for _, n := range notable {
		session := n.GetSession()
		label, value := "", ""
		switch n.GetKind() {
		case insights.Longest:
			label, value = "Longest", strs.Elapsed(time.Duration(n.GetValue()*float64(time.Second)))
		case insights.MostMessages:
			label, value = "Most messages", strs.Count(int(n.GetValue()), "message")
		case insights.MostTokens:
			label, value = "Most tokens", render.Tokens(int(n.GetValue()))+" tokens"
		case insights.MostTools:
			label, value = "Most tool calls", strs.Count(int(n.GetValue()), "call")
		default:
			continue
		}
		rows = append(rows, []string{label, value, render.Dim(cmp.Or(sessionscli.Title(session), sessionscli.ID(session))+", "+
			strs.When(session.GetCreated().AsTime()), t)})
	}
	if len(rows) == 0 {
		return nil
	}
	columns := []render.Column{{}, {}, {Flex: 1}}
	return render.Section("Notable sessions", strings.Split(render.Table(columns, rows, w, t), "\n"), t)
}

// export prompts for an output file path and writes insights as JSON (for .json) or plain text.
func (p *insightsPage) export() tea.Cmd {
	found := p.found
	if found == nil {
		return nil
	}
	name := "insights-" + cmp.Or(plain(found.GetProfile()), "default") + "-" + strconv.Itoa(int(found.GetDays())) + "d"
	if source := plain(found.GetSource()); source != "" {
		name += "-" + source
	}
	field := cards.Field{ID: "file", Label: "File", Value: name + ".md", Required: true, Select: true, Path: cards.PathFile,
		Help: "Filename or path. Files ending in .json save as JSON, and other paths save as text. Relative names save in the working folder."}
	return p.kit.Ask(p.hub, "Save insights", field, "Save", func(text string) tea.Cmd {
		base := ""
		if p.kit.Env.WorkDir != nil {
			base = p.kit.Env.WorkDir()
		}
		look := p.kit.Env.Theme
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (string, error) {
			path := fsx.ExpandHome(strings.TrimSpace(text))
			if !filepath.IsAbs(path) {
				dir := base
				if dir == "" {
					dir, _ = os.UserHomeDir()
				}
				path = filepath.Join(dir, path)
			}
			var data []byte
			if strings.EqualFold(filepath.Ext(path), ".json") {
				var err error
				if data, err = (protojson.MarshalOptions{Multiline: true, Indent: "  "}).Marshal(found); err != nil {
					return "", err
				}
			} else {
				var written []string
				for _, line := range p.body(found, insightWidth, look) {
					written = append(written, strings.TrimRight(ansi.Strip(line), " "))
				}
				data = []byte(strings.Join(written, "\n") + "\n")
			}
			if err := fsx.Write(path, data, 0o644); err != nil {
				return "", fmt.Errorf("Failed to save insights: %s.", strings.TrimSuffix(lang.Reason(err), "."))
			}
			return path, nil
		}, func(saved string) tea.Cmd {
			return p.hub.Done("Saved insights to " + fsx.Tilde(saved) + ".")
		})
	})
}

// perDay renders daily session counts as a sparkline with first and last day labels.
func perDay(days []*sessionsv1.Tally, w int, t theme.Theme) []string {
	if len(days) == 0 {
		return nil
	}
	room := max(w, 1)
	if len(days) > room {
		days = days[len(days)-room:]
	}
	counts := make([]int64, len(days))
	for i, day := range days {
		counts[i] = day.GetCount()
	}
	ends := render.Axis(len(days), render.Tick{Text: shortDay(days[0].GetName())},
		render.Tick{At: len(days), Text: shortDay(days[len(days)-1].GetName()), End: true})
	return render.Blocks([]string{render.Cool(render.Spark(counts, t), t)}, []string{render.Dim(ends, t)})
}

// shortDay formats an ISO date string as "Jan 2".
func shortDay(date string) string {
	if at, err := time.ParseInLocation(time.DateOnly, date, time.Local); err == nil {
		return at.Format("Jan 2")
	}
	return plain(date)
}

// hours renders hourly session start counts as a sparkline with 6-hour axis labels.
func hours(counts []int64, t theme.Theme) []string {
	if len(counts) != 24 {
		return nil
	}
	var ticks []render.Tick
	for hour := 0; hour < 24; hour += 6 {
		ticks = append(ticks, render.Tick{At: hour, Text: fmt.Sprintf("%02d", hour)})
	}
	return render.Blocks([]string{render.Cool(render.Spark(counts, t), t)}, []string{render.Dim(render.Axis(len(counts), ticks...), t)})
}

// weekdays renders a Monday-first table of session counts by day of week.
func weekdays(counts []int64, w int, t theme.Theme) []string {
	if len(counts) != 7 {
		return nil
	}
	top := int64(0)
	for _, n := range counts {
		top = max(top, n)
	}
	rows := make([][]string, 7)
	for i := range 7 {
		day := (i + 1) % 7
		n := counts[day]
		rows[i] = []string{time.Weekday(day).String()[:3], render.Cool(render.ShareBar(n, top, insightBar, t), t), render.Dim(strs.Number(float64(n)), t)}
	}
	return strings.Split(render.Table([]render.Column{{}, {}, {Right: true}}, rows, w, t), "\n")
}

// tallied renders a tally list as a sectioned table (showing tokens and cost when sessions is true, otherwise share percentage).
func tallied(heading string, tallies []*sessionsv1.Tally, name, counts string, sessions bool, w int, t theme.Theme) []string {
	if len(tallies) == 0 {
		return nil
	}
	top := tallies[0].GetCount()
	columns := []render.Column{{Title: name}, {Title: counts, Right: true}, {Title: "Tokens", Right: true}, {Title: "Cost", Right: true},
		{Title: "", Flex: 1}}
	if !sessions {
		columns = []render.Column{{Title: name}, {Title: counts, Right: true}, {Title: "Share", Right: true}, {Title: "", Flex: 1}}
	}
	var rows [][]string
	for _, tally := range tallies {
		label := plain(tally.GetName())
		if !sessions {
			rows = append(rows, []string{label, strs.Number(float64(tally.GetCount())), fmt.Sprintf("%.1f%%", tally.GetShare()),
				render.Cool(render.ShareBar(tally.GetCount(), top, insightBar, t), t)})
			continue
		}
		rows = append(rows, []string{label, strs.Number(float64(tally.GetCount())), render.Tokens(int(tally.GetTokens())), strs.Money(tally.GetCost()),
			render.Cool(render.ShareBar(tally.GetCount(), top, insightBar, t), t)})
	}
	lines := strings.Split(render.Table(columns, rows, w, t), "\n")
	return render.Section(heading, lines, t)
}
