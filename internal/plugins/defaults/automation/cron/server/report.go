package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// excerptMost caps the job output quoted in a manual run report.
const excerptMost = 2000

// FireReporting starts job ref now like Fire, then notes the outcome into session once the run is booked and its delivery settles, so
// the chat that asked for the run learns how it went without waiting for it. author, when set, is the chat user who gave the one-time
// context extra from the chat app whose tool surface is place: the run acts for them and keeps to their limits there, and starts only
// while the chat of the session asked still accepts them.
func (s *Scheduler) FireReporting(ctx context.Context, cfg *config.Config, ref, extra, session string, author *tools.Author,
	place, asked string) error {
	if strings.TrimSpace(extra) == "" {
		author, place, asked = nil, "", ""
	}
	if session == "" && author == nil {
		return s.Fire(ctx, cfg, ref, extra)
	}
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return err
	}
	job, err := Find(jobs, ref)
	if err != nil {
		return err
	}
	if problem := scanPrompt(extra); problem != "" {
		return errors.New(problem)
	}
	if err := steered(ctx, job, extra != ""); err != nil {
		return err
	}
	var report func(ctx context.Context, done Done)
	if session != "" {
		report = func(ctx context.Context, done Done) {
			s.reportRun(context.WithoutCancel(ctx), cfg, job.ID, session, done)
		}
	}
	return s.manualRun(ctx, cfg, job.ID, fire{extra: extra, report: report, author: author, place: place, asked: asked}, session)
}

// reportRun notes a manual run's outcome into session. The job's own result is quoted only when no delivery target other than local
// received it, so a result already posted elsewhere does not leak into a second chat.
func (s *Scheduler) reportRun(ctx context.Context, cfg *config.Config, id, session string, done Done) {
	jobs, err := storeOf(cfg).Load()
	if err != nil {
		return
	}
	job, err := Find(jobs, id)
	if err != nil {
		return
	}
	lines := []string{fmt.Sprintf("Job %q (%s) finished its manual run.", job.Title(), job.ID), "Result: " + doneWords(done)}
	deliver := strs.Filled(job.Deliver, runner.Local)
	if done.Status == statusError && job.FailureDeliver != "" {
		deliver = job.FailureDeliver
	}
	lines = append(lines, "Delivery target: "+deliver+" ("+deliveryWords(deliver, done)+")")
	if !job.NextRunAt.IsZero() {
		lines = append(lines, "Next scheduled run: "+job.NextRunAt.In(zone(cfg)).Format("Mon 2 Jan 15:04 MST"))
	}
	if done.Calls > 0 {
		lines = append(lines, "Model calls: "+strs.Number(float64(done.Calls)))
	}
	if !done.Reached {
		if excerpt := latestOutput(storeOf(cfg), job.ID); excerpt != "" {
			lines = append(lines, "", "Job output:", excerpt)
		}
	}
	text := redact.Egress(cfg.Profile(), strings.Join(lines, "\n"), false, false)
	if err := s.host.Note(ctx, session, text); err != nil {
		log.Debug().Str("profile", cfg.Profile()).Str("job", id).Err(err).Msg("Failed to report a manual job run to its chat")
	}
}

// doneWords describes a run outcome in one phrase.
func doneWords(done Done) string {
	switch done.Status {
	case statusOK:
		return "ok"
	case statusError:
		return "failed. " + strs.Full(done.Failure)
	case statusStopped:
		return "stopped. " + strs.Full(done.Failure)
	case statusBusy:
		return "did not run, because its session was busy with a reply."
	}
	return statusWords(done.Status)
}

// deliveryWords says what happened to the result at deliver, never claiming success over a failed delivery.
func deliveryWords(deliver string, done Done) string {
	switch {
	case done.Problems != "":
		return "delivery failed: " + strs.Clip(strs.Line(done.Problems), 200)
	case deliver == runner.Local:
		return "saved on this computer only"
	case done.Reached:
		return "delivered there by the job itself"
	}
	return "nothing to deliver"
}

// latestOutput returns an excerpt of the job's newest saved output, or empty when it has none.
func latestOutput(store *Store, id string) string {
	runs, err := store.Runs(id)
	if err != nil || len(runs) == 0 || time.Since(runs[0].At) > time.Hour {
		return ""
	}
	data, err := os.ReadFile(runs[0].Path)
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(strings.ToValidUTF8(string(data), "�"))
	if len([]rune(text)) > excerptMost {
		text = strs.Head(text, excerptMost) + "\n(Truncated. The full output is " + runs[0].Path + ".)"
	}
	return text
}
