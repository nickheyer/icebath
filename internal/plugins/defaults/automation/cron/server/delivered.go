package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/incidents"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// refusalShown caps the refusal text quoted in a delivery failure notice.
const refusalShown = 180

// settleResult reacts to the settled deliveries of a job run's result. A result that reached every target resolves the job's undelivered
// incidents. One that a target refused opens or refreshes the incident of the job's delivery lane, so it is listed with the job's
// incidents, and sends one notice to a lane that is not a refused destination, throttled by that incident like failure alerts: a target
// that refuses every run costs one notice per repeat interval, and an acknowledged incident stays quiet. A notice is never sent about a
// notice.
func (s *Scheduler) settleResult(cfg *config.Config, ran *runner.Run, job *Job, result outcome, sent []runner.Sending) {
	// A job its own run removed (RemoveFrom) has no record left to carry a delivery incident.
	if jobs, err := storeOf(cfg).Load(); err == nil && !slices.ContainsFunc(jobs, func(j *Job) bool { return j.ID == job.ID }) {
		return
	}
	var refused []runner.Sending
	uncertain, dropped := true, false
	for _, sending := range sent {
		switch {
		case sending.Dropped:
			// A delivery someone dropped, such as by stopping the run, was refused by nobody and is no target's incident.
			dropped = true
		case !sending.Delivered:
			refused = append(refused, sending)
			uncertain = uncertain && sending.Unknown
		}
	}
	if len(refused) == 0 {
		if len(sent) > 0 && !dropped {
			s.deliveredResult(cfg, job)
		}
		return
	}
	lane := strings.Join(runner.Split(job.Deliver), ",")
	reason := strs.Head(strings.Join(strings.Fields(redact.Egress(cfg.Profile(), runner.Problems(refused), true, true)), " "), refusalShown)
	notice := s.noticeLane(cfg, job, refused)
	incident, due := s.refusedResult(cfg, job, lane, reason)
	if incident == nil || !due || notice == "" {
		log.Info().Str("profile", cfg.Profile()).Str("job", job.ID).Str("lane", lane).
			Msg("Job result was not delivered, and no notice was sent because no other destination exists or its incident was already reported")
		return
	}
	// The incident counts as reported once its notice is queued, so two refusals queued behind each other cannot both notify.
	s.alerted(cfg, job, incident.ID)
	what := "delivering its result failed"
	if uncertain {
		what = "its result may not have arrived"
	}
	text := fmt.Sprintf("%s ran, but %s: %s The result is saved with the job's outputs. Read it with /cron outputs %s, or run /cron edit "+
		"%s deliver=... to change where its results go. Incident %s: run /cron ack %s to stop these notices.", job.Title(), what,
		strs.Full(reason), job.ID, job.ID, incident.ID, incident.ID)
	delivery := runner.Delivery{Title: redact.Egress(cfg.Profile(), job.Title(), false, false), Text: text, Source: Source, Origin: job.ID,
		Session: result.session, Masked: true}
	s.host.Deliver(ran, cfg, notice, delivery, nil)
}

// noticeLane returns where a delivery failure notice for job goes: the job's failure targets when set, otherwise the home destination
// of each target kind that refused. A destination that refused, under any address that reaches it, is never part of the lane, and an
// address that is not valid now is left out. It is empty when no destination remains.
func (s *Scheduler) noticeLane(cfg *config.Config, job *Job, refused []runner.Sending) string {
	refusedAt := map[string]bool{}
	for _, sending := range refused {
		refusedAt[s.host.Reaches(cfg, sending.Address)] = true
	}
	var parts []string
	if failure := strings.TrimSpace(job.FailureDeliver); failure != "" {
		parts = s.host.Expand(cfg, failure)
	} else {
		for _, sending := range refused {
			kind, _, _ := strings.Cut(sending.Address, ":")
			parts = append(parts, strings.ToLower(kind))
		}
	}
	var out []string
	for _, part := range parts {
		switch {
		case part == runner.Local, part == runner.FromOrigin, slices.Contains(out, part):
		case refusedAt[s.host.Reaches(cfg, part)]:
		case s.host.Check(cfg, part) != nil:
		default:
			out = append(out, part)
		}
	}
	return strings.Join(out, ",")
}

// refusedResult records that the job's result did not reach lane and reports whether a notice is due under the repeat interval.
func (s *Scheduler) refusedResult(cfg *config.Config, job *Job, lane, reason string) (*incidents.Incident, bool) {
	now := time.Now()
	gap := cfg.GetDuration(cronconfig.RepeatAlert)
	mask := func(text string) string { return scrubbed(cfg, text, redact.Mode{Force: true}) }
	var held *incidents.Incident
	opened, due := false, false
	err := s.changeIncidents(context.Background(), cfg, job.ID, func(book *incidents.Book) error {
		i, fresh := book.Refused(job.ID, lane, reason, now, mask)
		opened, due = fresh, i.Due(now, gap)
		copied := *i
		held = &copied
		return nil
	})
	if err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to save the job's undelivered result incident")
		return nil, false
	}
	if opened {
		s.tellIncident(cfg, job, held)
	}
	return held, due
}

// deliveredResult resolves the job's undelivered incidents after its result reached every target.
func (s *Scheduler) deliveredResult(cfg *config.Config, job *Job) {
	var resolved []incidents.Incident
	err := s.changeIncidents(context.Background(), cfg, job.ID, func(book *incidents.Book) error {
		for _, i := range book.Delivered(job.ID, time.Now()) {
			resolved = append(resolved, *i)
		}
		return nil
	})
	if err != nil {
		log.Warn().Str("job", job.ID).Err(err).Msg("Failed to resolve the job's undelivered result incidents")
		return
	}
	for i := range resolved {
		s.tellIncident(cfg, job, &resolved[i])
	}
}

// unseen returns the caveat for a job that reads its own last answer when that answer's delivery did not reach anyone, so the next run
// does not treat it as already reported. It is empty when the last result with a message was delivered, or the ledger cannot be read.
func (s *Scheduler) unseen(cfg *config.Config, job *Job) string {
	if !slices.ContainsFunc(job.ContextFrom, func(ref string) bool { return isSelf(job, ref) }) {
		return ""
	}
	outcome, err := s.host.LastOutcome(cfg, Source, job.ID)
	if err != nil {
		log.Debug().Str("job", job.ID).Err(err).Msg("Run ledger is unreadable, so the last answer carries no delivery caveat")
		return ""
	}
	reason := ""
	if why := strings.Join(strings.Fields(job.LastDeliveryError), " "); why != "" {
		reason = " (" + strings.TrimSuffix(strs.Head(why, 160), ".") + ")"
	}
	switch outcome {
	case runner.OutcomeGivenUp, runner.OutcomePartly:
		return "That answer was NOT delivered: its destination refused it" + reason + ". The user has not seen it, so do not treat it as " +
			"already reported."
	case runner.OutcomeUnknown, runner.OutcomeWaiting:
		return "Delivery of that answer was never confirmed, so the user may not have seen it."
	}
	return ""
}
