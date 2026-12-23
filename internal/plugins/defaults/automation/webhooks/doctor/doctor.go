package doctor

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	hooks *server.Service
	host  *runner.Runner
}

func Register(registry *doctor.Registry, hooks *server.Service, host *runner.Runner) {
	registry.Register(checks{hooks: hooks, host: host})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "webhooks.listener", Title: "Webhooks", Area: doctor.AreaAutomation, Order: 20, Run: c.listener},
		{Name: "webhooks.signatures", Title: "Webhook signatures", Area: doctor.AreaAutomation, Order: 21, Run: c.signatures},
		{Name: "webhooks.declared", Title: "Declared routes", Area: doctor.AreaAutomation, Order: 22, Run: c.declared},
	}
}

// declared validates declared webhook routes and reports any saved hooks shadowed by a declared route.
func (c checks) declared(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	declared, hidden, err := c.hooks.Declared(ctx, cfg)
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	reads := 0
	for _, hook := range declared {
		if hook.Problem == "" {
			reads++
			continue
		}
		fix := "Fix " + hook.Setting + " under Webhooks, Declared routes in /settings. Events are rejected until fixed."
		if hook.Managed != "" {
			fix = "Managed by administrator: " + hook.Problem
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Declared route " + hook.Name + " is invalid", Detail: hook.Problem,
			Key: "unread:" + hook.Name, Fix: fix})
	}
	for _, name := range hidden {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Webhook " + name + " (from /webhooks) is shadowed by a declared " +
			"route with the same name", Key: "hidden:" + name, Fix: "Rename one of them, such as with /webhooks edit " + name +
			" name=<new name>. Until then, events for " + name + " go to the declared route."})
	}
	if len(out) == 0 && reads > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(reads, "declared route", "is valid", "are valid")})
	}
	return out, nil
}

// lookedAt is the maximum number of recent events inspected per webhook for signature warnings.
const lookedAt = 20

// signatures checks active HTTP webhooks for unsigned ingress, replayable body-only signatures, and lingering old secrets.
func (c checks) signatures(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	hooks, _, err := c.hooks.Hooks(cfg)
	if err != nil {
		return nil, err
	}
	received, err := c.hooks.Events(cfg, "")
	if err != nil {
		return nil, err
	}
	var out []doctor.Finding
	checked := 0
	for _, hook := range hooks {
		if hook.Disabled || hook.Kind != "" {
			continue
		}
		if hook.Unsigned {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Webhook " + hook.Name + " accepts unsigned events",
				Key: "unsigned:" + hook.Name, Fix: "Run /webhooks edit " + hook.Name + " unsigned=no to verify signatures, then configure the " +
					"secret on the sender. Until then, any local process can post to it."})
			continue
		}
		checked++
		weak, previous, seen := 0, 0, 0
		header := hooksig.SignatureV1Header
		for _, r := range received {
			if r.Hook != hook.Name || r.Scheme == "" {
				continue
			}
			if seen++; seen > lookedAt {
				break
			}
			// Body-only GenericV1 and Icebath signatures lack timestamps. GitLab token security is checked separately.
			switch r.Scheme {
			case hooksig.GenericV1:
				weak++
			case hooksig.Icebath:
				weak, header = weak+1, hooksig.IcebathHeader
			}
			if r.Previous {
				previous++
			}
		}
		if weak > 0 {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Events for webhook " + hook.Name + " sign the body without a timestamp",
				Detail: strs.Count(weak, "recent event") + " signed with " + header, Key: "replayable:" + hook.Name,
				Fix: "Captured events can be replayed. Update the sender to include " + hooksig.TimestampHeader + " and sign with " +
					hooksig.SignatureV2Header + ", then run /webhooks sign " + hook.Name + " and set scheme=generic with /webhooks edit " +
					hook.Name + "."})
		}
		if previous > 0 && time.Now().Before(hook.PreviousUntil) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Sender for webhook " + hook.Name + " still signs with the previous secret",
				Detail: "Previous secret expires " + hook.PreviousUntil.Local().Format("Jan 2 15:04") + ".", Key: "old-secret:" + hook.Name,
				Fix: "Update the sender with the new secret shown on rotation, or rotate the secret again with /webhooks rotate " + hook.Name + "."})
		}
	}
	if len(out) == 0 && checked > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(checked, "webhook", "verifies", "verify") + " event signatures"})
	}
	return out, nil
}

// listener checks webhook store readability, referenced scripts/jobs, and HTTP listener health.
func (c checks) listener(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	hooks, _, err := c.hooks.Hooks(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Cannot read this profile's webhooks", Detail: doctor.Said(err), Key: "unread",
			Fix: "Repair or remove " + server.File(cfg) + "."}}, nil
	}
	active := 0
	var out []doctor.Finding
	for _, hook := range hooks {
		if hook.Disabled {
			continue
		}
		// Non-HTTP webhook kinds (e.g. Microsoft Graph) do not depend on the local HTTP listener.
		if hook.Kind == "" {
			active++
		}
		if hook.Script != "" {
			if _, err := c.host.Script(cfg, hook.Script, ""); err != nil {
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Script for webhook " + hook.Name + " cannot run",
					Detail: doctor.Said(err), Fix: strs.Full(err.Error()), Key: "script:" + hook.Name})
			}
		}
		if hook.CronJob != "" {
			if scheduler, err := c.host.Scheduler(); err == nil {
				if _, err := scheduler.Job(ctx, cfg, hook.CronJob); err != nil {
					out = append(out, doctor.Finding{Status: doctor.Fail, Text: "Webhook " + hook.Name + " references a missing scheduled job",
						Detail: hook.CronJob, Fix: "Choose an existing job with /webhooks edit " + hook.Name + " cron_job=<job>.",
						Key: "job:" + hook.Name})
				}
			}
		}
	}
	if active == 0 {
		return out, nil
	}
	listener := c.hooks.Listener(cfg)
	switch {
	case !listener.GetEnabled():
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "This profile has webhooks, but the listener is disabled",
			Fix: "Turn on Receive under Webhooks, Listener in /settings to receive events.", Key: "off"})
	case !listener.GetListening():
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The webhook listener could not start", Detail: listener.GetProblem(),
			Fix: "Check Address under Webhooks, Listener in /settings and make sure its port is free.", Key: "deaf"})
	case !listener.GetServed():
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "No service is processing this profile's webhook events",
			Fix: "Start icebath to process this profile's webhook events.", Key: "unserved"})
	default:
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(active, "webhook", "is", "are") + " active",
			Detail: listener.GetAddress()})
	}
	return out, nil
}
