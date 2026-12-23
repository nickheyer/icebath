package words

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage is the /meet slash command syntax.
const Usage = "/meet [@<peer>] [status | join <address> [speak] [for <time>] [to <places>] | say <text> | transcript [<lines>] | leave | " +
	"calls | signin | signed | signout]"

// Default number of transcript lines displayed when no count is specified.
const shownLines = 20

// Splits text into its first whitespace-delimited token and the remainder.
func cut(text string) (string, string) {
	text = strings.TrimSpace(text)
	word, rest, _ := strings.Cut(text, " ")
	return word, strings.TrimSpace(rest)
}

// Formats a /meet usage error response.
func wrong(why string) (string, error) {
	return slash.Answered("", slash.Wrong("meet", Usage, why))
}

// Run executes a /meet command for profile; chat apps may only read status unless FromChats is enabled, and cannot manage sign-in.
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
		return "Usage: " + Usage + "\n/meet shows the bot's call status. Use join with a call URL to transcribe captions. " +
			"Add speak to allow speech, for 30m to set a duration limit, or to <destination> for summary delivery.\n" +
			"During a call, say speaks text aloud, transcript shows recent lines, and leave disconnects the bot. Use calls to list saved calls.\n" +
			"Use signin to open Google sign-in in the bot's browser, signed to verify completion, and signout to clear the login. " +
			"Prefix with @<peer> to target a peer, or @auto if only one peer supports calls.", nil
	}
	local := access.Local(platform)
	switch verb {
	case "signin", "signed", "done", "signout":
		if !local {
			return "", errors.New("The meeting bot's Google sign-in is managed from an icebath client, never from a chat app. Send /meet " +
				verb + " from your icebath client.")
		}
	case "status", "show":
	default:
		if !local && !profile.GetBool(meetconfig.FromChats) {
			return "", errors.New("Controlling calls from chat apps is turned off for this profile. Turn on " + meetconfig.FromChats +
				" from your icebath client to allow it.")
		}
	}
	switch verb {
	case "status", "show":
		if rest != "" {
			return wrong(verb + " takes no arguments.")
		}
		told, err := calls.StatusAt(ctx, profile, node)
		if err != nil {
			return "", err
		}
		if !told.Found {
			return "No Google Meet calls recorded for this profile yet. Use /meet join with a call URL.", nil
		}
		return Said(told.Status, told.Node, told.Said), nil
	case "join":
		return join(ctx, calls, profile, node, rest, session)
	case "say":
		if rest == "" {
			return wrong("Enter the text for the bot to speak.")
		}
		return calls.SayAt(ctx, profile, node, rest)
	case "transcript", "read":
		last := shownLines
		if rest != "" {
			n, err := strconv.Atoi(rest)
			if err != nil || n < 1 {
				return wrong("transcript expects a positive line count, such as 50.")
			}
			last = n
		}
		out, _, err := calls.TranscriptAt(ctx, profile, node, "", last)
		if err != nil {
			return "", err
		}
		if len(out.Lines) == 0 {
			return "The transcript is empty.", nil
		}
		head := fmt.Sprintf("Last %s of %d", strs.Count(len(out.Lines), "line"), out.Total)
		if len(out.Lines) == out.Total {
			head = "All " + strs.Count(out.Total, "line")
		}
		return head + ":\n" + strings.Join(out.Lines, "\n"), nil
	case "leave", "stop":
		if rest != "" {
			return wrong(verb + " takes no arguments.")
		}
		told, err := calls.LeaveAt(ctx, profile, node)
		if err != nil {
			return "", err
		}
		if told.Status.State == meet.Left {
			return "The bot is no longer active in that call, so the call is marked as ended.", nil
		}
		return "Leaving the call shortly (" + strs.Count(told.Status.Lines, "line") + " transcribed).", nil
	case "calls", "list":
		kept, _, err := calls.CallsAt(ctx, profile, node)
		if err != nil {
			return "", err
		}
		if len(kept) == 0 {
			return "No Google Meet calls recorded for this profile yet.", nil
		}
		lines := make([]string, 0, len(kept))
		for _, st := range kept {
			lines = append(lines, Line(st))
		}
		return strings.Join(lines, "\n"), nil
	case "signin":
		// Signing in lets the meeting bot join calls as the Google account, so it is refused to a sender who may not lower a
		// protection (tools.GuardOf), and held for a client run through MeetService.Command as MeetService.SignIn holds it.
		if why := tools.GuardOf(ctx); why != "" {
			return "", errors.New("Signing in lets the meeting bot join calls as your Google account, so it was not started. " + why)
		}
		if err := server.Demand(ctx, server.CanLower, "/meet signin"); err != nil {
			return "", err
		}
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
	return wrong("Unknown /meet command " + verb + ".")
}

// Parses /meet join arguments and starts the call.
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
				return wrong("Enter a duration after 'for', such as 30m or 2h.")
			}
			i++
			length, ok := runner.Interval(fields[i])
			if !ok {
				return wrong(fields[i] + " is not a valid duration. Use a format such as 30m or 2h.")
			}
			joining.Duration = length
			continue
		case "to":
			if i+1 == len(fields) {
				return wrong("Enter a summary destination after 'to', such as telegram or file:~/notes.md.")
			}
			i++
			joining.Deliver = fields[i]
			continue
		}
		if joining.URL != "" {
			return wrong("join accepts only one call URL; unexpected argument " + word + ".")
		}
		joining.URL = word
	}
	if joining.URL == "" {
		return wrong("join requires a call URL, such as https://meet.google.com/abc-defg-hij.")
	}
	told, err := calls.JoinAt(ctx, cfg, node, joining)
	if err != nil {
		return "", err
	}
	where := ""
	if told.Node != "" {
		where = " on " + told.Node
	}
	said := "Joining " + told.Status.URL + where + " as " + told.Status.Name + ", "
	if told.Status.Mode == meetconfig.Speak {
		said += "transcribing and speaking on request."
	} else {
		said += "transcribing with microphone muted."
	}
	if told.Status.Summary {
		said += " A summary will be delivered after the call ends."
	}
	return strings.TrimSpace(said + " " + told.Said), nil
}

// Line formats a single-line summary of a call status.
func Line(st meet.Status) string {
	line := st.Asked.Local().Format("2006-01-02 15:04") + "  " + st.URL + "  " + State(st) + ", " + strs.Count(st.Lines, "line")
	if st.SummarySaid != "" {
		line += ". Summary: " + strings.TrimSuffix(st.SummarySaid, ".")
	}
	return line
}

// State returns a human-readable call state description.
func State(st meet.Status) string {
	switch st.State {
	case meet.Waiting:
		return "waiting for an icebath runner"
	case meet.Joining:
		return "joining"
	case meet.Lobby:
		return "waiting for admission"
	case meet.InCall:
		return "in the call"
	case meet.Left:
		return "left: " + Reason(st.Reason)
	}
	return st.State
}

// Reason returns a human-readable call termination reason.
func Reason(reason string) string {
	switch reason {
	case meet.ReasonAsked:
		return "asked to leave"
	case meet.ReasonDuration:
		return "duration limit reached"
	case meet.ReasonLobby:
		return "lobby timeout"
	case meet.ReasonDenied:
		return "access denied"
	case meet.ReasonRefused:
		return "Meet refused entry"
	case meet.ReasonExpired:
		return "join request expired"
	case meet.ReasonEnded:
		return "call ended"
	case meet.ReasonRemoved:
		return "removed from call"
	case meet.ReasonPageLost:
		return "call page closed"
	case meet.ReasonFailed:
		return "failed"
	case meet.ReasonStopped:
		return "icebath stopped"
	case meet.ReasonReplaced:
		return "replaced by another call"
	case meet.ReasonForgotten:
		return "forgotten"
	}
	return reason
}

// Said formats a multi-line call status report.
func Said(st meet.Status, node, note string) string {
	where := ""
	if node != "" {
		where = " on " + node
	}
	lines := []string{"Bot call" + where + ": " + st.URL + ", " + State(st) + "."}
	if st.Mode == meetconfig.Speak {
		through := ""
		switch st.Route {
		case meetconfig.Page:
			through = " via the call page"
		case meetconfig.Device:
			through = " via virtual microphone " + st.Device
		}
		lines = append(lines, "Speech enabled"+through+"; spoken "+strs.Count(st.Spoken, "message")+".")
	}
	line := strs.Count(st.Lines, "line") + " transcribed"
	if !st.LastCaption.IsZero() {
		line += ", last at " + st.LastCaption.Local().Format(time.TimeOnly)
	}
	lines = append(lines, line+".")
	if st.Resumed > 0 {
		lines = append(lines, "Call resumed "+strs.Count(st.Resumed, "time")+".")
	}
	if st.Error != "" {
		lines = append(lines, "Problem: "+strs.Full(st.Error))
	}
	if st.SummaryOwed {
		lines = append(lines, "Summary generation in progress.")
	} else if st.SummarySaid != "" {
		lines = append(lines, "Summary: "+strs.Full(st.SummarySaid))
	}
	if note != "" {
		lines = append(lines, note)
	}
	return strings.Join(lines, "\n")
}
