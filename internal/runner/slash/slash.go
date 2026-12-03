// /services: the services icebath keeps going on its own, how each stands and whether icebath is well, and their control. At this computer
// anyone may use it; from a chat app only an approver writing in a chat of their own with the bot, who may look, wait and bring a service up,
// and take down or start again any service but the one that carries the chat
package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const usage = "/services [list | up <name> [<process>] | down <name> | once <name> [<process>] | restart <name> [<process>] | " +
	"wait up|ready|down [<name>…] [any] [for <time>]]"

// Longest a wait waits when it names no time, and the most it may name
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
	return []slash.Command{{Name: "services", Usage: strings.TrimPrefix(usage, "/services "),
		Help: "See whether icebath is well and the services it keeps going, and bring them up, down or back", Run: c.run}}
}

// Where the command was typed: false at this computer, true from a chat app, with the app it came from; or why the one who typed it may
// not use it there
func (c commands) chat(ctx context.Context, call *slash.Call) (bool, string, error) {
	store, err := c.sessions.Of(c.config)
	if err != nil {
		return false, "", err
	}
	session, err := store.Get(ctx, call.SessionID)
	if err != nil {
		return false, "", err
	}
	// Where the command was typed is the surface that has the session now, which a message typed there takes up first
	source := sessions.Surface(session)
	if access.Local(source) {
		return false, "", nil
	}
	cfg := c.config.In(session.GetProfile())
	peer := session.GetPeer()
	if peer.GetChatType() == access.Direct && c.access.Approver(cfg, source, peer.GetUserId()) {
		return true, source, nil
	}
	return false, "", errors.New("Only an approver may see and control the services of icebath from a chat app, in a chat of their own " +
		"with the bot. Open icebath on your computer and type /services.")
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
		return "Usage: " + usage + "\nWith nothing after it, /services says whether icebath is well and how each service stands. up brings " +
			"one up and keeps it up, down takes it down in every icebath of this computer until it is brought up, once runs it and does " +
			"not start it again, restart stops it and starts it again, and wait waits until the services named, or all of them, are up, " +
			"ready or down. A process after the name is for a service of another icebath of this computer.", nil
	}
	chat, source, err := c.chat(ctx, call)
	if err != nil {
		return "", err
	}
	var rest []string
	for _, word := range words[min(1, len(words)):] {
		rest = append(rest, word.Text)
	}
	return slash.Answered(c.verb(ctx, verb, rest, chat, source))
}

// Does the verb with the words after it
func (c commands) verb(ctx context.Context, verb string, rest []string, chat bool, source string) (string, error) {
	switch verb {
	case "list", "ls", "show", "status":
		if len(rest) > 0 {
			return "", slash.Wrong("services", usage, "list takes nothing after it.")
		}
		return said(c.server.Health(ctx), c.runner.Services()), nil
	case runner.VerbUp, runner.VerbDown, runner.VerbOnce, runner.VerbRestart:
		if len(rest) == 0 || len(rest) > 2 {
			return "", slash.Wrong("services", usage, verb+" takes the name of a service, and the process of another icebath when it is there.")
		}
		pid := 0
		if len(rest) == 2 {
			given, err := strconv.Atoi(rest[1])
			if err != nil || given <= 0 {
				return "", slash.Wrong("services", usage, rest[1]+" is no process. Give the number of the process of the icebath.")
			}
			pid = given
		}
		name := strings.ToLower(rest[0])
		if chat && verb != runner.VerbUp && c.runner.Carries(name, source) {
			return "", fmt.Errorf("%s carries this chat, so taking it down or starting it again from here would cut this chat off. Do it "+
				"in icebath on your computer, with /services.", name)
		}
		return c.runner.Control(name, verb, pid)
	case "wait":
		return c.wait(ctx, rest)
	}
	return "", slash.Wrong("services", usage, "/services does not know "+verb+".")
}

// Waits until the services named, or every service of this icebath, are up, ready or down, or the time given passed, and says how
// they stand then
func (c commands) wait(ctx context.Context, rest []string) (string, error) {
	if len(rest) == 0 || !slices.Contains(runner.Untils, strings.ToLower(rest[0])) {
		return "", slash.Wrong("services", usage, "wait takes what to wait for first: "+strs.Or(runner.Untils)+".")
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
				return "", slash.Wrong("services", usage, rest[i+1]+" is no length of time. Give one such as 30s or 5m.")
			}
			limit = min(length, waitMost)
			i++
		default:
			names = append(names, word)
		}
	}
	waiting, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	standings, met, err := c.runner.Await(waiting, names, until, either, 0)
	if err != nil {
		return "", err
	}
	head := "Every service waited for is " + until + "."
	switch {
	case met && either:
		head = "A service waited for is " + until + "."
	case !met:
		head = "Not every service waited for was " + until + " within " + strs.Span(limit) + "."
		if either {
			head = "No service waited for was " + until + " within " + strs.Span(limit) + "."
		}
	}
	lines := []string{head}
	for _, standing := range standings {
		lines = append(lines, line(standing))
	}
	return strings.Join(lines, "\n"), nil
}

// Whether icebath is well and how every service stands, this icebath's first, then those of each other icebath of this computer
func said(health server.Health, standings []runner.Standing) string {
	var lines []string
	switch {
	case health.Well():
		lines = append(lines, "icebath is well: it serves at "+health.At+" and every service it wants up is up and ready.")
	case health.At == "":
		lines = append(lines, "This icebath is a window that serves no address, so nothing asks whether it is well.")
	default:
		lines = append(lines, "icebath is not well:")
		for _, problem := range health.Problems {
			lines = append(lines, "  "+problem.Title+": "+problem.Why)
		}
	}
	heading := ""
	for _, standing := range standings {
		if standing.Elsewhere {
			at := "In the window of process " + strconv.Itoa(standing.PID) + ":"
			if standing.Server {
				at = "In icebath server, process " + strconv.Itoa(standing.PID) + ":"
			}
			if at != heading {
				heading = at
				lines = append(lines, "", at)
			}
		} else if heading == "" {
			heading = "here"
			lines = append(lines, "", "In this icebath:")
		}
		lines = append(lines, line(standing))
	}
	if len(standings) == 0 {
		lines = append(lines, "", "No service runs in this icebath.")
	}
	return strings.Join(lines, "\n")
}

// A service on one line: its name, what a person calls it and how it stands, then why it is not well
func line(standing runner.Standing) string {
	said := "  " + standing.Name + " (" + standing.Title + "): " + standing.Said()
	if why := standing.Unwell(); why != "" {
		said += ". " + why
	}
	return said
}
