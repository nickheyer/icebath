package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage is the argument syntax for /monitoring.
const usage = "[status | measures [<word>] | events | test | token]"

// eventsSaid caps the recent events shown by /monitoring events.
const eventsSaid = 20

// pointsSaid caps the metric points shown by /monitoring measures.
const pointsSaid = 200

type commands struct {
	monitoring *monitoring.Monitoring
	server     *server.Server
}

func Register(registry *slash.Slash, mo *monitoring.Monitoring, srv *server.Server) {
	registry.Register(commands{monitoring: mo, server: srv})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "monitoring", UiAction: slash.OpenView("monitoring"), Usage: usage, Help: "Show what icebath sends to a collector and the export status", Run: c.run}}
}

// run handles the /monitoring verbs. Callers outside icebath's own clients see hashed opaque IDs and cannot run /monitoring test or
// token.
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
	// One of icebath's own client programs shows the answer to the person on their own device, where raw local names are safe to show.
	local := surface.IsInteractive(call.Platform)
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
			return "", errors.New("Testing telemetry sends metrics to an external collector and is restricted in this chat. Run /monitoring " +
				"test from your icebath client or a chat with full command access.")
		}
		return c.test(ctx), nil
	case verb == "token" && len(given.Words) == 1:
		return c.token(ctx, call)
	}
	return slash.Answered("", given.Wrong(strs.Typed(verb)+" is not a /monitoring verb. /monitoring help lists them."))
}

// help returns usage instructions for /monitoring.
func help() string {
	return "/monitoring " + usage + "\n" +
		"Shows what icebath sends to an OpenTelemetry collector, the last result per signal, and whether /metrics is served.\n" +
		"  measures [word]: current metrics, filtered to names containing the word\n" +
		"  events: recent events\n" +
		"  test: sends current metrics and a test event now, even if export is disabled\n" +
		"  token: the token a Prometheus scraper sends to /metrics, made on first use, in one of icebath's own clients on this " +
		"computer\n" +
		"Turn the export on and set where it goes in /settings monitoring."
}

// token answers with the token a scraper sends to /metrics, making it on first use, and the variable that stores it. The token opens
// the metrics of every profile, so only one of icebath's own clients on this computer, connected for every profile, gets it, never a
// chat app whose history would keep it, and making it needs the user's word as MonitoringService.Token does.
func (c commands) token(ctx context.Context, call *slash.Call) (string, error) {
	if !surface.IsOwn(call.Platform) || !server.Here(ctx) {
		return "", errors.New("The /metrics token opens the metrics of every profile on this server, so /monitoring token works only " +
			"in one of icebath's own clients on this computer, connected for every profile. Nothing was made.")
	}
	if err := server.Demand(ctx, server.CanLower, "/monitoring token"); err != nil {
		return "", err
	}
	token, err := c.monitoring.Token()
	if err != nil {
		return "", fmt.Errorf("The /metrics token could not be saved: %s", strs.Sentence(err.Error()))
	}
	return "The /metrics token is " + token + "\n\n" +
		"It is stored as " + monitoringconfig.TokenVariable + " in the .env file of the server's profile. A Prometheus scraper sends it " +
		"in the header Authorization: Bearer <token>. Choose who must send it with the access setting in /settings monitoring.", nil
}

// status formats the current export and Prometheus scrape status.
func (c commands) status(local bool) string {
	mo := c.monitoring
	plan := mo.Plan()
	cfg := mo.Config()
	var b strings.Builder
	b.WriteString("**Monitoring**\n\n")
	if plan.On {
		fmt.Fprintf(&b, "Export is enabled: metrics every %s, events immediately.\n", strs.Span(plan.Interval))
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
				line += ": failing (" + sent.Failure + ")"
			case !sent.Last.IsZero():
				line += ": last accepted " + strs.Rounded(time.Since(sent.Last)) + " ago"
			}
		}
		b.WriteString(line + "\n")
	}
	queued, dropped := mo.Queued()
	fmt.Fprintf(&b, "- %s queued, %s dropped due to overflow\n", strs.Count(queued, "event"), strs.Number(float64(dropped)))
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
		at := "/metrics on icebath server"
		if served, _ := c.server.Serving(); served != "" {
			at = "http://" + served + monitoring.ScrapePath
		}
		fmt.Fprintf(&b, "Prometheus metrics are served at %s (%s).\n", at, access(cfg.GetString(monitoringconfig.Access)))
	} else {
		b.WriteString("Prometheus metrics are disabled. Enable scraping in /settings monitoring to serve them.\n")
	}
	if local {
		attributes, _ := mo.Resource()
		for _, attribute := range attributes {
			if attribute.Key == "service.instance.id" || attribute.Key == "icebath.install.id" {
				fmt.Fprintf(&b, "\n%s exports as %s.", attribute.Key, attribute.Value)
			}
		}
		b.WriteString("\n")
	}
	b.WriteString("\nPrompts, messages, tool payloads, paths, and user-chosen names are never exported.")
	return b.String()
}

// access describes the /metrics access policy.
func access(given string) string {
	switch given {
	case monitoringconfig.Open:
		return "open to anyone who can reach the server"
	case monitoringconfig.Local:
		return "open locally, token required remotely"
	}
	return "token required"
}

// labels formats label pairs, showing raw values locally and opaque IDs elsewhere.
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

// measures formats current metric points matching word.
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
			return "No metric names match " + word + "."
		}
		return "No metrics recorded yet."
	}
	said := "**Metrics**\n\n" + strings.Join(lines, "\n")
	if more > 0 {
		said += "\n\n" + strs.Count(more, "more point") + " omitted. Pass a filter word to /monitoring measures to narrow results."
	}
	return said
}

// unit formats a metric unit suffix.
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

// events formats recent events, newest first.
func (c commands) events(local bool) string {
	recent := c.monitoring.Recent()
	if len(recent) == 0 {
		return "No events recorded since process start."
	}
	var b strings.Builder
	b.WriteString("**Recent events (newest first)**\n\n")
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

// test sends a manual telemetry test and formats per-signal results.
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
