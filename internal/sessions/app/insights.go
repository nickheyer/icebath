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
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of what the sessions of a profile came to lately, and the keymap context of its page
const (
	Insights        = "insights"
	insightsContext = "insights"
)

// Stretches of days the page shows, each followed by the next on the key that changes it, and the one it opens on
var insightSpans = []int{7, 30, 90, 365}

const insightDefault = 30

// Width of the longest bar of a chart
const insightBar = 30

// Width a saved report is laid out at
const insightWidth = 110

// Choice of every place, which the place picker offers first
const everyPlace = ""

func insightsScreen(service sessionsv1connect.SessionServiceClient) tui.Screen {
	return tui.Screen{
		ID:    Insights,
		Group: tui.GroupSessions,
		Order: 45,
		Title: "Insights",
		Short: "View recent agent usage",
		Slash: []string{"insights"},
		Usage: "[@profile] [days] [place]",
		Where: map[string]string{insightsContext: "insights page"},
		Actions: []keys.Action{
			{ID: "insights.days", Context: insightsContext, Label: "days", Doc: "Show a longer or shorter stretch of days", Default: []string{"d"}},
			{ID: "insights.place", Context: insightsContext, Label: "place", Doc: "Filter sessions by source",
				Default: []string{"s"}},
			{ID: "insights.open", Context: insightsContext, Label: "longest", Doc: "Open the longest session in the period",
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
						return kit.WM.Toast("/insights takes a number of days of 1 or more.", wm.Warn, wm.DefaultToastTTL)
					}
					days = n
					continue
				}
				if place != everyPlace {
					return kit.WM.Toast("/insights takes one place after the days.", wm.Warn, wm.DefaultToastTTL)
				}
				place = word
			}
			return (&insightsPage{kit: kit, service: service, profile: name, days: days, place: place}).open()
		},
	}
}

// The page of insights of one profile over a stretch of days
type insightsPage struct {
	kit     *tui.Kit
	service sessionsv1connect.SessionServiceClient
	// Profile whose sessions are read, the one in use when empty
	profile string
	days    int
	// Place whose sessions are counted alone, every place when empty
	place string
	hub   *cards.Hub
	page  *cards.Page
	found *sessionsv1.InsightsResponse
	// reading is the running read's busy note number, gen counts the reads so an older read's answer is dropped, and stop ends the running
	// read when a newer read starts or the dialog closes. Stop is nil while no read runs
	reading int
	gen     int
	stop    context.CancelFunc
	// What was read as it was last drawn, with the width and the look it was drawn at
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
			hints := []wm.Hint{{Action: "insights.days", Label: "last " + strs.Count(p.next(), "day")}, {Action: "insights.place", Label: "place"}}
			if p.found.GetLongest() != nil {
				hints = append(hints, wm.Hint{Action: "insights.open", Label: "longest"})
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
	// A read still running once the dialog closed is stopped, and its answer dropped
	p.hub.OnClose(func() tea.Cmd {
		p.end()
		return nil
	})
	return tea.Batch(p.kit.WM.ShowOverlay(p.hub), p.load())
}

// Stops the read under way, if one is, so its answer is dropped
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

// What a place is called, as the last answer names it. Its name where none does
func (p *insightsPage) placeTitle(name string) string {
	for _, source := range p.found.GetSources() {
		if strings.EqualFold(source.GetName(), name) || strings.EqualFold(source.GetTitle(), name) {
			return cmp.Or(source.GetTitle(), source.GetName())
		}
	}
	return name
}

// Stretch of days after the one shown, in the order of the spans, the first after a stretch none of them is
func (p *insightsPage) next() int {
	for i, days := range insightSpans {
		if days == p.days {
			return insightSpans[(i+1)%len(insightSpans)]
		}
	}
	return insightSpans[0]
}

// Offers every place sessions of the stretch came from, and shows the one picked. While one is picked the empty key shows them all again
func (p *insightsPage) pickPlace() tea.Cmd {
	var choices []tui.Choice
	for _, source := range p.found.GetSources() {
		choices = append(choices, tui.Choice{ID: source.GetName(), Title: cmp.Or(source.GetTitle(), source.GetName()),
			Detail: strs.Count(int(source.GetCount()), "session") + ", " + strs.Count(int(source.GetMessages()), "message")})
	}
	// The place picked stays a choice when the stretch holds none of its sessions, so the list can still be opened to show them all again
	if p.place != everyPlace && !slices.ContainsFunc(choices, func(choice tui.Choice) bool { return choice.ID == p.place }) {
		choices = append(choices, tui.Choice{ID: p.place, Title: p.placeTitle(p.place)})
	}
	if len(choices) == 0 {
		return p.hub.Say("Nothing to filter by.", cards.NoteInfo)
	}
	show := func(place string) tea.Cmd {
		p.place = place
		p.page.Retitle(p.title())
		return p.load()
	}
	ask := tui.Ask{Empty: func() tea.Cmd { return show(everyPlace) }}
	return p.kit.PickAsked(p.hub, ask, "Place", nil, "show", choices, p.place, func(choice tui.Choice) tea.Cmd { return show(choice.ID) })
}

// load reads the stretch's insights off the UI thread, with a busy note in the foot in the meantime. A read that still runs is stopped,
// because its stretch is no longer the requested stretch. A failed read raises a toast, and the page keeps what was read before.
func (p *insightsPage) load() tea.Cmd {
	p.end()
	gen, days, place := p.gen, p.days, p.place
	ctx, stop := context.WithCancel(p.kit.Env.Ctx)
	p.stop = stop
	p.reading = p.hub.Busy("Reading sessions from the last " + strs.Count(days, "day") + "...")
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
				return p.hub.Fail(tui.Reason(err))
			}
			p.found = found
			// The answer counted the requested place by its name, which replaces the user's typed place
			p.place = found.GetSource()
			p.page.Retitle(p.title())
			return nil
		}
	})
}

// lines returns the page's lines at the width: the last read's content, drawn once for each width and look and returned unchanged. A
// running read shows in the foot, and a failed one in a toast, so the lines never move for either.
func (p *insightsPage) lines(w int) []string {
	t := p.kit.Env.Theme
	if p.drawn.found != p.found || p.drawn.width != w || p.drawn.look != t.ID() {
		p.drawn.found, p.drawn.width, p.drawn.look, p.drawn.lines = p.found, w, t.ID(), p.body(p.found, w, t)
	}
	return p.drawn.lines
}

// Lines of what was read at the width, none before anything was
func (p *insightsPage) body(found *sessionsv1.InsightsResponse, w int, t theme.Theme) []string {
	if found == nil {
		return nil
	}
	scope := found.GetProfile() + ", the last " + strs.Count(int(found.GetDays()), "day")
	if found.GetSource() != "" {
		scope += ", " + p.placeTitle(found.GetSource()) + " only"
	}
	head := []string{render.Heading(scope, t)}
	if found.GetSessions() == 0 {
		return render.Blocks(head, []string{"No sessions in these days."})
	}
	lines := []string{
		fmt.Sprintf("%s on %s, with %s and %s.", strs.Count(int(found.GetSessions()), "session"), strs.Count(int(found.GetActiveDays()), "day"),
			strs.Count(int(found.GetMessages()), "message"), strs.Count(int(found.GetToolCalls()), "tool call")),
		fmt.Sprintf("%s tokens in and %s out over %s, %s of them read from the cache and %s written to it, %s of reasoning.",
			render.Tokens(int(found.GetInput())), render.Tokens(int(found.GetOutput())), strs.Count(int(found.GetCalls()), "model call"),
			render.Tokens(int(found.GetCached())), render.Tokens(int(found.GetCacheWrite())), render.Tokens(int(found.GetReasoning())))}
	if by := found.GetUserMessages() + found.GetAssistantMessages() + found.GetToolMessages(); by > 0 {
		said := fmt.Sprintf("You wrote %s, the agent %s, and tools gave %s.", strs.Count(int(found.GetUserMessages()), "message"),
			strs.Count(int(found.GetAssistantMessages()), "message"), strs.Count(int(found.GetToolMessages()), "result"))
		if found.GetSkillsRead() < found.GetSessions() {
			said += " Read from the newest " + strs.Count(int(found.GetSkillsRead()), "session") + "."
		}
		lines = append(lines, said)
	}
	if finished := found.GetFinished(); finished > 0 {
		active := time.Duration(found.GetActiveHours() * float64(time.Hour))
		lines = append(lines, fmt.Sprintf("The sessions that ended ran %s in all, %s on average.", render.Elapsed(active),
			render.Elapsed(active/time.Duration(finished))))
	}
	lines = append(lines, costLines(found, t)...)
	if longest := found.GetLongest(); longest != nil {
		lines = append(lines, render.Dim("The one with the most messages was "+cmp.Or(longest.GetTitle(), longest.GetId())+", with "+
			strs.Count(int(longest.GetMessages()), "message")+".", t))
	}
	days := weekdays(found.GetWeekdays(), w, t)
	if found.GetStreak() > 1 {
		days = append(days, render.Dim("The best streak was "+strs.Count(int(found.GetStreak()), "day")+" in a row.", t))
	}
	blocks := [][]string{head, lines, render.Section("Sessions a day", perDay(found.GetPerDay(), w, t), t),
		render.Section("Hour they started", hours(found.GetHours(), t), t), render.Section("Day of the week", days, t),
		modelTable(found.GetModels(), w, t)}
	places := make([]*sessionsv1.Tally, len(found.GetSources()))
	for i, source := range found.GetSources() {
		places[i] = &sessionsv1.Tally{Name: cmp.Or(source.GetTitle(), source.GetName()), Count: source.GetCount(), Tokens: source.GetTokens(),
			Cost: source.GetCost()}
	}
	tools := tallied("Tools", found.GetTools(), "Tool", false, w, t)
	if len(tools) > 0 && found.GetToolsRead() < found.GetSessions() {
		tools = append(tools, render.Dim("Read from the newest "+strs.Count(int(found.GetToolsRead()), "session")+".", t))
	}
	blocks = append(blocks, tallied("Places", places, "From", true, w, t), tools)
	blocks = append(blocks, skillLines(found.GetSkills(), w, t)...)
	folders := make([]*sessionsv1.Tally, len(found.GetDirectories()))
	for i, folder := range found.GetDirectories() {
		folders[i] = &sessionsv1.Tally{Name: fsx.Tilde(folder.GetName()), Count: folder.GetCount(), Tokens: folder.GetTokens(), Cost: folder.GetCost()}
	}
	blocks = append(blocks, tallied("Folders", folders, "Folder", true, w, t), notableLines(found.GetNotable(), w, t))
	return render.Blocks(blocks...)
}

// What the sessions cost: the estimate of the calls that could be priced, what the providers billed, the calls left out for want of a
// price, said rather than counted as nothing, and those a subscription covers
func costLines(found *sessionsv1.InsightsResponse, t theme.Theme) []string {
	var lines []string
	if found.GetCost() > 0 {
		lines = append(lines, "About "+render.Money(found.GetCost())+" spent, at the model prices in effect for each call.")
	}
	if found.GetActual() > 0 {
		lines = append(lines, "The providers billed "+render.Money(found.GetActual())+" where they said.")
	}
	if n := found.GetUnpriced(); n > 0 {
		lines = append(lines, render.Warm("Prices are unknown for "+strs.Count(int(n), "call")+" in "+
			strs.Count(int(found.GetUnpricedSessions()), "session")+", so these sums leave out their cost.", t))
	}
	if n := found.GetIncluded(); n > 0 {
		lines = append(lines, render.Dim("A subscription covered "+strs.Count(int(n), "call")+" in "+
			strs.Count(int(found.GetIncludedSessions()), "session")+", without per-token billing.", t))
	}
	return lines
}

// Cost of a model's calls as its cell shows it, and whether the dollars hold only some of its calls: nothing when none could be priced,
// included when a subscription covers them all
func modelCost(m *sessionsv1.ModelInsight) (string, bool) {
	switch {
	case m.GetCalls() > 0 && m.GetUnpriced() >= m.GetCalls():
		return "", false
	case m.GetCalls() > 0 && m.GetIncluded() >= m.GetCalls() && m.GetCost() == 0:
		return "included", false
	case m.GetUnpriced() > 0:
		return render.Money(m.GetCost()) + "*", true
	}
	return render.Money(m.GetCost()), false
}

// The table of what each model of each provider took, most tokens first, with the cost of each and a note for those priced in part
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
		model := m.GetModel()
		if tasks := m.GetTasks(); len(tasks) > 0 {
			model += " (" + strings.Join(tasks, ", ") + ")"
		}
		rows = append(rows, []string{model, m.GetProvider(), strs.Number(float64(m.GetSessions())), strs.Number(float64(m.GetCalls())),
			render.Tokens(int(m.GetInput())), render.Tokens(int(m.GetOutput())), render.Tokens(int(m.GetCacheRead())),
			render.Tokens(int(m.GetReasoning())), cost})
	}
	lines := strings.Split(render.Table(columns, rows, w, t), "\n")
	if part {
		lines = append(lines, render.Dim("* Some calls to this model have an unknown price, so they are not in the cost.", t))
	}
	return render.Section("Models", lines, t)
}

// skillLines returns two sections: the skills the agent loaded and changed through the skill tools, the most used first with each one's
// trend, then the profile's unused skills.
func skillLines(skills *sessionsv1.SkillsInsight, w int, t theme.Theme) [][]string {
	var lines []string
	if used := skills.GetUsed(); len(used) > 0 {
		columns := []render.Column{{Title: "Skill"}, {Title: "Loads", Right: true}, {Title: "Changes", Right: true},
			{Title: "Share", Right: true}, {Title: "Sessions", Right: true}, {Title: "Last"}, {Title: "Trend", Flex: 1}}
		var rows [][]string
		for _, skill := range used {
			rows = append(rows, []string{skill.GetName(), strs.Number(float64(skill.GetLoads())), strs.Number(float64(skill.GetEdits())),
				fmt.Sprintf("%.1f%%", skill.GetShare()), strs.Number(float64(skill.GetSessionCount())), render.When(skill.GetLast().AsTime()),
				render.Cool(render.Spark(skill.GetTrend(), t), t)})
		}
		lines = append(lines, strings.Split(render.Table(columns, rows, w, t), "\n")...)
		said := fmt.Sprintf("%s and %s across %s.", strs.Count(int(skills.GetLoads()), "load"), strs.Count(int(skills.GetEdits()), "change"),
			strs.Count(len(used), "skill"))
		if step := skills.GetStep(); step > 1 {
			said += " Each trend mark is " + strs.Count(int(step), "day") + "."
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
			last = "Last used " + render.When(at.AsTime()) + ", " + strs.Count(int(skill.GetUses()), "use") + " in all"
		}
		rows = append(rows, []string{skill.GetName(), render.Dim(last, t)})
	}
	idle := strings.Split(render.Table([]render.Column{{}, {Flex: 1}}, rows, w, t), "\n")
	return [][]string{render.Section("Skills", lines, t), render.Section("Skills not used in these days", idle, t)}
}

// The sessions that stood out, laid out as a table: the longest, and those with the most messages, tokens and tool calls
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
			label, value = "Longest", render.Elapsed(time.Duration(n.GetValue()*float64(time.Second)))
		case insights.MostMessages:
			label, value = "Most messages", strs.Count(int(n.GetValue()), "message")
		case insights.MostTokens:
			label, value = "Most tokens", render.Tokens(int(n.GetValue()))+" tokens"
		case insights.MostTools:
			label, value = "Most tool calls", strs.Count(int(n.GetValue()), "call")
		default:
			continue
		}
		rows = append(rows, []string{label, value, render.Dim(cmp.Or(session.GetTitle(), session.GetId())+", "+render.When(session.GetCreated().AsTime()), t)})
	}
	if len(rows) == 0 {
		return nil
	}
	columns := []render.Column{{}, {}, {Flex: 1}}
	return render.Section("Sessions that stood out", strings.Split(render.Table(columns, rows, w, t), "\n"), t)
}

// Asks where to save the insights read, then saves them: as JSON as the service answered for a file ending in .json, otherwise as the page
// reads
func (p *insightsPage) export() tea.Cmd {
	found := p.found
	if found == nil {
		return nil
	}
	name := "insights-" + cmp.Or(found.GetProfile(), "default") + "-" + strconv.Itoa(int(found.GetDays())) + "d"
	if found.GetSource() != "" {
		name += "-" + found.GetSource()
	}
	field := cards.Field{ID: "file", Label: "File", Value: name + ".md", Required: true, Select: true, Path: cards.PathFile,
		Help: "A name or a path. A name ending in .json is saved as JSON, anything else as text. A bare name goes in the app's " +
			"working folder."}
	return p.kit.Ask(p.hub, "Save the insights", field, "Save", func(text string) tea.Cmd {
		path := fsx.ExpandHome(strings.TrimSpace(text))
		if !filepath.IsAbs(path) {
			base := ""
			if p.kit.Env.WorkDir != nil {
				base = p.kit.Env.WorkDir()
			}
			if base == "" {
				base, _ = os.UserHomeDir()
			}
			path = filepath.Join(base, path)
		}
		var data []byte
		if strings.EqualFold(filepath.Ext(path), ".json") {
			var err error
			if data, err = (protojson.MarshalOptions{Multiline: true, Indent: "  "}).Marshal(found); err != nil {
				return p.hub.Fail(tui.Reason(err))
			}
		} else {
			var plain []string
			for _, line := range p.body(found, insightWidth, p.kit.Env.Theme) {
				plain = append(plain, strings.TrimRight(ansi.Strip(line), " "))
			}
			data = []byte(strings.Join(plain, "\n") + "\n")
		}
		if err := fsx.Write(path, data, 0o644); err != nil {
			return p.hub.Fail("The insights were not saved: " + strings.TrimSuffix(tui.Reason(err), ".") + ".")
		}
		return p.hub.Done("Saved the insights to " + fsx.Tilde(path) + ".")
	})
}

// perDay returns the sessions started each day as a row of bars of eight heights, cut to the newest days that fit the width, with the first
// and last day under its ends, space.Gap rows under the bars so the dates never touch them.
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

// A date of the insights as a user reads it, such as Jul 5
func shortDay(date string) string {
	if at, err := time.ParseInLocation(time.DateOnly, date, time.Local); err == nil {
		return at.Format("Jan 2")
	}
	return date
}

// hours returns the sessions started at each hour of the day as bars, with every sixth hour under its bar, space.Gap rows under the bars
// so the hours never touch them.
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

// weekdays returns the sessions started on each day of the week as a table of bars, Monday first.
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

// A table of tallies under a heading, the most counted first with a bar of each one's share, the rest counted under it. None for no tallies
func tallied(heading string, tallies []*sessionsv1.Tally, name string, sessions bool, w int, t theme.Theme) []string {
	if len(tallies) == 0 {
		return nil
	}
	top := tallies[0].GetCount()
	columns := []render.Column{{Title: name}, {Title: "Sessions", Right: true}, {Title: "Tokens", Right: true}, {Title: "Cost", Right: true},
		{Title: "", Flex: 1}}
	if !sessions {
		columns = []render.Column{{Title: name}, {Title: "Calls", Right: true}, {Title: "Share", Right: true}, {Title: "", Flex: 1}}
	}
	var rows [][]string
	for _, tally := range tallies {
		label := tally.GetName()
		if !sessions {
			rows = append(rows, []string{label, strs.Number(float64(tally.GetCount())), fmt.Sprintf("%.1f%%", tally.GetShare()),
				render.Cool(render.ShareBar(tally.GetCount(), top, insightBar, t), t)})
			continue
		}
		rows = append(rows, []string{label, strs.Number(float64(tally.GetCount())), render.Tokens(int(tally.GetTokens())), render.Money(tally.GetCost()),
			render.Cool(render.ShareBar(tally.GetCount(), top, insightBar, t), t)})
	}
	lines := strings.Split(render.Table(columns, rows, w, t), "\n")
	return render.Section(heading, lines, t)
}
