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

// Source of the runs webhooks start
const Source = "webhook"

// What the agent of every run of a webhook is told first: what started it, that its answer is delivered for it, and what to answer when
// the event needs nothing said
const hint = "A webhook started this run with the event below. Your final answer is delivered for you, so write it as the answer and do " +
	"not send it yourself. When the event needs nothing said, answer with " + runner.Silent + " alone, which delivers nothing.\n\n"

// One event on its way through a webhook
type arrival struct {
	profile string
	cfg     *config.Config
	hook    *Hook
	payload any
	event   string
	// Id the sender gave it, and the entry of the list of events it is kept under
	id, entry string
	// Its template filled in, and the places its result goes with what the event fills in of them
	prompt, deliver string
}

// What came of an event, which the sender is answered and the list of events keeps
type answered struct {
	code   int
	status string
	reason string
	run    string
}

// Answer of an event to its sender, as JSON
func (a answered) body(id string) map[string]any {
	out := map[string]any{"status": a.status, "delivery_id": id}
	if a.reason != "" {
		out["reason"] = a.reason
	}
	return out
}

// Takes one event posted to a webhook of the profile this icebath runs the events of: checks it is the webhook's and signed, keeps it in
// the list of events, filters it, fills in the prompt, then runs it, delivers it, groups it or fires the scheduled job, as the webhook says
func (s *Service) receive(ctx context.Context, cfg *config.Config, name string, header http.Header, body []byte) (int, map[string]any) {
	id := deliveryID(header)
	journal := journalOf(cfg)
	// What became of the event is kept though its sender went
	keeping := context.WithoutCancel(ctx)
	refuse := func(hook, event string, code int, reason string) (int, map[string]any) {
		journal.add(keeping, Received{ID: id, Hook: hook, Event: event, At: time.Now(), Status: statusRefused, Reason: reason, Code: code})
		return code, answered{status: statusRefused, reason: reason}.body(id)
	}
	hooks, err := s.routes(ctx, cfg)
	if err != nil {
		return http.StatusServiceUnavailable, map[string]any{"status": statusFailed, "reason": "The webhooks could not be read. Send it again."}
	}
	hook := hooks[normalName(name)]
	if hook == nil {
		return http.StatusNotFound, map[string]any{"status": statusRefused, "reason": "There is no webhook " + name + "."}
	}
	event := eventType(header, nil)
	var proved hooksig.Verdict
	switch {
	case hook.Problem != "":
		// A route the settings declare that does not read takes nothing until the settings are put right, which its sender may wait for
		return refuse(hook.Name, event, http.StatusServiceUnavailable, "The route is declared in the settings and is invalid: "+hook.Problem)
	case hook.Disabled:
		return refuse(hook.Name, event, http.StatusForbidden, "The webhook is off.")
	case hook.Unsigned && !s.loopback():
		return refuse(hook.Name, event, http.StatusForbidden, "Unsigned events are only accepted while the listener only accepts local events.")
	case !hook.Unsigned:
		verdict, err := verify(cfg.Profile(), hook, header, body)
		if err != nil {
			return refuse(hook.Name, event, http.StatusUnauthorized, strs.Full(err.Error()))
		}
		proved = verdict
	}
	payload, ok := parseBody(body)
	if !ok {
		return refuse(hook.Name, event, http.StatusBadRequest, "The event was neither JSON nor a form.")
	}
	// What comes to a webhook a feature keeps is that feature's to answer, or to make the text of the run of, under the id it gives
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
		return http.StatusServiceUnavailable, map[string]any{"status": statusFailed, "reason": "The event could not be kept. Send it again."}
	case held == statusDuplicate:
		return http.StatusOK, answered{status: statusDuplicate, reason: "The same event came before, so it ran once."}.body(id)
	case held == statusRefused:
		return http.StatusTooManyRequests, answered{status: statusRefused, reason: "The webhook took its most events for this minute."}.body(id)
	}
	// While a stop of icebath holds the profile the event is kept as it came, and runs once the stop is lifted
	if s.paused(cfg.Profile()) {
		err := s.hold(cfg, hook, header, body, id, entry)
		if err == nil {
			journal.update(keeping, entry, func(r *Received) { r.Status, r.Reason, r.Code = statusHeld, heldReason, http.StatusAccepted })
			return http.StatusAccepted, answered{status: statusHeld, reason: heldReason}.body(id)
		}
		log.Warn().Str("webhook", hook.Name).Err(err).Msg("An event that came while icebath is paused could not be kept, so its run waits for its turn")
	}
	var result answered
	if hook.Owner != "" {
		result = s.takeOwned(cfg, hook, taken, event, id, entry)
	} else {
		result = s.take(ctx, cfg, hook, header, payload, event, id, entry)
	}
	journal.update(keeping, entry, func(r *Received) {
		r.Status, r.Reason, r.Code, r.Run = result.status, result.reason, result.code, result.run
	})
	return result.code, result.body(id)
}

// What the webhook does with an event it took
func (s *Service) take(ctx context.Context, cfg *config.Config, hook *Hook, header http.Header, payload any, event, id, entry string) answered {
	if len(hook.Events) > 0 && !containsFold(hook.Events, event) {
		return answered{code: http.StatusOK, status: statusIgnored, reason: "The webhook does not take " + event + " events."}
	}
	if !passes(cfg, hook.Filters, payload, event, headerMap(header)) {
		return answered{code: http.StatusOK, status: statusIgnored, reason: "The event did not pass the webhook's filters."}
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
	arrived := &arrival{profile: cfg.Profile(), cfg: cfg, hook: hook, payload: payload, event: event, id: id, entry: entry,
		prompt: told, deliver: deliver}
	switch {
	case hook.CronJob != "":
		return s.fire(ctx, arrived)
	case hook.DeliverOnly:
		return s.deliverOnly(ctx, arrived)
	case hook.Coalesce != nil && s.groups.add(arrived):
		return answered{code: http.StatusAccepted, status: statusCoalesced, reason: "Waiting for more events in the same group."}
	}
	run, err := s.dispatch(arrived, arrived.prompt)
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

// The places the result of the event goes: those of the webhook, the rest of a place whose target takes it from the event filled in from
// it. The kind of every place is the webhook's own, and what the event fills in is checked as a place of the profile like any other
func (s *Service) addresses(cfg *config.Config, hook *Hook, payload any, event string) (string, error) {
	var out []string
	for _, address := range runner.Split(hook.Deliver) {
		kind, rest, _ := strings.Cut(address, ":")
		if strings.Contains(rest, "{") {
			rest = strings.TrimSpace(fill(rest, payload, event, ""))
			if rest == "" || unfilled(rest) || strings.ContainsAny(rest, ", \t\r\n") {
				return "", fmt.Errorf("The event does not fill in the %s destination %s for the webhook.", kind, address)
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

// Runs the webhook's script on the event: whether the event goes on, what the script reshaped it to, and why it stopped when it did
func (s *Service) script(ctx context.Context, cfg *config.Config, hook *Hook, payload any) (bool, map[string]any, string) {
	argv, err := s.host.Script(cfg, hook.Script, "")
	if err != nil {
		return false, nil, strs.Full(err.Error())
	}
	input, _ := json.Marshal(payload)
	ran, err := s.host.Exec(ctx, cfg, runner.Process{Argv: argv, Name: "The script " + hook.Script, Dir: runner.Scripts(cfg), Input: input,
		Limit: cfg.GetDuration(webhooksconfig.Script), Env: map[string]string{"ICEBATH_WEBHOOK": hook.Name}, Purpose: "webhook script"})
	switch {
	case err != nil && ran.Code > 0:
		return false, nil, fmt.Sprintf("The script dropped the event, exiting with code %d.", ran.Code)
	case err != nil:
		return false, nil, strs.Full(err.Error())
	case ran.Out == "" || runner.IsSilent(ran.Out):
		return false, nil, "The script dropped the event."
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
		return false, nil, "The script wrote JSON that is not an object, so the event was dropped."
	}
	return true, object, ""
}

// Runs the scheduled job the webhook names, the event told to that run alone
func (s *Service) fire(ctx context.Context, event *arrival) answered {
	scheduler, err := s.host.Scheduler()
	if err == nil {
		text := fmt.Sprintf("The webhook %s started this run with a %s event, not the schedule.\n\n%s", event.hook.Name, event.event, event.prompt)
		err = scheduler.Event(ctx, event.cfg, event.hook.CronJob, text)
	}
	if err != nil {
		return answered{code: http.StatusConflict, status: statusFailed, reason: strs.Full(err.Error())}
	}
	return answered{code: http.StatusAccepted, status: statusAccepted, reason: "Ran the scheduled job."}
}

// Delivers the filled in template where the webhook says, with no agent, through a run so a place that failed is tried again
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
			why = "There was nowhere to deliver to."
		}
		return answered{code: http.StatusBadGateway, status: statusFailed, reason: why, run: run.ID}
	}
	return answered{code: http.StatusOK, status: statusDelivered, run: run.ID}
}

// The run of an event: on the profile, in a session of its own, its result delivered where the webhook says and the transcript showing
// what came in place of the text the agent is sent
func (s *Service) request(event *arrival, text string) runner.Request {
	hook := event.hook
	deliver := runner.Local
	if event.deliver != "" {
		deliver = event.deliver
	}
	request := runner.Request{Profile: event.profile, Source: Source, Origin: hook.Name, Title: "Webhook " + hook.Name, Text: hint + text,
		Display: "The webhook " + hook.Name + " took a " + event.event + " event.", Skills: hook.Skills, Unattended: true, Deliver: deliver,
		Failure: deliver, Settings: filesconfig.JobSettings(hook.Writable), Principal: authority.PrincipalWebhook.With(hook.Name)}
	if hook.Toolsets != nil {
		request.Toolsets, request.Restricted = *hook.Toolsets, true
	}
	return request
}

// Starts the agent's run of the event
func (s *Service) dispatch(event *arrival, text string) (*runner.Run, error) {
	return s.host.Dispatch(s.host.Context(), s.request(event, text), nil)
}

// Runs the newest event of a group gone quiet, saying how many it stands for
func (s *Service) settled(event *arrival, count int, superseded []string) {
	ctx := context.Background()
	journal := journalOf(event.cfg)
	run, err := s.dispatch(event, coalescedPrompt(event.prompt, count))
	for _, entry := range superseded {
		journal.update(ctx, entry, func(r *Received) {
			r.Status, r.Reason = statusIgnored, "A newer event in the same group replaced it."
			if err != nil {
				r.Status, r.Reason = statusFailed, "The group of events it was in could not run."
			}
		})
	}
	journal.update(ctx, event.entry, func(r *Received) {
		if err != nil {
			r.Status, r.Reason = statusFailed, strs.Full(err.Error())
			return
		}
		r.Status, r.Reason, r.Run = statusAccepted, "Ran for "+strs.Count(count, "event")+" of the same thing.", run.ID
	})
}

// Lets go of the events waiting in groups of the profile, every profile's when empty, each kept as failed so its sender may send it again,
// the events the newest replaced with it: as icebath stops, or before the profile's folder moves or goes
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
