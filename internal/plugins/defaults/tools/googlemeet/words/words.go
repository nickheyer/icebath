package words

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	meetconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What /meet takes
const Usage = "/meet [@<peer>] [status | join <address> [speak] [for <time>] [to <places>] | say <text> | transcript [<lines>] | leave | " +
	"calls | signin | signed | signout]"

// Lines of a transcript /meet shows when it names no number
const shownLines = 20

// The first word of the text and what follows it
func cut(text string) (string, string) {
	text = strings.TrimSpace(text)
	word, rest, _ := strings.Cut(text, " ")
	return word, strings.TrimSpace(rest)
}

// A usage error /meet answers with
func wrong(why string) (string, error) {
	return slash.Answered("", slash.Wrong("meet", Usage, why))
}

// Runs the words typed after /meet for the profile, typed where the platform names and in the session given: what they said. Chat apps
// read how the call stands; they have the bot join, speak, leave and read what was said only where the profile lets them, and set its
// Google sign-in never
func Run(ctx context.Context, calls *meet.Meet, profile *config.Config, line, platform, session string) (string, error) {
	rest := strings.TrimSpace(line)
	node := ""
	if strings.HasPrefix(rest, "@") {
		node, rest = cut(rest)
		node = strings.TrimPrefix(node, "@")
	}
	verb, rest := cut(rest)
	verb = strings.ToLower(verb)
	if verb == "" {
		verb = "status"
	}
	if slash.Helping(verb) {
		return "Usage: " + Usage + "\nWith nothing after it, /meet says how the bot's call stands. join has the bot join the call of the " +
			"address and write down what is said there from its captions; speak lets it talk too, for 30m ends it after that long, and to " +
			"names where its summary goes. say has the bot say the text aloud, transcript shows the last lines said, leave ends the call, " +
			"and calls lists the calls kept. signin opens the bot's own browser to sign in to Google, signed says you are done, and signout " +
			"forgets it. @ and a peer runs the bot on that peer, @auto on the one peer that sits in calls.", nil
	}
	local := access.Local(platform)
	switch verb {
	case "signin", "signed", "done", "signout":
		if !local {
			return "", errors.New("The bot's Google sign-in is set at this computer. Use /meet " + verb + " in icebath.")
		}
	case "status", "show":
	default:
		if !local && !profile.GetBool(meetconfig.FromChats) {
			return "", errors.New("Calls are not run from chat apps for this profile. Turn on Join from chat apps under Google Meet in the " +
				"settings at this computer.")
		}
	}
	switch verb {
	case "status", "show":
		if rest != "" {
			return wrong(verb + " takes nothing after it.")
		}
		told, err := calls.StatusAt(ctx, profile, node)
		if err != nil {
			return "", err
		}
		if !told.Found {
			return "The bot has not been in a call of this profile yet. Have it join one with /meet join and the address of the call.", nil
		}
		return Said(told.Status, told.Node, told.Said), nil
	case "join":
		return join(ctx, calls, profile, node, rest, session)
	case "say":
		if rest == "" {
			return wrong("Say what the bot is to say.")
		}
		return calls.SayAt(ctx, profile, node, rest)
	case "transcript", "read":
		last := shownLines
		if rest != "" {
			n, err := strconv.Atoi(rest)
			if err != nil || n < 1 {
				return wrong("transcript takes a number of lines, such as 50.")
			}
			last = n
		}
		out, _, err := calls.TranscriptAt(ctx, profile, node, "", last)
		if err != nil {
			return "", err
		}
		if len(out.Lines) == 0 {
			return "Nothing was written down in the call yet.", nil
		}
		head := fmt.Sprintf("The last %s of %d", strs.Count(len(out.Lines), "line"), out.Total)
		if len(out.Lines) == out.Total {
			head = "All " + strs.Count(out.Total, "line")
		}
		return head + ":\n" + strings.Join(out.Lines, "\n"), nil
	case "leave", "stop":
		if rest != "" {
			return wrong(verb + " takes nothing after it.")
		}
		told, err := calls.LeaveAt(ctx, profile, node)
		if err != nil {
			return "", err
		}
		if told.Status.State == meet.Left {
			return "Nothing runs the bot in that call now, so it is called off.", nil
		}
		return "The bot leaves the call within a few seconds, with " + strs.Count(told.Status.Lines, "line") + " written down.", nil
	case "calls", "list":
		kept, _, err := calls.CallsAt(ctx, profile, node)
		if err != nil {
			return "", err
		}
		if len(kept) == 0 {
			return "The bot has not been in a call of this profile yet.", nil
		}
		lines := make([]string, 0, len(kept))
		for _, st := range kept {
			lines = append(lines, Line(st))
		}
		return strings.Join(lines, "\n"), nil
	case "signin":
		if err := calls.SignIn(ctx, profile); err != nil {
			return "", err
		}
		return meet.SigningSaid, nil
	case "signed", "done":
		signed, err := calls.SignedIn(ctx, profile)
		if err != nil {
			return "", err
		}
		return meet.SignedSaid(signed), nil
	case "signout":
		if err := calls.SignOut(profile); err != nil {
			return "", err
		}
		return meet.SignedOutSaid, nil
	}
	return wrong("/meet does not know " + verb + ".")
}

// Has the bot join the call the words name: its address, then speak, for and a length, to and places, in any order
func join(ctx context.Context, calls *meet.Meet, cfg *config.Config, node, words, session string) (string, error) {
	fields := strings.Fields(words)
	joining := meet.Invite{Session: session}
	for i := 0; i < len(fields); i++ {
		word := fields[i]
		switch strings.ToLower(word) {
		case "speak", "transcribe", "listen":
			joining.Mode = strings.ToLower(word)
			if joining.Mode == "listen" {
				joining.Mode = meetconfig.Transcribe
			}
			continue
		case "for":
			if i+1 == len(fields) {
				return wrong("for takes a length, such as 30m or 2h.")
			}
			i++
			length, ok := runner.Interval(fields[i])
			if !ok {
				return wrong(fields[i] + " is no length of time. Give one such as 30m or 2h.")
			}
			joining.Duration = length
			continue
		case "to":
			if i+1 == len(fields) {
				return wrong("to takes the places the summary goes, such as telegram or file:~/notes.md.")
			}
			i++
			joining.Deliver = fields[i]
			continue
		}
		if joining.URL != "" {
			return wrong("join takes one address, not " + word + " too.")
		}
		joining.URL = word
	}
	if joining.URL == "" {
		return wrong("join takes the address of the call, such as https://meet.google.com/abc-defg-hij.")
	}
	told, err := calls.JoinAt(ctx, cfg, node, joining)
	if err != nil {
		return "", err
	}
	where := ""
	if told.Node != "" {
		where = " on " + told.Node
	}
	said := "The bot joins " + told.Status.URL + where + " as " + told.Status.Name + ", "
	if told.Status.Mode == meetconfig.Speak {
		said += "writing down what is said and speaking when asked."
	} else {
		said += "writing down what is said, its microphone off."
	}
	if told.Status.Summary {
		said += " A summary follows once the call ends."
	}
	return strings.TrimSpace(said + " " + told.Said), nil
}

// One line telling a call: when it was asked for, its address, how it stands and how much was written down
func Line(st meet.Status) string {
	line := st.Asked.Local().Format("2006-01-02 15:04") + "  " + st.URL + "  " + State(st) + ", " + strs.Count(st.Lines, "line")
	if st.SummarySaid != "" {
		line += ". Summary: " + strings.TrimSuffix(st.SummarySaid, ".")
	}
	return line
}

// How a call stands, in words a person reads
func State(st meet.Status) string {
	switch st.State {
	case meet.Waiting:
		return "waiting for an icebath to run the bot"
	case meet.Joining:
		return "joining"
	case meet.Lobby:
		return "waiting to be let in"
	case meet.InCall:
		return "in the call"
	case meet.Left:
		return "left: " + Reason(st.Reason)
	}
	return st.State
}

// Why a call ended, in words a person reads
func Reason(reason string) string {
	switch reason {
	case meet.ReasonAsked:
		return "asked to leave"
	case meet.ReasonDuration:
		return "its time ran out"
	case meet.ReasonLobby:
		return "nobody let the bot in"
	case meet.ReasonDenied:
		return "the bot was turned away"
	case meet.ReasonRefused:
		return "Meet refused the bot"
	case meet.ReasonExpired:
		return "nobody answered the bot's knock"
	case meet.ReasonEnded:
		return "the call ended"
	case meet.ReasonRemoved:
		return "the bot was removed from the call"
	case meet.ReasonPageLost:
		return "the page of the call closed"
	case meet.ReasonFailed:
		return "it failed"
	case meet.ReasonStopped:
		return "icebath stopped"
	case meet.ReasonReplaced:
		return "another call took its place"
	case meet.ReasonForgotten:
		return "it was forgotten"
	}
	return reason
}

// How a call stands, as lines a session reads
func Said(st meet.Status, node, note string) string {
	where := ""
	if node != "" {
		where = " on " + node
	}
	lines := []string{"The bot's call" + where + ": " + st.URL + ", " + State(st) + "."}
	if st.Mode == meetconfig.Speak {
		through := ""
		switch st.Route {
		case meetconfig.Page:
			through = " through the page of the call"
		case meetconfig.Device:
			through = " through the virtual microphone " + st.Device
		}
		lines = append(lines, "It may speak"+through+", and said "+strs.Count(st.Spoken, "thing")+" so far.")
	}
	line := strs.Count(st.Lines, "line") + " written down"
	if !st.LastCaption.IsZero() {
		line += ", the last at " + st.LastCaption.Local().Format(time.TimeOnly)
	}
	lines = append(lines, line+".")
	if st.Resumed > 0 {
		lines = append(lines, "Another icebath took the call over "+strs.Count(st.Resumed, "time")+".")
	}
	if st.Error != "" {
		lines = append(lines, "Problem: "+strs.Full(st.Error))
	}
	if st.SummaryOwed {
		lines = append(lines, "Its summary is being written.")
	} else if st.SummarySaid != "" {
		lines = append(lines, "Summary: "+strs.Full(st.SummarySaid))
	}
	if note != "" {
		lines = append(lines, note)
	}
	return strings.Join(lines, "\n")
}
