package slash

import (
	"context"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// runsUsage is what /runs takes after its name.
const runsUsage = "[@profile] [list | stop <run> [<reason>] | deliveries [<run>] | resend <delivery> | drop <delivery> | gone | " +
	"revive <destination>]"

// shownDeliveries caps the deliveries /runs deliveries lists.
const shownDeliveries = 50

// runs answers /runs for one runner.
type runs struct {
	runner *runner.Runner
	// told answers a bare /runs with the runner's own status
	told views.Said
}

// Viewing adds /runs to host. told is the runner's own status, which a bare /runs answers with, and the verbs act on the runs and
// deliveries of the profile as RunnerService does.
func Viewing(host *slash.Slash, rn *runner.Runner, told status.Registrant) {
	r := runs{runner: rn, told: views.Told("Nothing runs unattended in this profile.", told)}
	host.Register(slash.Commands{views.Of("runs", runsUsage, "Monitor and stop unattended runs, and resend or drop their deliveries",
		r.said)})
}

// said runs the /runs verb rest names for cfg's profile, or answers with the runner's status for no verb.
func (r runs) said(ctx context.Context, cfg *config.Config, call *slash.Call, rest string) (string, error) {
	words, err := strs.Chat(rest)
	if err != nil {
		return "", err
	}
	verb := "list"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	if slash.Helping(verb) {
		return "Usage: /runs " + runsUsage + "\nWith no arguments, /runs shows what runs unattended in the profile. stop asks an active " +
			"run to stop, with an optional reason. deliveries lists the deliveries that wait, failed or may not have arrived, with their " +
			"IDs. resend sends a failed or unconfirmed delivery again, and drop discards one that waits. gone lists the destinations " +
			"deliveries skip because they are gone for good, and revive lets deliveries try one again.", nil
	}
	var args []string
	for _, word := range words[min(1, len(words)):] {
		args = append(args, word.Text)
	}
	return slash.Answered(r.verb(ctx, cfg, call, verb, args))
}

// verb runs one /runs verb with its arguments.
func (r runs) verb(ctx context.Context, cfg *config.Config, call *slash.Call, verb string, args []string) (string, error) {
	switch verb {
	case "list", "ls", "show", "status":
		if len(args) > 0 {
			return "", slash.Wrong("runs", runsUsage, verb+" takes no arguments.")
		}
		return r.told(ctx, cfg, call, "")
	case "stop", "cancel":
		if len(args) == 0 {
			return "", slash.Wrong("runs", runsUsage, "stop takes the ID of an active run, and an optional reason.")
		}
		record, err := r.runner.StopRun(cfg.Profile(), args[0], strings.Join(args[1:], " "))
		if err != nil {
			return "", err
		}
		return runner.Stopping(record), nil
	case "deliveries":
		if len(args) > 1 {
			return "", slash.Wrong("runs", runsUsage, "deliveries takes at most the ID of one run.")
		}
		return r.deliveries(cfg, strings.Join(args, ""))
	case "resend":
		if len(args) != 1 {
			return "", slash.Wrong("runs", runsUsage, "resend takes the ID of one delivery, as /runs deliveries lists it.")
		}
		return r.runner.Resend(cfg, args[0])
	case "drop":
		if len(args) != 1 {
			return "", slash.Wrong("runs", runsUsage, "drop takes the ID of one delivery, as /runs deliveries lists it.")
		}
		return r.runner.Drop(cfg, args[0])
	case "gone", "dead":
		if len(args) > 0 {
			return "", slash.Wrong("runs", runsUsage, "gone takes no arguments.")
		}
		return r.gone(cfg), nil
	case "revive":
		if len(args) != 1 {
			return "", slash.Wrong("runs", runsUsage, "revive takes one destination, as /runs gone lists it, or a delivery address.")
		}
		return r.runner.Revive(cfg, args[0])
	}
	return "", slash.Wrong("runs", runsUsage, "Unknown /runs command: "+verb+".")
}

// deliveries lists the deliveries of cfg's profile that wait, are being sent, failed or may not have arrived, newest first, for run
// alone when it is not empty, with what Resend and Drop accept.
func (r runs) deliveries(cfg *config.Config, run string) (string, error) {
	queued, err := r.runner.Deliveries(cfg, run, shownDeliveries, runner.DeliveryWaiting, runner.DeliverySending, runner.DeliveryFailed,
		runner.DeliveryUnknown)
	if err != nil {
		return "", err
	}
	if len(queued) == 0 {
		return "No delivery waits, failed or may not have arrived.", nil
	}
	lines := make([]string, 0, len(queued))
	for _, q := range queued {
		line := q.ID + ": " + strs.Line(strs.Filled(q.Title, q.Source, "a run")) + " to " + r.runner.Said(cfg, q.Address) + ", " +
			q.State
		if q.Tries > 0 {
			line += " after " + strs.Count(q.Tries, "try")
		}
		if !q.Next.IsZero() {
			line += ", next try at " + q.Next.Local().Format(time.DateTime)
		}
		line += "."
		if why := strs.Line(strs.Filled(q.Held, q.Err)); why != "" {
			line += " " + strs.Full(why)
		}
		switch q.State {
		case runner.DeliveryFailed, runner.DeliveryUnknown:
			line += " Send it again with /runs resend " + q.ID + "."
		case runner.DeliveryWaiting:
			line += " Discard it with /runs drop " + q.ID + "."
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

// gone lists the destinations of cfg's profile that deliveries skip because they are gone for good, most recently marked first.
func (r runs) gone(cfg *config.Config) string {
	dead := r.runner.DeadTargets(cfg)
	if len(dead) == 0 {
		return "No delivery destination is marked gone."
	}
	lines := make([]string, 0, len(dead))
	for _, target := range dead {
		line := target.Key + " (" + r.runner.Said(cfg, target.Address) + "), marked gone " + target.Marked.Local().Format(time.DateTime) +
			". Deliveries try it again after " + target.Expires().Local().Format(time.DateTime) + ", or once you run /runs revive " +
			target.Key + "."
		if why := strs.Line(target.Why); why != "" {
			line += " " + strs.Full(why)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
