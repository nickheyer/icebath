package doctor

import (
	"context"
	"strconv"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	meetconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/googlemeet/meet"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum age of a pending call summary before doctor flags it.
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

// Checks whether the profile can launch a browser, has valid sign-in state, and has a running Meet service.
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
		out = append(out, doctor.Finding{Status: status, Text: "Cannot start a browser for the Google Meet bot on this host", Key: "browser",
			Fix: "Enable browser tools, or run the bot on a peer."})
	}
	if standing.Identity == meetconfig.SignedIn && !standing.Signed {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The Google Meet bot is configured to join signed in, but its browser is not signed in",
			Key: "signin", Fix: "Sign in with /meet signin, or switch identity to guest.",
			Repair: func(context.Context) (string, error) {
				if err := cfg.Set(meetconfig.Identity, meetconfig.Guest); err != nil {
					return "", err
				}
				return "Configured the Google Meet bot to join as a guest.", nil
			}})
	}
	if st, ok := c.calls.Status(cfg); ok && st.State == meet.Waiting && standing.Unserved != "" {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "A Google Meet call is waiting, but no local service is running the bot", Detail: st.URL,
			Key: "unserved", Fix: standing.Unserved})
	}
	if len(out) == 0 {
		joins := "as a guest"
		if standing.Identity == meetconfig.SignedIn {
			joins = "using the browser's signed-in Google account"
		}
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "The Google Meet bot can join calls " + joins})
	}
	return out, nil
}

// Checks virtual microphone availability and detects leftover audio modules from finished calls.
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
			out = append(out, doctor.Finding{Status: status, Text: "The Google Meet bot falls back to speaking through the call page", Detail: missing,
				Key: "device", Fix: strs.Full(missing)})
		} else {
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "The Google Meet bot can speak through a virtual microphone"})
		}
	}
	if left := meet.Leftover(ctx); len(left) > 0 && len(c.calls.Driving()) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Virtual microphone modules from finished Google Meet calls are still loaded",
			Detail: strs.Count(len(left), "module"), Key: "leftover", Fix: "Repair unloads leftover audio modules.",
			Repair: func(ctx context.Context) (string, error) {
				if err := meet.Unload(ctx, meet.Leftover(ctx)); err != nil {
					return "", err
				}
				return "Unloaded leftover virtual microphone modules.", nil
			}})
	}
	return out, nil
}

// Checks recent call outcomes and pending summaries.
func (c checks) kept(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	calls := c.calls.Calls(cfg)
	if len(calls) == 0 {
		return nil, nil
	}
	var out []doctor.Finding
	last := calls[0]
	if last.State == meet.Left && (last.Reason == meet.ReasonFailed || last.Reason == meet.ReasonPageLost) {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The bot's last Google Meet call failed", Detail: last.URL,
			Key: "failed:" + last.ID, Fix: strs.Full(strs.Filled(last.Error, "Run /meet status for details."))})
	}
	owed := 0
	for _, st := range calls {
		if st.SummaryOwed && !st.Ended.IsZero() && time.Since(st.Ended) > owedLong {
			owed++
		}
	}
	if owed > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Google Meet call summaries have been pending for over an hour",
			Detail: strconv.Itoa(owed), Key: "owed",
			Fix: "Check the meeting summaries helper model settings, and verify the Google Meet service is running with /services."})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Recent Google Meet calls succeeded",
			Detail: strs.Count(len(calls), "call") + " saved"})
	}
	return out, nil
}
