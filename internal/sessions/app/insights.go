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

// Rows of a table the page shows at most, the rest counted under it
const insightRows = 8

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
	err   error
	// A read under way, when it started, and a count of reads so an answer to an older one is dropped. And what ends the read under way,
	// which a newer read or the dialog closing stops, nil while none runs
	reading bool
	started time.Time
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
		Frame: func() (int, bool) {
			if !p.reading {
				return -1, false
			}
			return cards.SpinFrame(p.started), true
		},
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

// Reads the insights of the stretch off the UI thread, the page showing a spinner meanwhile. A read still under way is stopped, as its
// stretch is no longer the one asked for
func (p *insightsPage) load() tea.Cmd {
	p.end()
	gen, days, place := p.gen, p.days, p.place
	ctx, stop := context.WithCancel(p.kit.Env.Ctx)
	p.stop = stop
	p.reading, p.started, p.err = true, time.Now(), nil
	return tui.Async(func() func() tea.Cmd {
		defer stop()
		found, err := p.service.Insights(ctx, &sessionsv1.InsightsRequest{Profile: p.profile, Days: int32(days), Source: place})
		return func() tea.Cmd {
			if gen != p.gen {
				return nil
			}
			p.stop = nil
			p.reading, p.err = false, err
			if err == nil {
				p.found = found
				// The place asked for as a user wrote it is the one the answer counted, by its name
				p.place = found.GetSource()
				p.page.Retitle(p.title())
			}
			return nil
		}
	})
}

// Lines of the page at the width: a spinner while it reads over what was read before, or why it could not be read. What was read is drawn
// once for each width and look, and handed back as drawn while nothing is read, not made again on every frame
func (p *insightsPage) lines(w int) []string {
	t := p.kit.Env.Theme
	if p.err != nil {
		return []string{render.Bad(tui.Reason(p.err), t)}
	}
	if p.drawn.found != p.found || p.drawn.width != w || p.drawn.look != t.ID() {
		p.drawn.found, p.drawn.width, p.drawn.look, p.drawn.lines = p.found, w, t.ID(), p.body(p.found, w, t)
	}
	if !p.reading {
		return p.drawn.lines
	}
	return append([]string{cards.Spinning("Reading sessions from the last "+strs.Count(p.days, "day")+"...", p.started, t), ""},
		p.drawn.lines...)
}

// Lines of what was read at the width, none before anything was
func (p *insightsPage) body(found *sessionsv1.InsightsResponse, w int, t theme.Theme) []string {
	var lines []string
	if found == nil {
		return lines
	}
	scope := found.GetProfile() + ", the last " + strs.Count(int(found.GetDays()), "day")
	if found.GetSource() != "" {
		scope += ", " + p.placeTitle(found.GetSource()) + " alone"
	}
	lines = append(lines, render.Heading(scope, t))
	if found.GetSessions() == 0 {
		return append(lines, "", "No session was used in these days.")
	}
	lines = append(lines, "",
		fmt.Sprintf("%s on %s, with %s and %s.", strs.Count(int(found.GetSessions()), "session"), strs.Count(int(found.GetActiveDays()), "day"),
			strs.Count(int(found.GetMessages()), "message"), strs.Count(int(found.GetToolCalls()), "tool call")),
		fmt.Sprintf("%s tokens in and %s out over %s, %s of them read from the cache and %s written to it, %s of reasoning.",
			render.Tokens(int(found.GetInput())), render.Tokens(int(found.GetOutput())), strs.Count(int(found.GetCalls()), "model call"),
			render.Tokens(int(found.GetCached())), render.Tokens(int(found.GetCacheWrite())), render.Tokens(int(found.GetReasoning()))))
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
	lines = append(lines, "", render.Group("Sessions a day", t))
	lines = append(lines, perDay(found.GetPerDay(), w, t)...)
	lines = append(lines, "", render.Group("Hour they started", t))
	lines = append(lines, hours(found.GetHours(), t)...)
	lines = append(lines, "", render.Group("Day of the week", t))
	lines = append(lines, weekdays(found.GetWeekdays(), t)...)
	if found.GetStreak() > 1 {
		lines = append(lines, render.Dim("The best streak was "+strs.Count(int(found.GetStreak()), "day")+" in a row.", t))
	}
	lines = append(lines, modelTable(found.GetModels(), w, t)...)
	places := make([]*sessionsv1.Tally, len(found.GetSources()))
	for i, source := range found.GetSources() {
		places[i] = &sessionsv1.Tally{Name: cmp.Or(source.GetTitle(), source.GetName()), Count: source.GetCount(), Tokens: source.GetTokens(),
			Cost: source.GetCost()}
	}
	lines = append(lines, tallied("Places", places, "From", true, w, t)...)
	tools := tallied("Tools", found.GetTools(), "Tool", false, w, t)
	if len(tools) > 0 && found.GetToolsRead() < found.GetSessions() {
		tools = append(tools, render.Dim("Read from the newest "+strs.Count(int(found.GetToolsRead()), "session")+".", t))
	}
	lines = append(lines, tools...)
	lines = append(lines, skillLines(found.GetSkills(), w, t)...)
	folders := make([]*sessionsv1.Tally, len(found.GetDirectories()))
	for i, folder := range found.GetDirectories() {
		folders[i] = &sessionsv1.Tally{Name: fsx.Tilde(folder.GetName()), Count: folder.GetCount(), Tokens: folder.GetTokens(), Cost: folder.GetCost()}
	}
	lines = append(lines, tallied("Folders", folders, "Folder", true, w, t)...)
	return append(lines, notableLines(found.GetNotable(), w, t)...)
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
		lines = append(lines, render.Warm(strs.Count(int(n), "call")+" of "+strs.Count(int(found.GetUnpricedSessions()), "session")+
			" had no price known, so what they cost is not in these sums.", t))
	}
	if n := found.GetIncluded(); n > 0 {
		lines = append(lines, render.Dim(strs.Count(int(n), "call")+" of "+strs.Count(int(found.GetIncludedSessions()), "session")+
			" were covered by a subscription, which bills no tokens.", t))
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
	columns := []render.Column{{Title: "Model", Max: 36}, {Title: "Provider", Max: 18}, {Title: "Sessions", Right: true}, {Title: "Calls", Right: true},
		{Title: "In", Right: true}, {Title: "Out", Right: true}, {Title: "Cached", Right: true}, {Title: "Reasoning", Right: true},
		{Title: "Cost", Right: true}}
	var rows [][]string
	part := false
	for _, m := range models[:min(insightRows, len(models))] {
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
	lines := append([]string{"", render.Group("Models", t)}, strings.Split(render.Table(columns, rows, w, t), "\n")...)
	if rest := len(models) - insightRows; rest > 0 {
		lines = append(lines, render.Dim("And "+strs.Number(float64(rest))+" more.", t))
	}
	if part {
		lines = append(lines, render.Dim("* Some calls to this model had no known price, so they are not in the cost.", t))
	}
	return lines
}

// The skills the agent loaded and changed through the skill tools, the most first, each with its trend over the stretch, then those of the
// profile nothing used
func skillLines(skills *sessionsv1.SkillsInsight, w int, t theme.Theme) []string {
	var lines []string
	if used := skills.GetUsed(); len(used) > 0 {
		columns := []render.Column{{Title: "Skill", Max: 36}, {Title: "Loads", Right: true}, {Title: "Changes", Right: true},
			{Title: "Share", Right: true}, {Title: "Sessions", Right: true}, {Title: "Last"}, {Title: "Trend", Flex: 1}}
		var rows [][]string
		for _, skill := range used[:min(insightRows, len(used))] {
			rows = append(rows, []string{skill.GetName(), strs.Number(float64(skill.GetLoads())), strs.Number(float64(skill.GetEdits())),
				fmt.Sprintf("%.1f%%", skill.GetShare()), strs.Number(float64(skill.GetSessionCount())), render.When(skill.GetLast().AsTime()),
				render.Cool(render.Spark(skill.GetTrend(), t), t)})
		}
		lines = append(lines, "", render.Group("Skills", t))
		lines = append(lines, strings.Split(render.Table(columns, rows, w, t), "\n")...)
		if rest := len(used) - insightRows; rest > 0 {
			lines = append(lines, render.Dim("And "+strs.Number(float64(rest))+" more.", t))
		}
		said := fmt.Sprintf("%s and %s of %s.", strs.Count(int(skills.GetLoads()), "load"), strs.Count(int(skills.GetEdits()), "change"),
			strs.Count(len(used), "skill"))
		if step := skills.GetStep(); step > 1 {
			said += " Each trend mark is " + strs.Count(int(step), "day") + "."
		}
		lines = append(lines, render.Dim(said, t))
	}
	unused := skills.GetUnused()
	if !skills.GetRead() || len(unused) == 0 {
		return lines
	}
	lines = append(lines, "", render.Group("Skills not used in these days", t))
	for _, skill := range unused[:min(insightRows, len(unused))] {
		last := "never used"
		if at := skill.GetLast(); at != nil {
			last = "last used " + render.When(at.AsTime()) + ", " + strs.Count(int(skill.GetUses()), "use") + " in all"
		}
		lines = append(lines, skill.GetName()+render.Dim("  "+last, t))
	}
	if rest := len(unused) - insightRows; rest > 0 {
		lines = append(lines, render.Dim("And "+strs.Number(float64(rest))+" more, of "+strs.Count(int(skills.GetKnown()), "skill")+" in all.", t))
	}
	return lines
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
	return append([]string{"", render.Group("Sessions that stood out", t)}, strings.Split(render.Table(columns, rows, w, t), "\n")...)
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

// The sessions started each day as a row of bars of eight heights, the first and last day under it, cut to the newest days that fit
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
	first, last := shortDay(days[0].GetName()), shortDay(days[len(days)-1].GetName())
	gap := max(len(days)-len(first)-len(last), 1)
	return []string{render.Cool(render.Spark(counts, t), t), render.Dim(first+strings.Repeat(" ", gap)+last, t)}
}

// A date of the insights as a user reads it, such as Jul 5
func shortDay(date string) string {
	if at, err := time.ParseInLocation(time.DateOnly, date, time.Local); err == nil {
		return at.Format("Jan 2")
	}
	return date
}

// The sessions started at each hour of the day as bars, with the hours under them every six
func hours(counts []int64, t theme.Theme) []string {
	if len(counts) != 24 {
		return nil
	}
	var marks strings.Builder
	for hour := 0; hour < 24; hour += 6 {
		marks.WriteString(fmt.Sprintf("%-6s", fmt.Sprintf("%02d", hour)))
	}
	return []string{render.Cool(render.Spark(counts, t), t), render.Dim(strings.TrimRight(marks.String(), " "), t)}
}

// The sessions started on each day of the week as a bar each, Monday first
func weekdays(counts []int64, t theme.Theme) []string {
	if len(counts) != 7 {
		return nil
	}
	top := int64(0)
	for _, n := range counts {
		top = max(top, n)
	}
	var out []string
	for i := range 7 {
		day := (i + 1) % 7
		n := counts[day]
		out = append(out, fmt.Sprintf("%s  %s %s", time.Weekday(day).String()[:3], render.Cool(render.ShareBar(n, top, insightBar, t), t),
			render.Dim(strs.Number(float64(n)), t)))
	}
	return out
}

// A table of tallies under a heading, the most counted first with a bar of each one's share, the rest counted under it. None for no tallies
func tallied(heading string, tallies []*sessionsv1.Tally, name string, sessions bool, w int, t theme.Theme) []string {
	if len(tallies) == 0 {
		return nil
	}
	top := tallies[0].GetCount()
	columns := []render.Column{{Title: name, Max: 40}, {Title: "Sessions", Right: true}, {Title: "Tokens", Right: true}, {Title: "Cost", Right: true},
		{Title: "", Flex: 1}}
	if !sessions {
		columns = []render.Column{{Title: name, Max: 40}, {Title: "Calls", Right: true}, {Title: "Share", Right: true}, {Title: "", Flex: 1}}
	}
	var rows [][]string
	for _, tally := range tallies[:min(insightRows, len(tallies))] {
		label := tally.GetName()
		if !sessions {
			rows = append(rows, []string{label, strs.Number(float64(tally.GetCount())), fmt.Sprintf("%.1f%%", tally.GetShare()),
				render.Cool(render.ShareBar(tally.GetCount(), top, insightBar, t), t)})
			continue
		}
		if strings.ContainsRune(label, filepath.Separator) {
			label = strs.Tail(label, 40)
		}
		rows = append(rows, []string{label, strs.Number(float64(tally.GetCount())), render.Tokens(int(tally.GetTokens())), render.Money(tally.GetCost()),
			render.Cool(render.ShareBar(tally.GetCount(), top, insightBar, t), t)})
	}
	lines := append([]string{"", render.Group(heading, t)}, strings.Split(render.Table(columns, rows, w, t), "\n")...)
	if rest := len(tallies) - insightRows; rest > 0 {
		lines = append(lines, render.Dim("And "+strs.Number(float64(rest))+" more.", t))
	}
	return lines
}
