package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	webhooksconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/webhooks/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/hooksig"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	journal := s.journal(cfg)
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
			// The sender gets the unknown-route answer, so a forged signature cannot tell which webhook names exist. The journal keeps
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
		if errors.Is(err, errHeldFull) {
			result := answered{code: http.StatusServiceUnavailable, status: statusRefused, reason: errHeldFull.Error()}
			journal.update(keeping, entry, func(r *Received) { r.Status, r.Reason, r.Code = result.status, result.reason, result.code })
			return result.code, result.body(id)
		}
		log.Warn().Str("webhook", hook.Name).Err(err).Msg("Failed to queue webhook event while paused")
		result := answered{code: http.StatusServiceUnavailable, status: statusFailed, reason: "Failed to queue the paused event. Retry the request."}
		journal.update(keeping, entry, func(r *Received) { r.Status, r.Reason, r.Code = result.status, result.reason, result.code })
		return result.code, result.body(id)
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

// take evaluates the route against the event, then acts on the event or adds it to its coalesced group.
func (s *Service) take(ctx context.Context, cfg *config.Config, hook *Hook, header http.Header, rawBody []byte, payload any,
	event, id, entry string, count int) answered {
	arrived, dropped, ok := s.prepare(ctx, cfg, hook, header, rawBody, payload, event, id, entry, count, nil)
	if !ok {
		return dropped
	}
	if count <= 1 && hook.CronJob == "" && !hook.DeliverOnly && hook.Coalesce != nil && s.groups.add(arrived) {
		return answered{code: http.StatusAccepted, status: statusCoalesced, reason: "Waiting for more events in the same group."}
	}
	return s.act(ctx, arrived)
}

// prepare evaluates a route against one event (accepted types, filters, script, delivery targets, and prompt) and returns the
// arrival to execute or the drop response. If earlier is non-nil and uses the same script, its transformed payload is reused so
// a single event never runs the same script twice.
func (s *Service) prepare(ctx context.Context, cfg *config.Config, hook *Hook, header http.Header, rawBody []byte, payload any,
	event, id, entry string, count int, earlier *arrival) (*arrival, answered, bool) {
	if len(hook.Events) > 0 && !containsFold(hook.Events, event) {
		return nil, answered{code: http.StatusOK, status: statusIgnored, reason: "Webhook does not accept " + event + " events."}, false
	}
	if !passes(cfg, hook.Filters, payload, event, headerMap(header)) {
		return nil, answered{code: http.StatusOK, status: statusIgnored, reason: "Event did not match webhook filters."}, false
	}
	switch {
	case hook.Script == "":
	case earlier != nil && earlier.hook.Script == hook.Script:
		payload = earlier.payload
	default:
		kept, reshaped, why := s.script(ctx, cfg, hook, payload)
		if !kept {
			return nil, answered{code: http.StatusOK, status: statusIgnored, reason: why}, false
		}
		if len(reshaped) > 0 {
			payload = reshaped
		}
	}
	deliver, err := s.addresses(cfg, hook, payload, event)
	if err != nil {
		return nil, answered{code: http.StatusUnprocessableEntity, status: statusFailed, reason: strs.Full(err.Error())}, false
	}
	told := prompt(hook.Prompt, payload, event, hook.Name)
	if kind := s.of(hook); kind.Prompt != nil {
		told = kind.Prompt(hook, payload, event)
	}
	return &arrival{profile: cfg.Profile(), cfg: cfg, hook: hook, header: header.Clone(), body: bytes.Clone(rawBody), payload: payload,
		event: event, id: id, entry: entry, prompt: told, deliver: deliver, count: max(count, 1)}, answered{}, true
}

// act carries out a prepared event the way its route asks: it triggers the route's scheduled job, delivers the rendered message without
// an agent, or starts an agent run.
func (s *Service) act(ctx context.Context, event *arrival) answered {
	switch {
	case event.hook.CronJob != "":
		return s.fire(ctx, event)
	case event.hook.DeliverOnly:
		return s.deliverOnly(ctx, event)
	}
	run, err := s.dispatch(event, coalescedPrompt(event.prompt, event.count))
	if err != nil {
		return answered{code: http.StatusServiceUnavailable, status: statusFailed, reason: strs.Full(err.Error())}
	}
	return answered{code: http.StatusAccepted, status: statusAccepted, run: run.ID}
}

// sameRoute reports whether two loads for a route name refer to the same route instance, rejecting routes recreated, replaced
// by settings, or taken over by a plugin.
func sameRoute(a, b *Hook) bool {
	return a.Declared == b.Declared && a.Owner == b.Owner && a.Created.Equal(b.Created)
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
		return false, nil, "Script output must be a JSON object, so the event was dropped."
	}
	return true, object, ""
}

// fire triggers the configured scheduled job with the webhook event payload.
func (s *Service) fire(ctx context.Context, event *arrival) answered {
	scheduler, err := s.host.Scheduler()
	if err == nil {
		text := fmt.Sprintf("Webhook %s triggered this run with a %s event.\n\n%s", event.hook.Name, event.event, event.prompt)
		err = scheduler.Event(ctx, event.cfg, event.hook.CronJob, text, eventKey(event.hook.Name, event.entry))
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

// routeSender prefixes the author ID for webhook-triggered runs before the route name.
const routeSender = "webhook:"

// eventKey builds the deduplication key stored in the run ledger (runner.Request.Events) from the route and journal entry.
// Disk replay uses this key to avoid launching duplicate runs after a crash. Notices without a journal entry return "".
func eventKey(hook, entry string) string {
	if entry == "" {
		return ""
	}
	return routeSender + hook + "/" + entry
}

// request builds the runner.Request for an event run.
func (s *Service) request(event *arrival, text string) runner.Request {
	hook := event.hook
	deliver := runner.Local
	if event.deliver != "" {
		deliver = event.deliver
	}
	// Attributes webhook runs to the route rather than the local user so scheduled tasks and commands receive minimal permissions.
	// Leaves Bot false because webhooks do not reply back, allowing each event to start a fresh bot exchange like a user message.
	sender := tools.Author{ID: routeSender + hook.Name, Name: "Webhook " + hook.Name}
	request := runner.Request{Profile: event.profile, Source: Source, Origin: hook.Name, Title: "Webhook " + hook.Name, Text: hint + text,
		Display: "Webhook " + hook.Name + " received a " + event.event + " event.", Author: sender, Skills: hook.Skills, Unattended: true,
		Deliver: deliver, Failure: deliver, Settings: toolsconfig.JobSettings(hook.Writable),
		Principal: authority.PrincipalWebhook.With(hook.Name)}
	if key := eventKey(hook.Name, event.entry); key != "" {
		request.Events = []string{key}
	}
	if hook.Toolsets != nil {
		request.Toolsets, request.Restricted = *hook.Toolsets, true
	}
	// A route opted into mirroring adds each delivered message to the receiving chat's conversation. Otherwise each target's own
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

// retryGroup re-queues a coalesced group with exponential backoff up to coalesce_max_wait.
func (s *Service) retryGroup(group *pending) bool {
	if s.groups == nil {
		return false
	}
	after, ok := retryWait(group, time.Now())
	if !ok {
		return false
	}
	return s.groups.retry(group, after)
}

// settled evaluates a coalesced group directly without retry tracking.
func (s *Service) settled(event *arrival, count int, superseded []string) {
	s.settle(&pending{event: event, count: count, superseded: superseded})
}

// settle evaluates the newest event in a coalesced group against the current route definition (or queues it if paused) and
// updates every journal entry in the group. Re-evaluating from the stored request ensures route changes made while coalescing apply.
func (s *Service) settle(group *pending) {
	event, count, superseded := group.event, group.count, group.superseded
	// The journal keeps the outcome even when icebath is shutting down.
	keeping := context.Background()
	journal := s.journal(event.cfg)
	fail := func(code int, status, why string) {
		for _, entry := range append(slices.Clip(superseded), event.entry) {
			journal.update(keeping, entry, func(r *Received) { r.Code, r.Status, r.Reason = code, status, why })
		}
	}
	hooks, err := s.routes(keeping, event.cfg)
	if err != nil {
		if !s.retryGroup(group) {
			fail(http.StatusServiceUnavailable, statusFailed, "Failed to load webhooks before coalesced events ran.")
		}
		return
	}
	current := hooks[normalName(event.hook.Name)]
	switch {
	case current == nil:
		fail(http.StatusNotFound, statusFailed, "Webhook was removed before coalesced events ran.")
		return
	case !sameRoute(current, event.hook):
		fail(http.StatusNotFound, statusFailed, "Webhook was replaced by another route with the same name before coalesced events ran.")
		return
	case current.Disabled:
		fail(http.StatusForbidden, statusRefused, "Webhook was disabled before coalesced events ran.")
		return
	case current.Problem != "":
		fail(http.StatusServiceUnavailable, statusFailed, "Webhook configuration is invalid: "+current.Problem)
		return
	}
	older := func(status, why string) {
		for _, entry := range superseded {
			journal.update(keeping, entry, func(r *Received) { r.Status, r.Reason = status, why })
		}
	}
	const outdated = "Superseded by a newer event in the same group."
	if s.paused(event.profile) {
		if err := s.holdCount(event.cfg, current, event.header, event.body, event.id, event.entry, count); err != nil {
			if errors.Is(err, errHeldFull) {
				if !s.retryGroup(group) {
					fail(http.StatusServiceUnavailable, statusRefused, errHeldFull.Error())
				}
				return
			}
			log.Warn().Str("webhook", current.Name).Err(err).Msg("Failed to queue coalesced webhook events while paused")
			if !s.retryGroup(group) {
				fail(http.StatusServiceUnavailable, statusFailed, "Failed to queue coalesced events while paused.")
			}
			return
		}
		older(statusIgnored, outdated)
		journal.update(keeping, event.entry, func(r *Received) {
			r.Status, r.Reason, r.Code = statusHeld, heldReason, http.StatusAccepted
		})
		return
	}
	payload, ok := parseBody(event.body)
	if !ok {
		fail(http.StatusBadRequest, statusFailed, "Request body must be JSON or form-encoded.")
		return
	}
	// The script, the scheduled job, and a delivery made without an agent stop when icebath shuts down.
	ctx := s.host.Context()
	arrived, result, ok := s.prepare(ctx, event.cfg, current, event.header, event.body, payload, event.event, event.id, event.entry, count,
		event)
	if !ok {
		// The route as it is drops the newest event, and the newest event speaks for the group.
		older(statusIgnored, outdated)
		journal.update(keeping, event.entry, func(r *Received) { r.Status, r.Reason, r.Code = result.status, result.reason, result.code })
		return
	}
	result = s.act(ctx, arrived)
	if result.status == statusFailed {
		older(statusFailed, "Failed to dispatch coalesced event group.")
	} else {
		older(statusIgnored, outdated)
		did := "Dispatched"
		switch {
		case current.CronJob != "":
			did = "Triggered scheduled job"
		case current.DeliverOnly:
			did = "Delivered"
		}
		result.reason = did + " for " + strs.Count(count, "event") + " in group."
	}
	journal.update(keeping, event.entry, func(r *Received) {
		r.Status, r.Reason, r.Code, r.Run = result.status, result.reason, result.code, result.run
	})
}

// dropHook cancels pending coalesced groups for one webhook in profile and marks their entries as failed.
func (s *Service) dropHook(profile, hook, why string) {
	s.groups.dropHook(profile, hook, func(event *arrival, superseded []string) {
		journal := s.journal(event.cfg)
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
		journal := s.journal(event.cfg)
		for _, entry := range append(superseded, event.entry) {
			journal.update(context.Background(), entry, func(r *Received) {
				r.Status, r.Reason = statusFailed, why
			})
		}
	})
}
