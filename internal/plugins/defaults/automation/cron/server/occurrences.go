package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ClaimAt claims job id for an external clock that names the occurrence it was armed for. A redelivered fire for a past occurrence that
// a run already completed, or is still running, is refused, so a clock that retried after a timeout never runs the job twice. The
// job's own current occurrence goes through Claim's checks as usual.
func (f *fires) ClaimAt(ctx context.Context, id string, at time.Time, force, manual bool) (*runner.Claim, error) {
	if !at.IsZero() && !manual {
		job, err := f.scheduler.Job(ctx, f.config, id)
		if err != nil {
			return nil, nil
		}
		// The job's own current occurrence is Claim's to judge, which books an overlap with a run still going as missed.
		if at.Equal(job.Next) {
			return f.Claim(ctx, id, force, manual)
		}
		taken, err := f.scheduler.host.Taken(f.config, Source, job.ID, at)
		if err != nil {
			return nil, fmt.Errorf("The run ledger could not be read, so the fire for %s was not claimed: %s Try again shortly.", job.Name,
				strs.Full(err.Error()))
		}
		if taken {
			log.Info().Str("profile", f.config.Profile()).Str("job", job.ID).Time("occurrence", at).
				Msg("External clock fire names an occurrence a run already took, so it was refused")
			return nil, nil
		}
	}
	return f.Claim(ctx, id, force, manual)
}

// servedSlot reports whether the job's due occurrence at was already completed by a run in the ledger, such as after the job store was
// restored to an older copy. The slot is consumed without a new run, so the log line is the only trace of the skip.
func (s *Scheduler) servedSlot(cfg *config.Config, job *Job, at time.Time) bool {
	done, ok := s.host.Completed(cfg, Source, job.ID, at)
	if !ok {
		return false
	}
	log.Warn().Str("profile", cfg.Profile()).Str("job", job.ID).Time("occurrence", at).Str("run", done.Run).Time("finished", done.Finished).
		Msg("Scheduled occurrence was already completed by an earlier run, so the due slot was skipped without a new run")
	return true
}

// caughtFile holds the profile's count of late occurrences caught up, kept across restarts.
const caughtFile = "catch_up_occurrences"

// caughtPath returns the catch-up counter file in the job store directory.
func (s *Store) caughtPath() string { return filepath.Join(s.dir, caughtFile) }

// caughtUp returns the profile's count of late occurrences caught up since the counter began, zero when it is missing or unreadable.
func (s *Store) caughtUp() int {
	data, err := os.ReadFile(s.caughtPath())
	if err != nil {
		return 0
	}
	count, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(string(data), "\ufeff")))
	if err != nil || count < 0 {
		return 0
	}
	return count
}

// catchUp adds n caught-up occurrences to the profile's counter. A counter that cannot be saved stays as it was, because a catch-up run
// must never fail for its bookkeeping.
func (s *Store) catchUp(n int) int {
	total := s.caughtUp() + n
	if n <= 0 {
		return total
	}
	if err := fsx.Write(s.caughtPath(), []byte(strconv.Itoa(total)+"\n"), 0o600); err != nil {
		log.Debug().Str("path", s.caughtPath()).Err(err).Msg("Failed to save the catch-up occurrence count")
	}
	return total
}
