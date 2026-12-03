package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Words /monitoring takes
const usage = "[status | measures [<word>] | events | test]"

// Session source of the terminal app, where the names behind the ids are shown
const app = "tui"

// Events /monitoring events lists, the newest first
const eventsSaid = 20

// Points /monitoring measures lists, the rest counted
const pointsSaid = 200

type commands struct {
	monitoring *monitoring.Monitoring
	server     *server.Server
}

func Register(registry *slash.Slash, mo *monitoring.Monitoring, srv *server.Server) {
	registry.Register(commands{monitoring: mo, server: srv})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "monitoring", Usage: usage, Help: "See what icebath sends to a collector and how it stands", Run: c.run}}
}

// /monitoring says how the export and the scrape stand; measures lists the measures as they stand, those whose names hold the word given;
// events lists the events told lately; test sends what the export would send now. Outside the terminal app what a person named is said as
// the id it leaves as, so a chat several people read learns no profile's name from it; a person a chat app limits to some commands may not send
// a test, which sends data to another computer
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("monitoring", usage, strs.Sentence(err.Error())))
	}
	if slash.Asked(words, 0) {
		return help(), nil
	}
	given, err := slash.Parse("monitoring", "", usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb := strings.ToLower(strs.First(given.Words))
	local := call.Platform == app
	switch {
	case slash.Helping(verb):
		return help(), nil
	case verb == "" || verb == "status":
		return c.status(local), nil
	case verb == "measures":
		return c.measures(ctx, strings.ToLower(strings.Join(given.Words[1:], " ")), local), nil
	case verb == "events" && len(given.Words) == 1:
		return c.events(local), nil
	case verb == "test" && len(given.Words) == 1:
		if call.Commands != nil {
			return "", errors.New("A test sends what icebath measures to another computer, so this chat does not offer it. Send /monitoring " +
				"test in a terminal of icebath, or where you may run every command.")
		}
		return c.test(ctx), nil
	}
	return slash.Answered("", given.Wrong(verb+" is nothing /monitoring does."))
}

// What /monitoring takes and does
func help() string {
	return "/monitoring " + usage + "\n" +
		"Says what icebath sends to an OpenTelemetry collector, how each signal went last, and whether /metrics is served.\n" +
		"  measures [word]: the measures as they stand now, those whose names hold the word\n" +
		"  events: the events told lately\n" +
		"  test: sends the measures and a test event now, whether the export is on or not\n" +
		"Turn the export on and set where it goes in /settings monitoring."
}

// How the export and the scrape stand, as text
func (c commands) status(local bool) string {
	mo := c.monitoring
	plan := mo.Plan()
	cfg := mo.Config()
	var b strings.Builder
	b.WriteString("**Monitoring**\n\n")
	if plan.On {
		fmt.Fprintf(&b, "The export is on: the measures every %s, the events as they come.\n", strs.Span(plan.Interval))
	} else {
		b.WriteString(plan.Off + "\n")
	}
	sends := mo.Sends()
	for _, signal := range monitoring.Signals {
		target := plan.Targets[signal]
		line := "- " + strs.Capital(signal) + " to " + target.Shown + " over " + target.Protocol
		if i := slices.IndexFunc(sends, func(s monitoring.Send) bool { return s.Signal == signal }); i >= 0 {
			switch sent := sends[i]; {
			case sent.Failure != "":
				line += ": failing, " + sent.Failure
			case !sent.Last.IsZero():
				line += ": taken " + strs.Rounded(time.Since(sent.Last)) + " ago"
			}
		}
		b.WriteString(line + "\n")
	}
	queued, dropped := mo.Queued()
	fmt.Fprintf(&b, "- %s waiting, %s dropped as too many waited\n", strs.Count(queued, "event"), strs.Number(float64(dropped)))
	for _, problem := range plan.Problems {
		b.WriteString("- " + problem + "\n")
	}
	if issue := mo.KeyIssue(); issue != "" {
		b.WriteString("- " + issue + "\n")
	}
	_, unsent := mo.Resource()
	for _, label := range unsent {
		b.WriteString("- " + label + "\n")
	}
	b.WriteString("\n")
	if cfg.GetBool(monitoringconfig.Scrape) {
		at := "/metrics of icebath server"
		if served, _ := c.server.Serving(); served != "" {
			at = "http://" + served + monitoring.ScrapePath
		}
		fmt.Fprintf(&b, "The measures are served for Prometheus at %s, %s.\n", at, access(cfg.GetString(monitoringconfig.Access)))
	} else {
		b.WriteString("The measures are not served for Prometheus. Turn on Served in /settings monitoring to serve them.\n")
	}
	if local {
		attributes, _ := mo.Resource()
		for _, attribute := range attributes {
			if attribute.Key == "service.instance.id" || attribute.Key == "icebath.install.id" {
				fmt.Fprintf(&b, "\n%s leaves as %s.", attribute.Key, attribute.Value)
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("\nPrompts, messages, what tools read or write, paths and names a person gave never leave this computer.")
	return b.String()
}

// Who may read /metrics, in words
func access(given string) string {
	switch given {
	case monitoringconfig.Open:
		return "open to anyone who reaches the server"
	case monitoringconfig.Local:
		return "open to this computer and to others with the token"
	}
	return "to whoever gives the token"
}

// The labels as text: each value as it is in the terminal app, as the id it leaves as elsewhere
func (c commands) labels(pairs []monitoring.Pair, local bool) string {
	if len(pairs) == 0 {
		return ""
	}
	parts := make([]string, len(pairs))
	for i, pair := range pairs {
		value := pair.Value
		if !local {
			value = c.monitoring.Leaving(pair)
		}
		parts[i] = pair.Name + "=" + value
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// The measures as they stand, as text, those whose names hold the word
func (c commands) measures(ctx context.Context, word string, local bool) string {
	var lines []string
	more := 0
	for _, measure := range c.monitoring.Measure(ctx) {
		if word != "" && !strings.Contains(measure.Name, word) {
			continue
		}
		for _, sample := range measure.Points {
			if len(lines) >= pointsSaid {
				more++
				continue
			}
			lines = append(lines, "- "+measure.Name+c.labels(sample.Labels, local)+" "+strs.Number(sample.Value)+unit(measure.Unit))
		}
	}
	if len(lines) == 0 {
		if word != "" {
			return "No measure's name holds " + word + "."
		}
		return "Nothing is measured yet."
	}
	said := "**Measures**\n\n" + strings.Join(lines, "\n")
	if more > 0 {
		said += "\n\n" + strs.Count(more, "more point") + " not listed. /monitoring measures and a word lists fewer."
	}
	return said
}

// The unit after a value, none for a count
func unit(given string) string {
	switch given {
	case "", "1":
		return ""
	case "By":
		return " bytes"
	case "s":
		return " s"
	}
	return " " + strings.Trim(given, "{}")
}

// The events told lately, the newest first, as text
func (c commands) events(local bool) string {
	recent := c.monitoring.Recent()
	if len(recent) == 0 {
		return "No event was told since this process started."
	}
	var b strings.Builder
	b.WriteString("**Events, the newest first**\n\n")
	for i, said := len(recent)-1, 0; i >= 0 && said < eventsSaid; i, said = i-1, said+1 {
		told := recent[i]
		line := "- " + told.At.Local().Format(time.TimeOnly) + " " + told.Name + " " + c.labels(told.Labels, local)
		if told.Cause != "" {
			line += " " + string(told.Cause)
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// Sends a test and says how each signal went
func (c commands) test(ctx context.Context) string {
	var b strings.Builder
	b.WriteString("**Test sent**\n\n")
	for _, tried := range c.monitoring.Test(ctx) {
		mark := "✗"
		switch {
		case tried.Skipped:
			mark = "–"
		case tried.Went:
			mark = "✓"
		}
		fmt.Fprintf(&b, "%s %s to %s: %s\n", mark, strs.Capital(tried.Signal), tried.Where, tried.Said)
	}
	return strings.TrimRight(b.String(), "\n")
}
