package server

import (
	"context"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	webhooksv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/webhooks/v1/webhooksv1connect"
)

// watchEvery is how often a watch reads its answer again while its file watch cannot be trusted to hear every change.
const watchEvery = 10 * time.Second

// jobFiles is the ability of a scheduler to name the files its job list is kept in, so a watch of the webhook list, which lists the jobs
// a webhook may fire, hears a job made, renamed or removed in another process.
type jobFiles interface {
	Files(cfg *config.Config) []string
}

// watched returns the files whose changes move cfg's webhook list: its webhooks, its inbox, the shared listener's status, the files the
// details of each kind come from, and the file the jobs its webhooks may fire are kept in.
func (s *Service) watched(cfg *config.Config) []string {
	files := []string{File(cfg), inboxPath(cfg), s.statusPath()}
	for _, kind := range s.Kinds() {
		if kind.Watched != nil {
			files = append(files, kind.Watched(cfg)...)
		}
	}
	if scheduler, err := s.host.Scheduler(); err == nil {
		if stored, ok := scheduler.(jobFiles); ok {
			files = append(files, stored.Files(cfg)...)
		}
	}
	return files
}

// waker returns a channel that holds one wake at most, and the function that wakes it without ever waiting.
func waker() (<-chan struct{}, func()) {
	wake := make(chan struct{}, 1)
	return wake, func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
}

// hearing calls tell each time a change of one of topics is raised for profile or for every profile, until the function it returns runs.
func (s *Service) hearing(profile string, tell func(), topics ...string) (stop func()) {
	return s.changes.Listen(func(change hooks.Change) {
		if (change.Profile == "" || change.Profile == profile) && slices.Contains(topics, change.Topic) {
			tell()
		}
	})
}

// Watch sends the List answer at once and again each time it differs from the last one sent, until the stream's context ends. It wakes
// when this process changes the profile's webhooks, its jobs, its chat apps, the listener or the settings, when the profiles this
// process serves change, when another process writes the files the answer is read from, and when a rotated secret's overlap ends. It
// reads the answer again every watchEvery only while its file watch cannot be trusted.
func (s service) Watch(ctx context.Context, request *webhooksv1.ListRequest, stream webhooksv1connect.WebhooksServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return err
	}
	wake, tell := waker()
	stopChanges := s.hooks.hearing(cfg.Profile(), tell, hooks.ChangedWebhooks, hooks.ChangedCron, hooks.ChangedPlatforms)
	defer stopChanges()
	// The settings hold the listener's address and the webhooks declared in settings.
	stopSettings := s.hooks.config.Follow(tell)
	defer stopSettings()
	files := fsx.NewWatch(s.hooks.watched(cfg)...)
	defer files.Close()
	return follow(ctx, files, wake, s.hooks.host.Shifted, overlapEnds,
		func() (*webhooksv1.ListResponse, error) { return s.list(ctx, cfg) }, stream.Send)
}

// WatchDeliveries sends the Deliveries answer at once and again each time it differs from the last one sent, until the stream's context
// ends. It wakes when this process writes the profile's delivery journal and when another process writes the file the journal is kept
// in. It reads the answer again every watchEvery only while its file watch cannot be trusted.
func (s service) WatchDeliveries(ctx context.Context, request *webhooksv1.DeliveriesRequest,
	stream webhooksv1connect.WebhooksServiceWatchDeliveriesServerStream) error {
	cfg, err := server.Profile(ctx, s.hooks.config, request.GetProfile())
	if err != nil {
		return err
	}
	name := normalName(request.GetName())
	wake, tell := waker()
	stop := s.hooks.hearing(cfg.Profile(), tell, hooks.ChangedWebhookDeliveries)
	defer stop()
	files := fsx.NewWatch(s.hooks.journal(cfg).path())
	defer files.Close()
	return follow(ctx, files, wake, nil, nil, func() (*webhooksv1.DeliveriesResponse, error) { return s.deliveries(cfg, name) },
		stream.Send)
}

// follow sends what read answers at once and again each time it differs from the last answer sent, and returns nil once ctx ends. It
// reads again when wake receives, when files hears a change, when the channel shifted returns closes (shifted may be nil), and at the
// instant due names for the last answer (due may be nil, and a zero instant names none). While files cannot be trusted to hear every
// change it also reads every watchEvery. Between reads it waits on those alone, so it never reads in a loop.
func follow[T proto.Message](ctx context.Context, files *fsx.Watch, wake <-chan struct{}, shifted func() <-chan struct{},
	due func(T, time.Time) time.Time, read func() (T, error), send func(T) error) error {
	var last T
	for {
		// The shift channel is taken before the read, so a shift during the read wakes the wait that follows it.
		var moved <-chan struct{}
		if shifted != nil {
			moved = shifted()
		}
		answer, err := read()
		if err != nil {
			return err
		}
		if !proto.Equal(answer, last) {
			if err := send(answer); err != nil {
				return err
			}
			last = answer
		}
		wait := time.Duration(0)
		if due != nil {
			if at := due(answer, time.Now()); !at.IsZero() {
				wait = max(time.Until(at), time.Millisecond)
			}
		}
		if !files.Trusted() && (wait == 0 || wait > watchEvery) {
			wait = watchEvery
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
		case <-moved:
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

// deliveries builds the Deliveries answer for cfg's profile: the deliveries of the webhook named name, or of every webhook when name is
// empty, newest first.
func (s service) deliveries(cfg *config.Config, name string) (*webhooksv1.DeliveriesResponse, error) {
	received, err := s.hooks.journal(cfg).list(name)
	if err != nil {
		return nil, err
	}
	response := &webhooksv1.DeliveriesResponse{}
	for _, r := range received {
		response.Deliveries = append(response.Deliveries, &webhooksv1.Delivery{Id: r.ID, Hook: r.Hook, Event: r.Event,
			At: timestamppb.New(r.At), Status: r.Status, Reason: r.Reason, Run: r.Run, Code: int32(r.Code), Scheme: r.Scheme,
			Previous: r.Previous})
	}
	return response, nil
}

// overlapEnds returns the soonest instant after now at which a webhook of response stops accepting its previous secret, which the
// passing of time alone changes the answer at, or zero when no overlap is running.
func overlapEnds(response *webhooksv1.ListResponse, now time.Time) time.Time {
	var soonest time.Time
	for _, hook := range response.GetHooks() {
		if until := hook.GetPreviousUntil(); until != nil {
			if at := until.AsTime(); at.After(now) && (soonest.IsZero() || at.Before(soonest)) {
				soonest = at
			}
		}
	}
	return soonest
}
