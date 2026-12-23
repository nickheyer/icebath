// Package slash implements the /services command for inspecting health and controlling background services, and /runs for following
// unattended runs, stopping them and acting on their deliveries. With /services, local users have full access, remote chat callers must
// be approvers in a direct chat and cannot stop or restart their own transport service, and guarded callers can only list and wait.
// /runs is for icebath clients alone.
package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const usage = "/services [list | up <name> [<process>] | down <name> | once <name> [<process>] | restart <name> [<process>] | " +
	"wait up|ready|down [<name>...] [any] [for <time>]]"

// Default and maximum durations for /services wait.
const (
	waitFor  = time.Minute
	waitMost = 10 * time.Minute
)

type commands struct {
	config   *config.Config
	runner   *runner.Runner
	server   *server.Server
	access   *access.Access
	sessions *sessions.Registry
}

func Register(host *slash.Slash, cfg *config.Config, rn *runner.Runner, srv *server.Server, engine *access.Access, stores *sessions.Registry) {
	host.Register(commands{config: cfg, runner: rn, server: srv, access: engine, sessions: stores})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "services", UiAction: slash.OpenView("services"), Usage: strings.TrimPrefix(usage, "/services "),
		Help: "View icebath health and background services, and start, stop, or restart them", Run: c.run,
		// Services are the whole server's, so a connection whose ticket reaches one profile only lists them and waits on them.
		Who: []slash.Who{{Verbs: []string{runner.VerbUp, runner.VerbDown, runner.VerbOnce, runner.VerbRestart}, Host: true,
			Because: "starts and stops the services every profile shares"}}}}
}

// chat resolves whether the command came from a chat app and returns the caller's access standing.
// Chat app calls require an approver in a direct chat, evaluated against the original author even
// when executed later in a session a client has open.
func (c commands) chat(ctx context.Context, call *slash.Call) (bool, access.Standing, error) {
	store, err := c.sessions.Of(c.config)
	if err != nil {
		return false, access.Standing{}, err
	}
	session, err := store.Get(ctx, call.SessionID)
	if err != nil {
		return false, access.Standing{}, err
	}
	at := c.access.Standing(ctx, c.config.In(session.GetProfile()), call.Platform, session.GetPeer())
	switch {
	case at.Local:
		return false, at, nil
	case at.Approver:
		return true, at, nil
	}
	return false, at, errors.New("Only an approver in a direct chat with the bot can view and control services remotely. " +
		"Run /services from your icebath client instead.")
}

func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	verb := "list"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	if slash.Helping(verb) {
		return "Usage: " + usage + "\nWith no arguments, /services shows icebath health and service status. up starts a service " +
			"and keeps it running. down stops it across all icebath processes until started again. once runs it without restarts. " +
			"restart stops and starts it. wait blocks until the specified services (or all services) are up, " +
			"ready, or down. Append a PID after the name to target another icebath process.", nil
	}
	chat, at, err := c.chat(ctx, call)
	if err != nil {
		return "", err
	}
	var rest []string
	for _, word := range words[min(1, len(words)):] {
		rest = append(rest, word.Text)
	}
	return slash.Answered(c.verb(ctx, verb, rest, chat, at))
}

// verb dispatches a /services verb for caller standing at. Profile-scoped tickets are restricted to listing and waiting on services
// claiming their profile, and the command's rule (Who) keeps them from controlling services.
func (c commands) verb(ctx context.Context, verb string, rest []string, chat bool, at access.Standing) (string, error) {
	var visible func([]runner.Standing) []runner.Standing
	if grant, ok := server.Granted(ctx); ok && grant.Scope != server.ScopeHost {
		visible = func(standings []runner.Standing) []runner.Standing { return runner.Visible(standings, grant.Reaches) }
	}
	switch verb {
	case "list", "ls", "show", "status":
		if len(rest) > 0 {
			return "", slash.Wrong("services", usage, "list takes no arguments.")
		}
		services := c.runner.Services()
		if visible != nil {
			services = visible(services)
		}
		return said(c.server.Health(ctx), services), nil
	case runner.VerbUp, runner.VerbDown, runner.VerbOnce, runner.VerbRestart:
		// Guarded callers cannot start, stop, or restart background services.
		if err := at.Lowers("/services "+verb, "controls icebath background services"); err != nil {
			return "", err
		}
		if len(rest) == 0 || len(rest) > 2 {
			return "", slash.Wrong("services", usage, verb+" requires a service name and an optional process ID for another icebath instance.")
		}
		pid := 0
		if len(rest) == 2 {
			given, err := strconv.Atoi(rest[1])
			if err != nil || given <= 0 {
				return "", slash.Wrong("services", usage, rest[1]+" is not a valid process ID. Enter the icebath process ID.")
			}
			pid = given
		}
		name := strings.ToLower(rest[0])
		if chat && verb != runner.VerbUp && c.runner.Carries(name, at.Source) {
			return "", fmt.Errorf("%s handles this chat. Stopping or restarting it would disconnect you. Use /services from your icebath "+
				"client.", name)
		}
		return c.runner.Control(name, verb, pid)
	case "wait":
		return c.wait(ctx, rest, visible)
	}
	return "", slash.Wrong("services", usage, "Unknown /services command: "+verb+".")
}

// wait blocks until the targeted services reach the desired state or the timeout expires.
// When visible is non-nil, wait only for services matching visible and display only those results.
func (c commands) wait(ctx context.Context, rest []string, visible func([]runner.Standing) []runner.Standing) (string, error) {
	if len(rest) == 0 || !slices.Contains(runner.Untils, strings.ToLower(rest[0])) {
		return "", slash.Wrong("services", usage, "Specify the state to wait for: "+strs.Or(runner.Untils)+".")
	}
	until := strings.ToLower(rest[0])
	var names []string
	either, limit := false, waitFor
	for i := 1; i < len(rest); i++ {
		switch word := strings.ToLower(rest[i]); {
		case word == "any":
			either = true
		case word == "for" && i+1 < len(rest):
			length, ok := runner.Interval(rest[i+1])
			if !ok {
				return "", slash.Wrong("services", usage, rest[i+1]+" is not a duration. Use a value such as 30s or 5m.")
			}
			limit = min(length, waitMost)
			i++
		default:
			names = append(names, word)
		}
	}
	waiting, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	standings, met, err := c.runner.AwaitVisible(waiting, names, until, either, 0, visible)
	if err != nil {
		return "", err
	}
	head := "All targeted services are " + until + "."
	switch {
	case met && either:
		head = "At least one targeted service is " + until + "."
	case !met:
		head = "Not all targeted services became " + until + " within " + strs.Span(limit) + "."
		if either {
			head = "No targeted service became " + until + " within " + strs.Span(limit) + "."
		}
	}
	lines := []string{head}
	for _, standing := range standings {
		lines = append(lines, line(standing))
	}
	return strings.Join(lines, "\n"), nil
}

// said formats overall health and service statuses across this and peer icebath processes.
func said(health server.Health, standings []runner.Standing) string {
	var lines []string
	switch {
	case health.Well() && health.Inside:
		lines = append(lines, "icebath is healthy: serving the clients of the program it runs in, with all desired services up and ready.")
	case health.Well():
		lines = append(lines, "icebath is healthy: serving at "+health.At+" with all desired services up and ready.")
	case health.At == "" && !health.Inside:
		lines = append(lines, "This icebath server is not listening on any address, so health checks are unavailable.")
	default:
		lines = append(lines, "icebath is unhealthy:")
		for _, problem := range health.Problems {
			lines = append(lines, "  "+problem.Title+": "+problem.Why)
		}
	}
	heading := ""
	for _, standing := range standings {
		if standing.Elsewhere {
			at := "In a program with an embedded icebath server, process " + strconv.Itoa(standing.PID) + ":"
			if standing.Server {
				at = "In a standalone icebath server, process " + strconv.Itoa(standing.PID) + ":"
			}
			if at != heading {
				heading = at
				lines = append(lines, "", at)
			}
		} else if heading == "" {
			heading = "here"
			lines = append(lines, "", "In this process:")
		}
		lines = append(lines, line(standing))
	}
	if len(standings) == 0 {
		lines = append(lines, "", "No services are registered in this process.")
	}
	return strings.Join(lines, "\n")
}

// line formats a single service status line including any unhealthy details.
func line(standing runner.Standing) string {
	said := "  " + standing.Name + " (" + standing.Title + "): " + standing.Said()
	if why := standing.Unwell(); why != "" {
		said += ". " + why
	}
	return said
}
