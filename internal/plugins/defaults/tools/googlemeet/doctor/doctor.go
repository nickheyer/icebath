package doctor

import (
	"context"
	"strconv"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	meetconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a summary may stay owed before it is a problem
const owedLong = time.Hour

type checks struct {
	calls *meet.Meet
}

func Register(registry *doctor.Registry, calls *meet.Meet) {
	registry.Register(checks{calls: calls})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "meet.bot", Title: "Google Meet bot", Area: doctor.AreaTools, Order: 85, Run: c.bot},
		{Name: "meet.voice", Title: "Google Meet voice", Area: doctor.AreaTools, Order: 86, Run: c.voice},
		{Name: "meet.calls", Title: "Google Meet calls", Area: doctor.AreaTools, Order: 87, Run: c.kept},
	}
}

// Whether the bot can sit in a call here: a browser it starts, the sign-in it is set to join with, and something that runs it; nothing
// for a profile that never used it
func (c checks) bot(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !meet.Used(cfg) {
		return nil, nil
	}
	standing := c.calls.Standing(ctx, cfg)
	var out []doctor.Finding
	if !standing.Launches {
		status := doctor.Warn
		if len(standing.Peers) > 0 {
			status = doctor.Note
		}
		out = append(out, doctor.Finding{Status: status, Text: "No browser can be started here for the Google Meet bot", Key: "browser",
			Fix: "Turn the browser tools on, or have the bot sit in calls on a peer."})
	}
	if standing.Identity == meetconfig.SignedIn && !standing.Signed {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The Google Meet bot is set to join signed in, and its browser holds no sign-in",
			Key: "signin", Fix: "Sign it in with /meet signin, or set it to join as a guest.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(meetconfig.Identity, meetconfig.Guest); err != nil {
					return "", err
				}
				return "The Google Meet bot joins as a guest now.", nil
			}})
	}
	if st, ok := c.calls.Status(cfg); ok && st.State == meet.Waiting && standing.Unserved != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A Google Meet call waits, and nothing here runs the bot", Detail: st.URL,
			Key: "unserved", Fix: standing.Unserved})
	}
	if len(out) == 0 {
		joins := "as a guest"
		if standing.Identity == meetconfig.SignedIn {
			joins = "as the Google account its browser is signed in to"
		}
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The Google Meet bot can join calls " + joins})
	}
	return out, nil
}

// Whether the bot can speak through a virtual microphone where the profile wants it to, and whether one is left loaded by a call that is
// over
func (c checks) voice(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	wants := cfg.GetString(meetconfig.VoiceRoute) == meetconfig.Device ||
		cfg.GetString(meetconfig.Mode) == meetconfig.Speak && cfg.GetString(meetconfig.VoiceRoute) == meetconfig.Auto
	if wants && meet.Used(cfg) {
		if missing := meet.DeviceMissing(ctx); missing != "" {
			status := doctor.Note
			if cfg.GetString(meetconfig.VoiceRoute) == meetconfig.Device {
				status = doctor.Warn
			}
			out = append(out, doctor.Finding{Status: status, Text: "The Google Meet bot speaks through the page of the call", Detail: missing,
				Key: "device", Fix: strs.Full(missing)})
		} else {
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "The Google Meet bot can speak through a virtual microphone"})
		}
	}
	if left := meet.Leftover(ctx); len(left) > 0 && len(c.calls.Driving()) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Virtual microphones of Google Meet calls that are over are still loaded",
			Detail: strs.Count(len(left), "module"), Key: "leftover", Fix: "Repair unloads them.",
			Repair: func(ctx context.Context) (string, error) {
				if err := meet.Unload(ctx, meet.Leftover(ctx)); err != nil {
					return "", err
				}
				return "The virtual microphones are unloaded.", nil
			}})
	}
	return out, nil
}

// How the calls kept went: the last one failed, summaries owed for long
func (c checks) kept(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	calls := c.calls.Calls(cfg)
	if len(calls) == 0 {
		return nil, nil
	}
	var out []doctor.Finding
	last := calls[0]
	if last.State == meet.Left && (last.Reason == meet.ReasonFailed || last.Reason == meet.ReasonPageLost) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The last Google Meet call of the bot failed", Detail: last.URL,
			Key: "failed:" + last.ID, Fix: strs.Full(strs.Filled(last.Error, "Look at /meet status for what happened."))})
	}
	owed := 0
	for _, st := range calls {
		if st.SummaryOwed && !st.Ended.IsZero() && time.Since(st.Ended) > owedLong {
			owed++
		}
	}
	if owed > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Summaries of Google Meet calls are owed for over an hour",
			Detail: strconv.Itoa(owed), Key: "owed",
			Fix: "Summaries are written by the helper model of meeting summaries. Check it works in the settings of helper models, and " +
				"that the Google Meet service runs, with /services."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The Google Meet calls of the bot went well",
			Detail: strs.Count(len(calls), "call") + " kept"})
	}
	return out, nil
}
