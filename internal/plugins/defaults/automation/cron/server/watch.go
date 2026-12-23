package server

import (
	"context"
	"path/filepath"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	cronv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/cron/v1/cronv1connect"
)

// watchEvery is how often a watch reads the List answer again while its file watches cannot be trusted to hear every change.
const watchEvery = 10 * time.Second

// Files returns the file cfg's jobs are kept in, whose changes move the jobs another feature lists by name and schedule, so a watch there
// hears a job made, renamed or removed in another process.
func (s *Scheduler) Files(cfg *config.Config) []string {
	return []string{storeOf(cfg).path()}
}

// watched returns the files of cfg's job store whose changes move the List answer: the jobs, their incidents, the provider delays, the
// suggestions and the scheduler heartbeat. Every check of the jobs rewrites the heartbeat, so a run that ends in another process, which
// only releases its run lock there, is heard at the check that follows it.
func (s *Scheduler) watched(cfg *config.Config) []string {
	store := storeOf(cfg)
	return []string{store.path(), store.incidentsPath(), store.holdsPath(), store.suggestions(), store.tickerPath()}
}

// Watch sends the List answer at once and again each time it differs from the last one sent, until the stream's context ends. It wakes
// when this process changes the profile's jobs, suggestions, chat apps or settings, when another process writes the job store or starts
// or ends a run of the profile, and when the passing of time alone changes the answer. It reads the answer again every watchEvery only
// while its file watches cannot be trusted.
func (s *service) Watch(ctx context.Context, request *cronv1.ListRequest, stream cronv1connect.CronServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	wake := make(chan struct{}, 1)
	tell := func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	profile := cfg.Profile()
	// A job carries labels of where its results go, which name the profile's chat apps.
	stopChanges := s.scheduler.changes.Listen(func(change hooks.Change) {
		if (change.Topic == hooks.ChangedCron || change.Topic == hooks.ChangedPlatforms) && (change.Profile == "" || change.Profile == profile) {
			tell()
		}
	})
	defer stopChanges()
	stopSettings := s.config.Follow(tell)
	defer stopSettings()
	files := fsx.NewWatch(s.scheduler.watched(cfg)...)
	defer files.Close()
	// Runs of the profile in every process keep a record in the runner's live folder while they run, and the names watch hears them start
	// and end without opening the lock files beside them.
	runs := fsx.NewNameWatch(filepath.Join(cfg.ProfileDir(profile), "runs", "live"))
	defer runs.Close()
	health := &watchedHealth{scheduler: s.scheduler}
	var last *cronv1.ListResponse
	for {
		shifted := s.scheduler.host.Shifted()
		response, err := s.list(cfg, health.report)
		if err != nil {
			return err
		}
		if !proto.Equal(response, last) {
			if err := stream.Send(response); err != nil {
				return err
			}
			last = response
		}
		wait := time.Duration(0)
		if at := changesAt(response, time.Now()); !at.IsZero() {
			wait = max(time.Until(at), time.Millisecond)
		}
		if !files.Trusted() || !runs.Trusted() {
			wait = min(wait, watchEvery)
			if wait == 0 {
				wait = watchEvery
			}
		}
		var timer *time.Timer
		var tick <-chan time.Time
		if wait > 0 {
			timer = time.NewTimer(wait)
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-wake:
		case <-files.Changed():
		case <-runs.Changed():
		case <-shifted:
		case <-tick:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// changesAt returns the soonest instant after now at which the passing of time alone changes response: the first upcoming run of a
// job, which moves its run times on, or the end of a provider delay. It returns zero when there is none.
func changesAt(response *cronv1.ListResponse, now time.Time) time.Time {
	var soonest time.Time
	consider := func(stamp *timestamppb.Timestamp) {
		if stamp == nil {
			return
		}
		if at := stamp.AsTime(); at.After(now) && (soonest.IsZero() || at.Before(soonest)) {
			soonest = at
		}
	}
	for _, job := range response.GetJobs() {
		if next := job.GetNextRuns(); len(next) > 0 {
			consider(next[0])
		}
		consider(job.GetHeldUntil())
	}
	for _, hold := range response.GetHolds() {
		consider(hold.GetUntil())
	}
	return soonest
}

// watchedHealth reports the health of a job store to a watch: what StoreHealth reports, read again when this process's record of an
// outage of the store changes and otherwise at most once per probeEvery. StoreHealth may probe the store with a file written beside
// jobs.json, which a watch of the store's folder hears on some systems, so a watch that probed on every wake would keep waking itself, and
// the free space it reports changes with every write anyone makes to the disk.
type watchedHealth struct {
	scheduler *Scheduler
	read      time.Time
	outage    string
	last      StoreReport
}

// report returns the store health of cfg's job store for the watch.
func (w *watchedHealth) report(cfg *config.Config) StoreReport {
	outage := ""
	if record := w.scheduler.Degraded(cfg); record != nil {
		outage = record.Error + "\x00" + record.Since.String() + "\x00" + strconv.Itoa(record.Skipped())
	}
	if w.read.IsZero() || outage != w.outage || time.Since(w.read) >= probeEvery {
		w.last, w.read, w.outage = w.scheduler.StoreHealth(cfg), time.Now(), outage
	}
	return w.last
}
