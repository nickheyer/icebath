package summary

import (
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the summary printed as the app quits says of a session the person wrote to from the window: its id and title, the profile it runs
// on where it is not the one icebath was started on, how long the window had it open, its messages in all, those of the person and the
// calls of tools, what its model calls took and the tally of its tool calls
type Visit struct {
	ID, Title, Profile string
	Lasted             time.Duration
	Messages, Mine     int
	Calls              int
	Spent              Spent
	Tally              *Tally
}

// Length of time in hours, minutes and seconds, each said when it is not zero: 1 hour, 2 minutes and 5 seconds
func Lasted(d time.Duration) string {
	var parts []string
	for _, unit := range []struct {
		length time.Duration
		noun   string
	}{{time.Hour, "hour"}, {time.Minute, "minute"}, {time.Second, "second"}} {
		if n := int(d / unit.length); n > 0 {
			parts = append(parts, strs.Count(n, unit.noun))
			d -= time.Duration(n) * unit.length
		}
	}
	if len(parts) == 0 {
		return "Less than a second"
	}
	return strs.And(parts)
}

// What the edits counted did, as the line closing a reply says it: edited 3 files +120 -14, the lines where the results of the edits told
// them; empty for none
func (t *Tally) Edited() string {
	if t == nil {
		return ""
	}
	n := t.counts[editVerb]["files"]
	if n == 0 {
		return ""
	}
	out := editVerb + " " + Plural(n, "files")
	if t.deltas {
		out += " +" + strconv.Itoa(t.added) + " -" + strconv.Itoa(t.removed)
	}
	return out
}

// The lines of a session as the app quits, alpha's and more: how to come back to it, in the app and by the command lines icebath has, its
// profile named where it is another; then its id, title, how long it was open here, its messages, the tokens and the cost of its model
// calls, and the files its edits changed, each line only where there is something to say
func (v Visit) Lines() []string {
	flag := ""
	if v.Profile != "" {
		flag = " -p " + v.Profile
	}
	lines := []string{"To come back to this session, type /resume " + v.ID + " in icebath, or run:", "  icebath" + flag + " --resume " + v.ID}
	if v.Title != "" {
		lines = append(lines, "  icebath"+flag+" -c "+strconv.Quote(v.Title))
	}
	lines = append(lines, "")
	row := func(label, value string) {
		if value != "" {
			lines = append(lines, label+strings.Repeat(" ", 10-len(label))+value)
		}
	}
	row("Session:", v.ID)
	row("Title:", v.Title)
	row("Profile:", v.Profile)
	row("Duration:", Lasted(v.Lasted.Round(time.Second)))
	messages := strs.Count(v.Messages, "message")
	var of []string
	if v.Mine > 0 {
		of = append(of, strconv.Itoa(v.Mine)+" from you")
	}
	if v.Calls > 0 {
		of = append(of, Plural(v.Calls, "tool calls"))
	}
	if len(of) > 0 {
		messages += " (" + strings.Join(of, ", ") + ")"
	}
	row("Messages:", messages)
	var spent []string
	if v.Spent.Tokens > 0 {
		spent = append(spent, tokens(v.Spent.Tokens))
	}
	if v.Spent.Cost > 0 {
		spent = append(spent, dollars(v.Spent.Cost))
	}
	row("Spent:", strings.Join(spent, ", "))
	row("Files:", v.Tally.Edited())
	return lines
}
