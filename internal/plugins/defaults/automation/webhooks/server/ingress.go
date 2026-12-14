package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	webhooksconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/pkg/hooksig"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Source identifies runs started by webhooks.
const Source = "webhook"

// hint is prepended to every webhook-triggered agent prompt.
const hint = "A webhook started this run with the event below. Your final answer is delivered automatically, so do not send it manually. If " +
	"the event requires no reply, answer with only " + runner.Silent + ", which sends nothing.\n\n"

// arrival stores a validated webhook event during dispatch.
type arrival struct {
	profile string
	cfg     *config.Config
	hook    *Hook
	header  http.Header
	body    []byte
	payload any
	event   string
	// Sender-provided delivery ID and journal entry ID.
	id, entry string
	// Rendered prompt text, coalesced count, and resolved delivery destinations.
	prompt, deliver string
	count           int
}

// answered stores the HTTP response and delivery journal outcome for an event.
type answered struct {
	code   int
	status string
	reason string
	run    string
}

// body formats the JSON response payload for an event.
func (a answered) body(id string) map[string]any {
	out := map[string]any{"status": a.status, "delivery_id": id}
	if a.reason != "" {
		out["reason"] = a.reason
	}
	return out
}

// receive authenticates, deduplicates, rate-limits, filters, and dispatches an incoming webhook event.
func (s *Service) receive(ctx context.Context, cfg *config.Config, name string, header http.Header, body []byte) (int, map[string]any) {
	id := deliveryID(header)
	journal := journalOf(cfg)
	// Persist the delivery outcome even if the sender disconnects.
	keeping := context.WithoutCancel(ctx)
	// Refusals made before the sender proved the secret are journaled only up to the rate limit each minute, so forged requests cannot
	// turn into a stream of journal writes.
	refuse := func(hook, event string, code int, reason string) (int, map[string]any) {
		if s.refused.allow(cfg.Profile()+"\x00"+hook, cfg.GetInt(webhooksconfig.RateLimit), time.Now()) {
			journal.add(keeping, Received{ID: id, Hook: hook, Event: event, At: time.Now(), Status: statusRefused, Reason: reason, Code: code})
		}
		return code, answered{status: statusRefused, reason: reason}.body(id)
	}
	unknown := func() (int, map[string]any) {
		return http.StatusNotFound, map[string]any{"status": statusRefused, "reason": "Webhook " + name + " was not found."}
	}
	hooks, err := s.routes(ctx, cfg)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]any{"status": statusFailed, "reason": "Failed to load webhooks. Retry the request."}
	}
	hook := hooks[normalName(name)]
	if hook == nil {
		return unknown()
	}
	event := eventType(header, nil)
	var proved hooksig.Verdict
	switch {
	case hook.Problem != "":
		// Reject invalid declared routes until their configuration is fixed.
		return refuse(hook.Name, event, http.StatusServiceUnavailable, "The route is declared in the settings and is invalid: "+hook.Problem)
	case hook.Disabled:
		return refuse(hook.Name, event, http.StatusForbidden, "Webhook is disabled.")
	case hook.Unsigned && !s.loopback():
		return refuse(hook.Name, event, http.StatusForbidden, "Unsigned events require a loopback-only listener.")
	case !hook.Unsigned:
		verdict, err := verify(cfg.Profile(), hook, header, body)
		if err != nil {
			// The sender gets the unknown-route answer, so a forged signature cannot tell which webhook names exist; the journal keeps
			// the reason for the person setting up the sender.
			refuse(hook.Name, event, http.StatusNotFound, strs.Full(err.Error())+" The sender was answered as if the webhook did not exist.")
			return unknown()
		}
		proved = verdict
	}
	payload, ok := parseBody(body)
	if !ok {
		return refuse(hook.Name, event, http.StatusBadRequest, "Request body must be JSON or form-encoded.")
	}
	// Delegate plugin-owned routes to their owner to handle or format the prompt.
	var taken runner.Taken
	if hook.Owner != "" {
		var code int
		var reply map[string]any
		var done bool
		if taken, code, reply, done = s.owned(keeping, cfg, hook, payload, journal, id); done {
			return code, reply
		}
		id = cmp.Or(taken.ID, id)
	}
	event = eventType(header, payload)
	entry, held, err := journal.admit(keeping, Received{ID: id, Hook: hook.Name, Event: event, At: time.Now(), Code: http.StatusAccepted,
		Scheme: proved.Scheme, Previous: proved.Previous}, cfg.GetInt(webhooksconfig.RateLimit))
	switch {
	case err != nil:
		return http.StatusServiceUnavailable, map[string]any{"status": statusFailed, "reason": "Failed to record the event. Retry the request."}
	case held == statusDuplicate:
		return http.StatusOK, answered{status: statusDuplicate, reason: "Duplicate event already processed."}.body(id)
	case held == statusRefused:
		return http.StatusTooManyRequests, answered{status: statusRefused, reason: "Webhook per-minute rate limit exceeded."}.body(id)
	}
	// Queue events on disk while the profile is paused.
	if s.paused(cfg.Profile()) {
		err := s.hold(cfg, hook, header, body, id, entry)
		if err == nil {
			journal.update(keeping, entry, func(r *Received) { r.Status, r.Reason, r.Code = statusHeld, heldReason, http.StatusAccepted })
			return http.StatusAccepted, answered{status: statusHeld, reason: heldReason}.body(id)
		}
		log.Warn().Str("webhook", hook.Name).Err(err).Msg("Failed to queue webhook event while paused; dispatching immediately")
	}
	var result answered
	if hook.Owner != "" {
		result = s.takeOwned(cfg, hook, taken, event, id, entry)
	} else {
		result = s.take(ctx, cfg, hook, header, body, payload, event, id, entry, 1)
	}
	journal.update(keeping, entry, func(r *Received) {
		r.Status, r.Reason, r.Code, r.Run = result.status, result.reason, result.code, result.run
	})
	return result.code, result.body(id)
}

// take evaluates filters, scripts, and delivery targets, then dispatches or queues the event.
func (s *Service) take(ctx context.Context, cfg *config.Config, hook *Hook, header http.Header, rawBody []byte, payload any,
	event, id, entry string, count int) answered {
	if len(hook.Events) > 0 && !containsFold(hook.Events, event) {
		return answered{code: http.StatusOK, status: statusIgnored, reason: "Webhook does not accept " + event + " events."}
	}
	if !passes(cfg, hook.Filters, payload, event, headerMap(header)) {
		return answered{code: http.StatusOK, status: statusIgnored, reason: "Event did not match webhook filters."}
	}
	if hook.Script != "" {
		kept, reshaped, why := s.script(ctx, cfg, hook, payload)
		if !kept {
			return answered{code: http.StatusOK, status: statusIgnored, reason: why}
		}
		if len(reshaped) > 0 {
			payload = reshaped
		}
	}
	deliver, err := s.addresses(cfg, hook, payload, event)
	if err != nil {
		return answered{code: http.StatusUnprocessableEntity, status: statusFailed, reason: strs.Full(err.Error())}
	}
	told := prompt(hook.Prompt, payload, event, hook.Name)
	if kind := s.of(hook); kind.Prompt != nil {
		told = kind.Prompt(hook, payload, event)
	}
	arrived := &arrival{profile: cfg.Profile(), cfg: cfg, hook: hook, header: header.Clone(), body: bytes.Clone(rawBody), payload: payload,
		event: event, id: id, entry: entry, prompt: told, deliver: deliver, count: max(count, 1)}
	switch {
	case hook.CronJob != "":
		return s.fire(ctx, arrived)
	case hook.DeliverOnly:
		return s.deliverOnly(ctx, arrived)
	case count <= 1 && hook.Coalesce != nil && s.groups.add(arrived):
		return answered{code: http.StatusAccepted, status: statusCoalesced, reason: "Waiting for more events in the same group."}
	}
	run, err := s.dispatch(arrived, coalescedPrompt(arrived.prompt, arrived.count))
	if err != nil {
		return answered{code: http.StatusServiceUnavailable, status: statusFailed, reason: strs.Full(err.Error())}
	}
	return answered{code: http.StatusAccepted, status: statusAccepted, run: run.ID}
}

func containsFold(list []string, word string) bool {
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item), word) {
			return true
		}
	}
	return false
}

// addresses resolves and validates delivery targets, substituting event placeholders for targets that allow dynamic addresses.
func (s *Service) addresses(cfg *config.Config, hook *Hook, payload any, event string) (string, error) {
	var out []string
	for _, address := range runner.Split(hook.Deliver) {
		kind, rest, _ := strings.Cut(address, ":")
		if strings.Contains(rest, "{") {
			rest = strings.TrimSpace(fill(rest, payload, event, ""))
			if rest == "" || unfilled(rest) || strings.ContainsAny(rest, ", \t\r\n") {
				return "", fmt.Errorf("Event payload missing fields for %s destination %s.", kind, address)
			}
			address = kind + ":" + rest
		}
		if err := s.host.Check(cfg, address); err != nil {
			return "", err
		}
		out = append(out, address)
	}
	return strings.Join(out, ","), nil
}

// script runs the webhook's preprocessing script and returns whether to continue and the updated payload.
func (s *Service) script(ctx context.Context, cfg *config.Config, hook *Hook, payload any) (bool, map[string]any, string) {
	argv, err := s.host.Script(cfg, hook.Script, "")
	if err != nil {
		return false, nil, strs.Full(err.Error())
	}
	input, _ := json.Marshal(payload)
	ran, err := s.host.Exec(ctx, cfg, runner.Process{Argv: argv, Name: "Script " + hook.Script, Dir: runner.Scripts(cfg), Input: input,
		Limit: cfg.GetDuration(webhooksconfig.Script), Env: map[string]string{"ICEBATH_WEBHOOK": hook.Name}, Purpose: "webhook script"})
	switch {
	case err != nil && ran.Code > 0:
		return false, nil, fmt.Sprintf("Script dropped the event with exit code %d.", ran.Code)
	case err != nil:
		return false, nil, strs.Full(err.Error())
	case ran.Out == "" || runner.IsSilent(ran.Out):
		return false, nil, "Script dropped the event."
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(ran.Out)))
	decoder.UseNumber()
	var reshaped any
	if decoder.Decode(&reshaped) != nil {
		merged := map[string]any{}
		if object, ok := payload.(map[string]any); ok {
			for key, value := range object {
				merged[key] = value
			}
		}
		merged["script_output"] = ran.Out
		return true, merged, ""
	}
	object, ok := reshaped.(map[string]any)
	if !ok {
		return false, nil, "Script output must be a JSON object; event dropped."
	}
	return true, object, ""
}

// fire triggers the configured scheduled job with the webhook event payload.
func (s *Service) fire(ctx context.Context, event *arrival) answered {
	scheduler, err := s.host.Scheduler()
	if err == nil {
		text := fmt.Sprintf("Webhook %s triggered this run with a %s event.\n\n%s", event.hook.Name, event.event, event.prompt)
		err = scheduler.Event(ctx, event.cfg, event.hook.CronJob, text)
	}
	if err != nil {
		return answered{code: http.StatusConflict, status: statusFailed, reason: strs.Full(err.Error())}
	}
	return answered{code: http.StatusAccepted, status: statusAccepted, reason: "Triggered scheduled job."}
}

// deliverOnly sends the rendered message directly to delivery targets without running an agent.
func (s *Service) deliverOnly(ctx context.Context, event *arrival) answered {
	request := s.request(event, event.prompt)
	request.Prepare = func(context.Context, *runner.Run) (string, *runner.Reply, error) {
		return "", &runner.Reply{Text: event.prompt}, nil
	}
	run, err := s.host.Run(ctx, request)
	if err != nil {
		return answered{code: http.StatusBadGateway, status: statusFailed, reason: strs.Full(err.Error())}
	}
	record := s.host.Record(run)
	var failed []string
	for _, sent := range record.Sent {
		if !sent.Delivered {
			failed = append(failed, runner.Problem(sent.Address, sent.Err))
		}
	}
	if len(failed) > 0 || len(record.Sent) == 0 {
		why := strings.Join(failed, " ")
		if why == "" {
			why = "No delivery destination configured."
		}
		return answered{code: http.StatusBadGateway, status: statusFailed, reason: why, run: run.ID}
	}
	return answered{code: http.StatusOK, status: statusDelivered, run: run.ID}
}

// request builds the runner.Request for an event run.
func (s *Service) request(event *arrival, text string) runner.Request {
	hook := event.hook
	deliver := runner.Local
	if event.deliver != "" {
		deliver = event.deliver
	}
	request := runner.Request{Profile: event.profile, Source: Source, Origin: hook.Name, Title: "Webhook " + hook.Name, Text: hint + text,
		Display: "Webhook " + hook.Name + " received a " + event.event + " event.", Skills: hook.Skills, Unattended: true, Deliver: deliver,
		Failure: deliver, Settings: filesconfig.JobSettings(hook.Writable), Principal: authority.PrincipalWebhook.With(hook.Name)}
	if hook.Toolsets != nil {
		request.Toolsets, request.Restricted = *hook.Toolsets, true
	}
	// A route opted into mirroring adds each delivered message to the receiving chat's conversation; otherwise each target's own
	// settings decide.
	if hook.Mirror {
		mirror := true
		request.Mirror = &mirror
	}
	return request
}

// dispatch starts an agent run for the event.
func (s *Service) dispatch(event *arrival, text string) (*runner.Run, error) {
	return s.host.Dispatch(s.host.Context(), s.request(event, text), nil)
}

// settled dispatches the latest event in a coalesced group (or parks it on disk if paused) and updates journal entries.
func (s *Service) settled(event *arrival, count int, superseded []string) {
	ctx := context.Background()
	journal := journalOf(event.cfg)
	if hooks, err := s.routes(ctx, event.cfg); err == nil {
		current := hooks[normalName(event.hook.Name)]
		if current == nil || current.Disabled {
			why := "Webhook was removed before coalesced events ran."
			status := statusFailed
			if current != nil && current.Disabled {
				why, status = "Webhook was disabled before coalesced events ran.", statusRefused
			}
			for _, entry := range append(superseded, event.entry) {
				journal.update(ctx, entry, func(r *Received) { r.Status, r.Reason = status, why })
			}
			return
		}
	}
	if s.paused(event.profile) {
		if err := s.holdCount(event.cfg, event.hook, event.header, event.body, event.id, event.entry, count); err == nil {
			for _, entry := range superseded {
				journal.update(ctx, entry, func(r *Received) {
					r.Status, r.Reason = statusIgnored, "Superseded by a newer event in the same group."
				})
			}
			journal.update(ctx, event.entry, func(r *Received) {
				r.Status, r.Reason, r.Code = statusHeld, heldReason, http.StatusAccepted
			})
			return
		}
	}
	run, err := s.dispatch(event, coalescedPrompt(event.prompt, count))
	for _, entry := range superseded {
		journal.update(ctx, entry, func(r *Received) {
			r.Status, r.Reason = statusIgnored, "Superseded by a newer event in the same group."
			if err != nil {
				r.Status, r.Reason = statusFailed, "Failed to dispatch coalesced event group."
			}
		})
	}
	journal.update(ctx, event.entry, func(r *Received) {
		if err != nil {
			r.Status, r.Reason = statusFailed, strs.Full(err.Error())
			return
		}
		r.Status, r.Reason, r.Run = statusAccepted, "Dispatched for "+strs.Count(count, "event")+" in group.", run.ID
	})
}

// dropHook cancels pending coalesced groups for one webhook in profile and marks their entries as failed.
func (s *Service) dropHook(profile, hook, why string) {
	s.groups.dropHook(profile, hook, func(event *arrival, superseded []string) {
		journal := journalOf(event.cfg)
		for _, entry := range append(superseded, event.entry) {
			journal.update(context.Background(), entry, func(r *Received) {
				r.Status, r.Reason = statusFailed, why
			})
		}
	})
}

// drop cancels pending coalesced groups for profile (or all profiles if empty) and marks their entries as failed.
func (s *Service) drop(profile, why string) {
	s.groups.stop(profile, func(event *arrival, superseded []string) {
		journal := journalOf(event.cfg)
		for _, entry := range append(superseded, event.entry) {
			journal.update(context.Background(), entry, func(r *Received) {
				r.Status, r.Reason = statusFailed, why
			})
		}
	})
}
