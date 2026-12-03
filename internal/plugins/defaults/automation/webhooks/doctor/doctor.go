package doctor

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/server"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
		{Name: "webhooks.signatures", Title: "Signatures of webhooks", Area: doctor.AreaAutomation, Order: 21, Run: c.signatures},
		{Name: "webhooks.declared", Title: "Routes the settings declare", Area: doctor.AreaAutomation, Order: 22, Run: c.declared},
	}
}

// Whether every route the settings of the profile declare reads, each that does not refusing its events until it does, and webhooks made
// in /webhooks that a declared route of the same name hides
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
		fix := "Put " + hook.Setting + " right in the settings, under Webhooks, Declared routes. Its events are refused until then."
		if hook.Managed != "" {
			fix = "Your administrator declares it, so tell them: " + hook.Problem
		}
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The declared route " + hook.Name + " does not read", Detail: hook.Problem,
			Key: "unread:" + hook.Name, Fix: fix})
	}
	for _, name := range hidden {
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The webhook " + name + " made in /webhooks is hidden by the route of " +
			"that name the settings declare", Key: "hidden:" + name, Fix: "Give one of them another name; until then events to " + name +
			" go to the declared route."})
	}
	if len(out) == 0 && reads > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(reads, "declared route", "reads", "read")})
	}
	return out, nil
}

// How many of a webhook's latest events the check of signatures reads
const lookedAt = 20

// Whether every webhook a service posts to proves its events: one that takes events with no signature; one whose latest events came signed
// with the body alone, which whoever saw them can send again; one whose sender still signs with the secret a rotation replaced, refused
// once the overlap ends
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The webhook " + hook.Name + " takes events no signature proves",
				Key: "unsigned:" + hook.Name, Fix: "Have it check signatures in /webhooks and give the service that posts to it its secret. Any " +
					"program of this computer can post to it meanwhile."})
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
			// The generic signature of the body alone and icebath's own carry no time; GitLab's token is the security audit's to tell of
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
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Events of the webhook " + hook.Name + " come signed with the body alone",
				Detail: strs.Count(weak, "event") + " of the latest signed with " + header, Key: "replayable:" + hook.Name,
				Fix: "Whoever saw such an event can send it again. Have its sender add " + hooksig.TimestampHeader + " and sign with " +
					hooksig.SignatureV2Header + ", as How to sign in /webhooks shows and icebath's shell hooks do, then pick Generic, with a " +
					"timestamp as its Signature."})
		}
		if previous > 0 && time.Now().Before(hook.PreviousUntil) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The sender of the webhook " + hook.Name + " still signs with its old secret",
				Detail: "It is refused from " + hook.PreviousUntil.Local().Format("Jan 2 15:04") + ".", Key: "old-secret:" + hook.Name,
				Fix: "Give the service the new secret shown when the webhook was rotated, or rotate it again in /webhooks for one to give."})
		}
	}
	if len(out) == 0 && checked > 0 {
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(checked, "webhook", "checks", "check") + " the signature " +
			"of every event"})
	}
	return out, nil
}

// Whether the webhooks of the profile can take events: the listener of this computer is on and listens, and their records read. Each webhook
// that runs a script or a scheduled job is checked to have it
func (c checks) listener(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	hooks, _, err := c.hooks.Hooks(cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The webhooks of the profile can't be read", Detail: doctor.Said(err), Key: "unread",
			Fix: "Fix or move away the file of the webhooks in the folder of the profile."}}, nil
	}
	active := 0
	var out []doctor.Finding
	for _, hook := range hooks {
		if hook.Disabled {
			continue
		}
		// A webhook whose events come another way, such as from Microsoft Graph, needs no listener: the doctor of that way checks it
		if hook.Kind == "" {
			active++
		}
		if hook.Script != "" {
			if _, err := c.host.Script(cfg, hook.Script, ""); err != nil {
				out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The script of the webhook " + hook.Name + " can't run",
					Detail: doctor.Said(err), Fix: strs.Full(err.Error()), Key: "script:" + hook.Name})
			}
		}
		if hook.CronJob != "" {
			if scheduler, err := c.host.Scheduler(); err == nil {
				if _, err := scheduler.Job(ctx, cfg, hook.CronJob); err != nil {
					out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The webhook " + hook.Name + " runs a scheduled job that is gone",
						Detail: hook.CronJob, Fix: "Choose another job for " + hook.Name + " in /webhooks.", Key: "job:" + hook.Name})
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
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "The profile has webhooks, but the listener of this computer is off",
			Fix: "Turn the listener on in /webhooks; no event reaches them until then.", Key: "off"})
	case !listener.GetListening():
		out = append(out, doctor.Finding{Status: doctor.Fail, Text: "The listener of the webhooks does not listen", Detail: listener.GetProblem(),
			Fix: "Check the address of the listener in /webhooks, and that no other program holds its port.", Key: "deaf"})
	case !listener.GetServed():
		out = append(out, doctor.Finding{Status: doctor.Warn, Text: "Nothing runs the events of the webhooks of this profile",
			Fix: "Start icebath server, or keep a terminal of icebath on this profile open.", Key: "unserved"})
	default:
		out = append(out, doctor.Finding{Status: doctor.Good, Text: strs.Agreeing(active, "webhook", "takes", "take") + " events",
			Detail: listener.GetAddress()})
	}
	return out, nil
}
