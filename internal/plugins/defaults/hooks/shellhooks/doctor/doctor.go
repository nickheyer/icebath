package doctor

import (
	"context"
	"fmt"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	shellconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	shell *hooks.Registrant
}

func Register(registry *doctor.Registry, shell *hooks.Registrant) {
	registry.Register(checks{shell: shell})
}

func (c checks) Checks(cfg *config.Config) []doctor.Check {
	out := []doctor.Check{{Name: "hooks.shell", Title: "Shell hooks", Area: doctor.AreaExtensions, Order: 40, Run: c.inspected}}
	if len(c.shell.Configured(cfg)) > 0 {
		out = append(out, doctor.Check{Name: "hooks.shell.runs", Title: "Shell hooks run", Area: doctor.AreaExtensions, Order: 41,
			Reach: doctor.Live, Limit: 2 * time.Minute, Run: c.runs})
	}
	if len(c.shell.Targets(cfg)) > 0 {
		out = append(out, doctor.Check{Name: "hooks.webhooks", Title: "Outbound webhooks", Area: doctor.AreaExtensions, Order: 42,
			Reach: doctor.Live, Limit: time.Minute, Run: c.webhooks})
	}
	if cfg.GetBool(shellconfig.Folders) {
		out = append(out, doctor.Check{Name: "hooks.folders", Title: "Hook folders", Area: doctor.AreaExtensions, Order: 43, Run: c.folders})
	}
	return out
}

// folders inspects profile hook folders without executing them.
func (c checks) folders(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	runs := c.shell.Runs(cfg)
	fine := 0
	for _, f := range c.shell.Folders(cfg) {
		key := f.Base
		ran := runs[hooks.FolderKey(f.Dir)]
		// Report unfired events alongside folder status since the folder may still run on other events.
		if idle := c.shell.Idle(f); f.Err == nil && len(idle) > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook folder " + f.Base + " references events not fired by this build",
				Detail: strs.And(idle), Key: "unfired:" + key, Fix: "It will never run for those events. Update or remove them in HOOK.yaml."})
		}
		switch {
		case f.Err != nil:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Hook folder " + f.Base + " is invalid", Detail: f.Dir,
				Key: "unread:" + key, Fix: strs.Full(f.Err.Error()) + " Fix its HOOK.yaml or remove the folder."})
		case f.Off:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "Hook folder " + f.Base + " is disabled", Detail: f.Dir, Key: "off:" + key,
				Fix: "Turn it on with " + hooks.Slash("folder", f.Base, "on") + " to run it."})
		case !f.Present():
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Hook folder " + f.Base + " has a missing or non-executable command",
				Detail: f.Folder.Command, Key: "command:" + key,
				Fix: "Place the executable from HOOK.yaml in " + f.Dir + " and run chmod +x, or update command."})
		case f.Changed && !f.Unasked:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook folder " + f.Base + " changed since approval and will not run",
				Detail: f.Dir, Key: "changed:" + key, Fix: "Review the changes to HOOK.yaml and its command, then approve it again with " +
					hooks.Slash("folder", f.Base, "allow") + "."})
		case !f.Runs():
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook folder " + f.Base + " is not approved and will not run",
				Detail: f.Dir, Key: "unallowed:" + key, Fix: "Review what it does, then approve it with " + hooks.Slash("folder", f.Base, "allow") +
					"."})
		case ran.Lates >= hooks.Late:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook folder " + f.Base + " repeatedly times out",
				Detail: fmt.Sprintf("last %d runs, %d s each", ran.Lates, f.Folder.Timeout), Key: "late:" + key,
				Fix: "Speed up the command or increase timeout in HOOK.yaml."})
		case hooks.Failing(ran):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook folder " + f.Base + " repeatedly fails",
				Detail: strs.Line(ran.Failure), Key: "failing:" + key, Fix: "Run it with " + hooks.Slash("folder", f.Base, "test") +
					" to see the command error."})
		default:
			fine++
		}
	}
	if fine > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(fine, "hook folder", "is", "are") + " approved and runnable"})
	}
	return out, nil
}

// named formats a hook's configured command and event title.
func named(spec hooks.Spec) string {
	return spec.Written + " on " + shellconfig.PointOf(spec.Event).Title
}

// slower is the repair hint for a hook that runs out of time.
func slower(spec hooks.Spec) string {
	return "Speed up the script, or raise its timeout with " + hooks.Slash("edit", spec.Event, spec.Written, "--timeout", "<seconds>") + "."
}

// tested is the repair hint for a hook whose script fails.
func tested(spec hooks.Spec) string {
	return "Run it with " + hooks.Slash("test", spec.Event, spec.Written) + " to see the script error."
}

// inspected checks configured shell hooks without executing them.
func (c checks) inspected(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	fine := 0
	runs := c.shell.Runs(cfg)
	for _, spec := range c.shell.Configured(cfg) {
		check, err := c.shell.Inspect(cfg, spec)
		if err != nil {
			return nil, err
		}
		key := spec.Event + ":" + spec.Written
		ran := runs[hooks.HookKey(spec)]
		switch {
		case !check.Runnable:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Hook " + named(spec) + " cannot run", Key: "unrunnable:" + key,
				Fix: "Make the script executable with chmod +x, or fix its path with " + hooks.Slash("edit", spec.Event, spec.Written, "--to",
					"<command>") + "."})
		case !check.Allowed:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook " + named(spec) + " is not approved and will not run",
				Key: "unallowed:" + key, Fix: "Review what it does, then approve it with " + hooks.Slash("allow", spec.Event, spec.Written) + "."})
		case check.Drift == 1:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook " + named(spec) + " script changed since approval",
				Detail: check.DriftWas + " then, " + check.DriftNow + " now", Key: "changed:" + key,
				Fix: "Review the changes, then approve it again with " + hooks.Slash("allow", spec.Event, spec.Written) + "."})
		case ran.Lates >= hooks.Late:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook " + named(spec) + " repeatedly times out",
				Detail: fmt.Sprintf("last %d runs, %d s each", ran.Lates, spec.Timeout), Key: "late:" + key, Fix: slower(spec)})
		case hooks.Failing(ran):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook " + named(spec) + " repeatedly fails", Detail: strs.Line(ran.Failure),
				Key: "failing:" + key, Fix: tested(spec)})
		case c.shell.Unfired(spec.Event):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Hook " + named(spec) + " listens to an event not fired by this build",
				Key: "unfired:" + key, Fix: "Move it with " + hooks.Slash("edit", spec.Event, spec.Written, "--event", "<event>") +
					", or remove it with " + hooks.Slash("remove", spec.Event, spec.Written) + "."})
		default:
			fine++
		}
	}
	if fine > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(fine, "shell hook", "is", "are") + " approved and runnable"})
	}
	return out, nil
}

// runs executes each approved shell hook once on a sample event and checks exit status and JSON output.
func (c checks) runs(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, spec := range c.shell.Configured(cfg) {
		check, err := c.shell.Check(ctx, cfg, spec)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Hook " + named(spec) + " failed to start", Detail: doctor.Said(err),
				Key: "failed:" + spec.Event + ":" + spec.Written})
			continue
		}
		run := check.Run
		if run == nil {
			continue
		}
		key := spec.Event + ":" + spec.Written
		took := strs.Span(run.Took.Round(time.Millisecond))
		switch {
		case run.TimedOut:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Hook " + named(spec) + " timed out",
				Detail: fmt.Sprintf("timeout %d s", spec.Timeout), Key: "late:" + key, Fix: slower(spec)})
		case run.Error != "":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Hook " + named(spec) + " failed on a sample event",
				Detail: strs.Line(run.Error), Key: "error:" + key, Fix: tested(spec)})
		case check.Output == "invalid":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Hook " + named(spec) + " printed invalid JSON",
				Detail: strs.Line(run.Stdout), Key: "output:" + key,
				Fix: "Have the script print nothing or a single JSON object."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "Hook " + named(spec) + " succeeded", Detail: "in " + took, Key: "runs:" + key})
		}
	}
	return out, nil
}

// webhooks sends a sample event to each configured webhook that is not paused and reports delivery errors.
func (c checks) webhooks(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, target := range c.shell.Targets(cfg) {
		set := func(field, value string) string { return hooks.Slash("webhook", "set", target.Key, field, value) }
		if target.Missing {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Webhook " + target.Label() + " is paused and sends no events",
				Detail: target.PausedBy(), Key: "paused:" + target.Key,
				Fix: "Set " + target.Variable + " in the profile .env, or name another variable with " + set("secret-variable", "<name>") + "."})
		}
		if unposted := c.shell.Unposted(target); len(unposted) > 0 {
			titles := make([]string, len(unposted))
			for i, event := range unposted {
				titles[i] = shellconfig.PointOf(event).Title
			}
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Webhook " + target.Label() + " subscribes to events not fired by this build",
				Detail: strs.And(titles), Key: "unfired:" + target.Key, Fix: "Choose events this build fires with " + set("events", "<event>") +
					". List them with " + hooks.Slash("events") + "."})
		}
		if target.Missing {
			continue
		}
		tried, err := c.shell.TestWebhook(ctx, cfg, target.Key, "")
		switch {
		case err != nil:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Webhook " + target.Label() + " failed to post", Detail: doctor.Said(err),
				Key: "failed:" + target.Key, Fix: "Check its address with " + set("address", "<url>") + "."})
		case !tried.OK:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Webhook " + target.Label() + " rejected the sample post",
				Detail: fmt.Sprintf("HTTP %d: %s", tried.Status, strs.Line(tried.Said)), Key: "refused:" + target.Key,
				Fix: "Check its address with " + set("address", "<url>") + " and its secret with " + set("secret", "<secret>") + "."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "Webhook " + target.Label() + " succeeded", Key: "posts:" + target.Key})
		}
	}
	return out, nil
}
