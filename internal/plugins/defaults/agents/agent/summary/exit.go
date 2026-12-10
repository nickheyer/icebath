package summary

import (
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Visit holds session statistics printed when exiting the terminal app.
type Visit struct {
	ID, Title, Profile string
	Lasted             time.Duration
	Messages, Mine     int
	Calls              int
	Spent              Spent
	Tally              *Tally
}

// Lasted formats a duration in non-zero hours, minutes, and seconds.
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

// Edited formats the file edit count and line diff summary, or returns an empty string if no files were edited.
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

// Lines formats the exit summary and resume instructions for a visited session.
func (v Visit) Lines() []string {
	flag := ""
	if v.Profile != "" {
		flag = " -p " + v.Profile
	}
	lines := []string{"To resume this session, type /resume " + v.ID + " in icebath, or run:", "  icebath" + flag + " --resume " + v.ID}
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
