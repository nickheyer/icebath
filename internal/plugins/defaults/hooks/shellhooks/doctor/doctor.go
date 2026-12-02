package doctor

import (
	"context"
	"fmt"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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

// Each hook folder of the profile looked at without running it: a HOOK.yaml that does not read, a command that is not there, a folder never
// allowed or changed since it was allowed so it does not run, one that keeps failing or timing out, and the events it names that nothing
// in this icebath fires
func (c checks) folders(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	runs := c.shell.Runs(cfg)
	fine := 0
	for _, f := range c.shell.Folders(cfg) {
		key := f.Base
		ran := runs[hooks.FolderKey(f.Dir)]
		// Events nothing here fires are told of beside how the folder stands, as it may still run on its others
		if idle := c.shell.Idle(f); f.Err == nil && len(idle) > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The hook folder " + f.Base + " names events nothing in this icebath fires",
				Detail: strs.And(idle), Key: "unfired:" + key, Fix: "It never runs on them. Name other events in its HOOK.yaml, or take these out."})
		}
		switch {
		case f.Err != nil:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The hook folder " + f.Base + " does not read", Detail: f.Dir,
				Key: "unread:" + key, Fix: strs.Full(f.Err.Error()) + " Correct its HOOK.yaml, or remove the folder."})
		case f.Off:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: "The hook folder " + f.Base + " is turned off", Detail: f.Dir, Key: "off:" + key,
				Fix: "Turn it on in /hooks when you want it to run."})
		case !f.Present():
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The command of the hook folder " + f.Base + " is not there or can't run",
				Detail: f.Folder.Command, Key: "command:" + key,
				Fix: "Put the program its HOOK.yaml names in " + f.Dir + " and make it runnable, such as with chmod +x, or name another command."})
		case f.Changed && !f.Unasked:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The hook folder " + f.Base + " changed since it was allowed, so it does not run",
				Detail: f.Dir, Key: "changed:" + key, Fix: "Read what changed in its HOOK.yaml and its command, then allow it again in /hooks."})
		case !f.Runs():
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The hook folder " + f.Base + " is not allowed, so it never runs",
				Detail: f.Dir, Key: "unallowed:" + key, Fix: "Allow it in /hooks once you read what it does."})
		case ran.Lates >= hooks.Late:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The hook folder " + f.Base + " keeps timing out",
				Detail: fmt.Sprintf("its last %d runs, %d s each", ran.Lates, f.Folder.Timeout), Key: "late:" + key,
				Fix: "Make its command end sooner, or give it a longer timeout in its HOOK.yaml."})
		case ran.Failures >= hooks.Late:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The hook folder " + f.Base + " keeps failing",
				Detail: strs.Line(ran.Failure), Key: "failing:" + key, Fix: "Test it in /hooks to see why its command fails."})
		default:
			fine++
		}
	}
	if fine > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(fine, "hook folder", "is", "are") + " allowed and can run"})
	}
	return out, nil
}

// Name of a hook as a person reads it: its command as the settings write it, and the event it is set on
func named(spec hooks.Spec) string {
	return spec.Written + " on " + shellconfig.PointOf(spec.Event).Title
}

// Each shell hook of the profile looked at without running it, as alpha's hooks doctor did: its script missing or not runnable, the hook
// never allowed so it never runs, its script changed since it was allowed, or its event one nothing in this icebath fires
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
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The hook " + named(spec) + " can't run", Key: "unrunnable:" + key,
				Fix: "Make its script runnable, such as with chmod +x, or correct its path in /hooks."})
		case !check.Allowed:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The hook " + named(spec) + " is not allowed, so it never runs",
				Key: "unallowed:" + key, Fix: "Allow it in /hooks once you read what it does."})
		case check.Drift == 1:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The script of the hook " + named(spec) + " changed since it was allowed",
				Detail: check.DriftWas + " then, " + check.DriftNow + " now", Key: "changed:" + key,
				Fix: "Read what changed, then allow it again in /hooks."})
		case ran.Lates >= hooks.Late:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The hook " + named(spec) + " keeps timing out",
				Detail: fmt.Sprintf("its last %d runs, %d s each", ran.Lates, spec.Timeout), Key: "late:" + key,
				Fix: "Make its script end sooner, or give it more time in /hooks."})
		case ran.Failures >= hooks.Late:
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The hook " + named(spec) + " keeps failing", Detail: strs.Line(ran.Failure),
				Key: "failing:" + key, Fix: "Test it in /hooks to see why its script fails."})
		case c.shell.Unfired(spec.Event):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Nothing in this icebath fires the event of the hook " + named(spec) +
				", so it never runs", Key: "unfired:" + key, Fix: "Set it on another event in /hooks, or remove it."})
		default:
			fine++
		}
	}
	if fine > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(fine, "shell hook", "is", "are") + " allowed and can run"})
	}
	return out, nil
}

// Each allowed shell hook run once on a sample of its event: whether it ends in time and answers nothing or JSON
func (c checks) runs(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, spec := range c.shell.Configured(cfg) {
		check, err := c.shell.Check(ctx, cfg, spec)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The hook " + named(spec) + " could not be run", Detail: doctor.Said(err),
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
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The hook " + named(spec) + " did not end in time",
				Detail: fmt.Sprintf("it may take %d s", spec.Timeout), Key: "late:" + key,
				Fix: "Make the script end sooner, or give it more time in /hooks."})
		case run.Error != "":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The hook " + named(spec) + " failed on a sample event",
				Detail: strs.Line(run.Error), Key: "error:" + key, Fix: "Run its script by hand with the sample of /hooks to see why."})
		case check.Output == "invalid":
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The hook " + named(spec) + " printed something that is not JSON",
				Detail: strs.Clip(strs.Line(run.Stdout), 120), Key: "output:" + key,
				Fix: "Have the script print nothing, or one JSON object icebath acts on."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "The hook " + named(spec) + " runs", Detail: "in " + took, Key: "runs:" + key})
		}
	}
	return out, nil
}

// Each outbound webhook sent a sample of its first event: whether its address takes it
func (c checks) webhooks(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, target := range c.shell.Targets(cfg) {
		if target.Missing {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The webhook " + target.Label() + " posts unsigned",
				Detail: target.Variable + " is not set", Key: "unsigned:" + target.Key,
				Fix: "Set " + target.Variable + " in the .env of the profile, or name another variable on the page of the webhook in /hooks."})
		}
		if unposted := c.shell.Unposted(target); len(unposted) > 0 {
			titles := make([]string, len(unposted))
			for i, event := range unposted {
				titles[i] = shellconfig.PointOf(event).Title
			}
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The webhook " + target.Label() + " posts events nothing in this icebath fires",
				Detail: strs.And(titles), Key: "unfired:" + target.Key, Fix: "It never posts them. Tick other events on its page in /hooks."})
		}
		ok, status, said, err := c.shell.TestWebhook(ctx, cfg, target.Key)
		switch {
		case err != nil:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The webhook " + target.Label() + " can't post", Detail: doctor.Said(err),
				Key: "failed:" + target.Key, Fix: "Check its address in /hooks."})
		case !ok:
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The address of the webhook " + target.Label() + " refuses its posts",
				Detail: fmt.Sprintf("HTTP %d: %s", status, strs.Line(said)), Key: "refused:" + target.Key,
				Fix: "Check the address and the secret of the webhook in /hooks."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "The webhook " + target.Label() + " posts", Key: "posts:" + target.Key})
		}
	}
	return out, nil
}
