package doctor

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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

// keys validates configured Langfuse project keys and export flags.
func (c checks) keys(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	target := traces.Of(cfg)
	set := target.Public != "" || target.Secret != ""
	if !target.Enabled {
		if !set {
			return nil, nil
		}
		return []doctor.Finding{{Status: doctor.Note, Text: "Langfuse keys are configured, but trace export is disabled", Key: "off",
			Fix: "Run /langfuse on to enable trace export for this profile."}}, nil
	}
	var out []doctor.Finding
	if target.Public == "" || target.Secret == "" {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Langfuse trace export is enabled, but a project key is missing",
			Fix: "Set both keys in Langfuse settings, or disable tracing with /langfuse off.", Key: "missing"})
	}
	for _, problem := range target.Problems {
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Invalid Langfuse project key", Detail: problem,
			Fix: strs.Full(problem), Key: problem})
	}
	for _, warning := range target.Warnings {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Langfuse configuration warning", Detail: warning, Fix: strs.Full(warning),
			Key: warning})
	}
	if target.Off != "" && len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Langfuse trace export is enabled, but tracing is paused", Detail: target.Off,
			Fix: strs.Full(target.Off), Key: "stopped"})
	}
	if len(out) == 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: "Langfuse project keys are configured",
			Detail: target.Public + " at " + target.Shown})
	}
	return out, nil
}

// export checks recent export failures, dropped observations, spooled batches, and service status.
func (c checks) export(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	standing := c.traces.Standing(cfg)
	if !standing.On && standing.Spooled == 0 {
		return nil, nil
	}
	var out []doctor.Finding
	switch {
	case standing.Keys:
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Langfuse rejected the project keys", Detail: standing.Failure,
			Fix: "Re-copy both keys from your Langfuse project settings and verify the Address URL.", Key: "refused"})
	case standing.Failure != "":
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Last Langfuse trace export failed", Detail: standing.Failure,
			Fix: "Batches retry until Retry window expires. Verify Address in Langfuse settings and network connectivity.", Key: "failing"})
	}
	if standing.Dropped > 0 {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: strs.Count(int(standing.Dropped), "observation") + " dropped unsent",
			Fix: "Increase Queue or Retry window in Langfuse settings, or resolve export errors.", Key: "dropped"})
	}
	if standing.Spooled > 0 {
		out = append(out, doctor.Finding{Status: doctor.Note, Text: strs.Count(standing.Spooled, "batch") + " spooled on disk waiting for export",
			Fix: "Spooled batches export once Langfuse is reachable, or expire after 7 days.", Key: "spooled", Repair: func(ctx context.Context) (string, error) {
				said, failed := c.traces.Flushed(ctx, cfg.Profile())
				if failed {
					return "", errors.New(said)
				}
				return said, nil
			}})
	}
	if slices.Contains(standing.Warnings, traces.Stopped) {
		down := doctor.Finding{Status: doctor.Warn, Text: "Langfuse export service is stopped", Detail: traces.Stopped, Fix: traces.Starting,
			Key: "down"}
		if c.host != nil {
			down.Repair = func(context.Context) (string, error) {
				return c.host.Control(traces.Name, runner.VerbUp, 0)
			}
		}
		out = append(out, down)
	}
	if len(out) == 0 && standing.On {
		text := "Langfuse trace export is healthy"
		if standing.Sent > 0 {
			text = "Langfuse trace export is succeeding"
		}
		out = append(out, doctor.Finding{Status: doctor.Good, Text: text, Detail: strs.Count(int(standing.Sent), "observation") + " exported"})
	}
	return out, nil
}

// reach verifies connectivity and authentication against the configured Langfuse endpoint.
func (c checks) reach(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	target := traces.Of(cfg)
	if !target.Enabled || target.Public == "" || target.Secret == "" {
		return nil, nil
	}
	took, err := c.traces.Reach(ctx, cfg)
	if err == nil {
		return []doctor.Finding{{Status: doctor.Good, Text: "Langfuse endpoint accepts the configured project keys",
			Detail: target.Shown + ", " + strs.Span(took)}}, nil
	}
	text, fix, key := "Langfuse is unreachable", "Verify Address in Langfuse settings and check network connectivity.", "unreached"
	if code := traces.Answer(err); code == http.StatusUnauthorized || code == http.StatusForbidden {
		text, fix, key = "Langfuse rejected the project keys", "Re-copy both keys from your Langfuse project settings.", "refused"
	} else if code != 0 {
		text, key = "Langfuse rejected the test request", "answered"
	}
	return []doctor.Finding{{Status: doctor.Fail, Text: text, Detail: doctor.Said(err), Fix: fix, Key: key}}, nil
}
