package slash

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	installserver "github.com/lotekrelay/icebath/v2/internal/install/server"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const usage = "[status | install [--start] [--boot | --manual] | start | stop [--yes] | restart [--yes] | remove]"

type commands struct {
	host   *server.Server
	daemon *install.Daemon
	config *config.Config
}

// Register adds the /service command for the daemon's settings folder, which host serves.
func Register(registry *slash.Slash, host *server.Server, d *install.Daemon, cfg *config.Config) {
	registry.Register(commands{host: host, daemon: d, config: cfg})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "service", Usage: usage, Help: "Keep the icebath server running in the background on this computer",
		Run: c.run,
		// Only a client on the server's computer connected for every profile changes what runs there: never a chat, and never a client
		// on another computer. It is held as DaemonService holds the same change.
		Who: []slash.Who{{Verbs: []string{"install", "start", "stop", "restart", "remove", "uninstall"}, Callers: slash.Here, Host: true,
			Grant: server.CanLower, Because: "changes what runs on the server's computer"}}}}
}

// run handles /service: a report without words, else one change to the background service of the settings folder.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("service", usage, strs.Sentence(err.Error())))
	}
	if slash.Asked(words, 0) {
		return help(), nil
	}
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	takes := slash.Options{}
	switch verb {
	case "install":
		takes.Flags = "start boot manual"
	case "stop", "restart":
		takes.Flags = "yes"
	}
	given, err := slash.Parse("service", verb, usage, takes, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	switch {
	case len(given.Words) == 0, verb == "status":
		return said(installserver.Look(ctx, c.host, c.daemon, c.config)), nil
	case slash.Helping(verb):
		return help(), nil
	case len(given.Words) > 1:
		return slash.Answered("", given.Wrong("/service "+verb+" takes no further words."))
	}
	var unit install.Unit
	var lines []string
	switch verb {
	case "install":
		if given.Has("boot") && given.Has("manual") {
			return slash.Answered("", given.Wrong("/service install takes --boot or --manual, not both."))
		}
		unit, lines, err = c.daemon.Install(ctx, given.Has("start"), given.Has("boot"), given.Has("manual"))
	case "start":
		unit, lines, err = c.daemon.Start(ctx)
	case "stop":
		if err := c.interrupts(ctx, given, false); err != nil {
			return "", err
		}
		unit, lines, err = c.daemon.Stop(ctx)
	case "restart":
		if err := c.interrupts(ctx, given, true); err != nil {
			return "", err
		}
		unit, lines, err = c.daemon.Restart(ctx)
	case "remove", "uninstall":
		unit, lines, err = c.daemon.Remove(ctx)
	default:
		return slash.Answered("", given.Wrong("Unknown /service verb: "+verb+"."))
	}
	if err != nil {
		return "", err
	}
	if unit.Kind != "" && verb == "install" {
		lines = append(lines, "The service is "+unit.Said()+".")
	}
	return strings.Join(lines, "\n"), nil
}

// interrupts refuses stopping or restarting a server that runs work the stop would cut off, unless --yes says to interrupt it, and
// says how to go ahead.
func (c commands) interrupts(ctx context.Context, given slash.Given, restart bool) error {
	if given.Has("yes") {
		return nil
	}
	err := c.daemon.Interrupts(ctx, restart)
	if err == nil {
		return nil
	}
	if restart {
		return errors.New(err.Error() + " Send /restart to restart once the work finishes, or /service restart --yes to restart now.")
	}
	return errors.New(err.Error() + " Send /service stop --yes to stop it now.")
}

// help returns the usage summary for /service.
func help() string {
	return "/service " + usage + "\n" +
		"Shows, installs, starts, stops, restarts or removes the background service that keeps the icebath server of this settings " +
		"folder running on this computer. install --start also starts it, install --boot keeps it running while you are signed out, and " +
		"install --manual leaves it off at sign-in and boot, so it runs only when started. stop and restart refuse while the server is " +
		"running work they would interrupt, unless --yes is given."
}

// said formats the report of the background service and the server as plain text.
func said(report installserver.Report) string {
	var b strings.Builder
	switch {
	case report.Installed:
		unit := report.Unit
		b.WriteString("Background service: " + unit.Said() + ", " + unit.State)
		switch {
		case unit.Manual:
			b.WriteString(", runs only when started")
		case unit.Enabled:
			b.WriteString(", starts by itself")
		}
		b.WriteString(".\n")
		if unit.File != "" {
			b.WriteString("Definition: " + unit.File + "\n")
		}
		b.WriteString("Program: " + unit.Program + "\n")
	case report.Backend != "":
		b.WriteString("Background service: not installed. Install it with /service install --start.\n")
	default:
		b.WriteString("Background service: not installed. " + report.Unavailable + "\n")
	}
	if report.Refusal != nil {
		b.WriteString(report.Refusal.Said + "\n")
	}
	if report.Managed != "" {
		b.WriteString(report.Managed + " declares icebath on this computer and writes its service.\n")
	}
	seen := report.Runtime
	if seen.State == server.StateReady {
		b.WriteString("Server: ready at " + seen.Address + ", process " + strconv.Itoa(seen.PID) + ", icebath " + seen.Version + ".\n")
	} else {
		b.WriteString("Server: " + seen.State + ".\n")
	}
	if report.Working != "" {
		b.WriteString("Work under way: " + report.Working + "\n")
	}
	if observed := report.Observed; observed.Outdated() {
		build := "another build of icebath than this one"
		if version := observed.Identity.Version; version != "" {
			build = "icebath " + version + ", another build than this one"
		}
		if observed.Identity.Embedded {
			b.WriteString("The program that hosts this settings folder runs " + build + ". Whoever runs that program restarts it on a " +
				"newer build of it.\n")
		} else {
			b.WriteString("This settings folder's server runs " + build + ", so it needs a restart: /update restart.\n")
		}
	}
	if !report.Serving && report.Detail != "" {
		b.WriteString(report.Detail + "\n")
	}
	if report.UpdatePaused {
		b.WriteString("An update of icebath is in progress, so nothing is started until it finishes.\n")
	}
	for _, parked := range report.Parked {
		b.WriteString("Profile " + parked.Profile + " is not served here. " + parked.Why + "\n")
	}
	for _, note := range report.Notes {
		b.WriteString(note + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}
