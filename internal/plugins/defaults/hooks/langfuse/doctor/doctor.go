package doctor

import (
	"context"
	"net/http"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	traces *traces.Traces
	host   *runner.Runner
}

func Register(registry *doctor.Registry, traced *traces.Traces, host *runner.Runner) {
	registry.Register(checks{traces: traced, host: host})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "langfuse.keys", Title: "Langfuse keys", Area: doctor.AreaExtensions, Order: 60, Run: c.keys},
		{Name: "langfuse.export", Title: "Langfuse traces", Area: doctor.AreaExtensions, Order: 61, Run: c.export},
		{Name: "langfuse.reach", Title: "Langfuse", Area: doctor.AreaExtensions, Order: 62, Reach: doctor.Online, Run: c.reach},
	}
}

// Whether the keys of the profile's Langfuse project are set and read as keys while sending is on, and whether something keeps sending
// off that the person may not know of; nothing for a profile that never set Langfuse up
func (c checks) keys(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	target := traces.Of(cfg)
	set := target.Public != "" || target.Secret != ""
	if !target.Enabled {
		if !set {
			return nil, nil
		}
		return []doctor.Finding{{Status: doctor.Note, Text: "Langfuse keys are set, and sending traces is off", Key: "off",
			Fix: "Turn it on with /langfuse on when the sessions of this profile should go to Langfuse."}}, nil
	}
	var out []doctor.Finding
	if target.Public == "" || target.Secret == "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Sending traces to Langfuse is on, and a key of the project is missing",
			Fix: "Set both keys under Langfuse in the settings, or turn it off with /langfuse off.", Key: "missing"})
	}
	for _, problem := range target.Problems {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "A key of the Langfuse project can't be used", Detail: problem,
			Fix: strs.Full(problem), Key: problem})
	}
	for _, warning := range target.Warnings {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Something set for Langfuse looks wrong", Detail: warning, Fix: strs.Full(warning),
			Key: warning})
	}
	if target.Off != "" && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Sending traces to Langfuse is on, and none are sent", Detail: target.Off,
			Fix: strs.Full(target.Off), Key: "stopped"})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Both keys of the Langfuse project are set and read as keys",
			Detail: target.Public + " at " + target.Shown})
	}
	return out, nil
}

// How sending went in this icebath: the keys refused, the last send failed, observations dropped unsent, batches waiting on disk, the
// service that sends not running
func (c checks) export(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	standing := c.traces.Standing(cfg)
	if !standing.On && standing.Spooled == 0 {
		return nil, nil
	}
	var out []doctor.Finding
	switch {
	case standing.Keys:
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Langfuse refused the keys of the project", Detail: standing.Failure,
			Fix: "Copy both keys again from the project's settings in Langfuse, and check that Address names the Langfuse they are of.", Key: "refused"})
	case standing.Failure != "":
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The last send of traces to Langfuse failed", Detail: standing.Failure,
			Fix: "icebath tries it again for as long as Retry for says. Check that Address under Langfuse in the settings is right and that " +
				"Langfuse answers there.", Key: "failing"})
	}
	if standing.Dropped > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: strs.Count(int(standing.Dropped), "observation") + " of traces were dropped unsent",
			Fix: "Raise Queue or Retry for under Langfuse in the settings, or fix what keeps Langfuse from taking them.", Key: "dropped"})
	}
	if standing.Spooled > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: strs.Count(standing.Spooled, "batch") + " of traces wait on disk for Langfuse",
			Fix: "They are sent once Langfuse takes them, or dropped after a week.", Key: "spooled", Repair: func(ctx context.Context) (string, error) {
				sent, err := c.traces.Send(ctx, cfg.Profile())
				if err != nil {
					return "", err
				}
				return "Langfuse took " + strs.Count(sent, "observation") + ".", nil
			}})
	}
	if standing.On && !standing.Running && c.host != nil {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The service that sends the traces to Langfuse does not run",
			Fix: "Bring it up with /services up langfuse.", Key: "down", Repair: func(context.Context) (string, error) {
				return c.host.Control(traces.Name, runner.VerbUp, 0)
			}})
	}
	if len(out) == 0 && standing.On {
		text := "Nothing failed sending traces to Langfuse"
		if standing.Sent > 0 {
			text = "Langfuse takes the traces sent"
		}
		out = append(out, doctor.Finding{Status: doctor.Good, Text: text, Detail: strs.Count(int(standing.Sent), "observation") + " taken"})
	}
	return out, nil
}

// Whether the profile's Langfuse takes what is sent with its keys, asked by a request that carries no span; nothing while sending is off
func (c checks) reach(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	target := traces.Of(cfg)
	if !target.Enabled || target.Public == "" || target.Secret == "" {
		return nil, nil
	}
	took, err := c.traces.Reach(ctx, cfg)
	if err == nil {
		return []doctor.Finding{{Status: doctor.Good, Text: "Langfuse takes what is sent with the keys of the project",
			Detail: target.Shown + ", " + strs.Span(took)}}, nil
	}
	text, fix, key := "Langfuse can't be reached", "Check that Address under Langfuse in the settings is right, and that this computer reaches it.", "unreached"
	if code := traces.Answer(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
		text, fix, key = "Langfuse refused the keys of the project", "Copy both keys again from the project's settings in Langfuse.", "refused"
	} else if code != 0 {
		text, key = "Langfuse did not take what was sent", "answered"
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: text, Detail: doctor.Said(err), Fix: fix, Key: key}}, nil
}
