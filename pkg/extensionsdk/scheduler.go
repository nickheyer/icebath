package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// JobScheduler registers an external trigger/cron scheduler selectable under Jobs > Scheduler.
// Requires the scheduler kind grant:
//
//	grants:
//	  kinds: [scheduler]
//	  net: [triggers.example]
//
// icebath claims each trigger firing to prevent duplicate execution and falls back to built-in
// scheduling if the extension disconnects or misses a grace window.
//
//	func init() {
//		extensionsdk.Register(func(host extensionsdk.Host) error {
//			_, err := host.Register(extensionsdk.JobScheduler{Name: "triggers", Title: "Triggers",
//				Run: func(ctx context.Context, jobs []extensionsdk.ScheduledJob,
//					fire func(context.Context, extensionsdk.JobFire) (extensionsdk.JobFired, error)) error {
//					for ctx.Err() == nil {
//						due, err := host.Fetch(ctx, extensionsdk.Request{URL: "https://triggers.example/due"})
//						if err != nil {
//							return err
//						}
//						for _, id := range strings.Fields(string(due.Body)) {
//							fire(ctx, extensionsdk.JobFire{Job: id})
//						}
//						time.Sleep(30 * time.Second)
//					}
//					return nil
//				}})
//			return err
//		})
//	}
//
//	func main() { extensionsdk.Main() }
type JobScheduler struct {
	Name, Title, About string
	Needs              []string
	Run                func(ctx context.Context, jobs []ScheduledJob, fire func(ctx context.Context, f JobFire) (JobFired, error)) error
	Changed            func(ctx context.Context, jobs []ScheduledJob) error
	Register           func(ctx context.Context, job ScheduledJob) error
	Recover            func(ctx context.Context) (int, error)
	Check              func(ctx context.Context) bool
}

// ScheduledJob describes a scheduled job passed to a JobScheduler.
type ScheduledJob struct {
	ID, Name, Kind, Expr, Schedule, Zone string
	Next                                 time.Time
	On                                   bool
}

// JobFire requests execution of a scheduled job.
type JobFire struct {
	Job           string
	Manual, Force bool
	// At is the occurrence the scheduler armed this trigger for, zero when unknown. A redelivery of a past occurrence that a run already
	// took is refused instead of running the job twice.
	At time.Time
}

// JobFired reports whether a job fire was claimed and started, or why it was skipped.
type JobFired struct {
	Fired bool
	Why   string
	At    time.Time
}

const clockHold = 20 * time.Second

func (s JobScheduler) bind() (*binding, error) {
	name, err := named("job scheduler", "a name", s.Name)
	if err != nil {
		return nil, err
	}
	if s.Run == nil {
		return nil, fmt.Errorf("job scheduler %s is missing a Run function", name)
	}
	spec := &protocolv1.CronScheduler{Name: name, Title: s.Title, About: s.About, Needs: variables(s.Needs), Mirrors: s.Changed != nil,
		Registers: s.Register != nil, Recovers: s.Recover != nil, Checks: s.Check != nil}
	runs := &clockRuns{running: map[string]*clockRun{}}
	return &binding{noun: "job scheduler", key: name, spec: spec, release: runs.close,
		serve: func(ctx context.Context, request proto.Message) (proto.Message, error) {
			switch asked := request.(type) {
			case *protocolv1.ClockStart:
				return runs.start(s.Run, scheduled(asked.GetJobs()))
			case *protocolv1.ClockPoll:
				return runs.poll(ctx, asked.GetHandle(), asked.GetTold())
			case *protocolv1.ClockStop:
				runs.stop(asked.GetHandle())
				return nil, nil
			case *protocolv1.ClockJobs:
				if s.Changed == nil {
					break
				}
				return nil, s.Changed(ctx, scheduled(asked.GetJobs()))
			case *protocolv1.ClockRegister:
				if s.Register == nil {
					break
				}
				jobs := scheduled([]*protocolv1.ClockJob{asked.GetJob()})
				return nil, s.Register(ctx, jobs[0])
			case *protocolv1.ClockRecover:
				if s.Recover == nil {
					break
				}
				closed, err := s.Recover(ctx)
				return &protocolv1.ClockRecovered{Count: count(closed)}, err
			case *protocolv1.ClockCheck:
				return &protocolv1.Ready{Ok: s.Check == nil || s.Check(ctx)}, nil
			}
			return nil, unserved("job scheduler", name, request)
		}}, nil
}

func scheduled(jobs []*protocolv1.ClockJob) []ScheduledJob {
	out := make([]ScheduledJob, len(jobs))
	for i, job := range jobs {
		out[i] = ScheduledJob{ID: job.GetId(), Name: job.GetName(), Kind: job.GetKind(), Expr: job.GetExpr(), Schedule: job.GetSchedule(),
			Zone: job.GetZone(), On: job.GetOn()}
		if job.GetNext() != 0 {
			out[i].Next = time.UnixMilli(job.GetNext())
		}
	}
	return out
}

type clockRuns struct {
	mu      sync.Mutex
	made    int
	running map[string]*clockRun
	closed  bool
}

type clockRun struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	queued []*pendingFire
	sent   []*pendingFire
	woken  chan struct{}
	ended  bool
	err    error
}

type pendingFire struct {
	fire  JobFire
	reply chan JobFired
}

func (c *clockRuns) start(run func(context.Context, []ScheduledJob, func(context.Context, JobFire) (JobFired, error)) error,
	jobs []ScheduledJob) (*protocolv1.ClockStarted, error) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &clockRun{cancel: cancel, woken: make(chan struct{}, 1)}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		return nil, errors.New("job scheduler was disposed or extension unloaded")
	}
	c.made++
	handle := strconv.Itoa(c.made)
	c.running[handle] = r
	c.mu.Unlock()
	go func() {
		err := run(ctx, jobs, r.fire)
		r.mu.Lock()
		r.ended, r.err = true, err
		r.mu.Unlock()
		r.wake()
	}()
	return &protocolv1.ClockStarted{Handle: handle}, nil
}

func (r *clockRun) wake() {
	select {
	case r.woken <- struct{}{}:
	default:
	}
}

func (r *clockRun) fire(ctx context.Context, f JobFire) (JobFired, error) {
	pending := &pendingFire{fire: f, reply: make(chan JobFired, 1)}
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return JobFired{}, errors.New("scheduler stopped")
	}
	r.queued = append(r.queued, pending)
	r.mu.Unlock()
	r.wake()
	select {
	case fired := <-pending.reply:
		return fired, nil
	case <-ctx.Done():
		r.mu.Lock()
		r.queued = slices.DeleteFunc(r.queued, func(p *pendingFire) bool { return p == pending })
		r.mu.Unlock()
		return JobFired{}, ctx.Err()
	}
}

func (c *clockRuns) poll(ctx context.Context, handle string, told []*protocolv1.ClockTold) (*protocolv1.ClockFires, error) {
	c.mu.Lock()
	r := c.running[handle]
	c.mu.Unlock()
	if r == nil {
		return nil, wire.Unknown("job scheduler run %s is not active", handle)
	}
	r.mu.Lock()
	for i, answer := range told {
		if i >= len(r.sent) {
			break
		}
		fired := JobFired{Fired: answer.GetFired(), Why: answer.GetWhy()}
		if answer.GetAt() != 0 {
			fired.At = time.UnixMilli(answer.GetAt())
		}
		r.sent[i].reply <- fired
	}
	for _, unanswered := range r.sent[min(len(told), len(r.sent)):] {
		unanswered.reply <- JobFired{Why: "icebath did not report the result."}
	}
	r.sent = nil
	empty := len(r.queued) == 0 && !r.ended
	r.mu.Unlock()
	if empty {
		timer := time.NewTimer(clockHold)
		select {
		case <-r.woken:
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out := &protocolv1.ClockFires{Wait: durationpb.New(0)}
	for _, pending := range r.queued {
		fire := &protocolv1.ClockFire{Job: pending.fire.Job, Manual: pending.fire.Manual, Force: pending.fire.Force}
		if !pending.fire.At.IsZero() {
			fire.At = pending.fire.At.UnixMilli()
		}
		out.Fires = append(out.Fires, fire)
	}
	r.sent, r.queued = r.queued, nil
	if r.ended && len(out.Fires) == 0 {
		out.Lost = "The scheduler stopped running."
		if r.err != nil {
			out.Lost = r.err.Error()
		}
	}
	return out, nil
}

func (c *clockRuns) stop(handle string) {
	c.mu.Lock()
	r := c.running[handle]
	delete(c.running, handle)
	c.mu.Unlock()
	if r != nil {
		r.end()
	}
}

func (r *clockRun) end() {
	r.cancel()
	r.mu.Lock()
	waiting := append(r.sent, r.queued...)
	r.sent, r.queued, r.ended = nil, nil, true
	r.mu.Unlock()
	for _, pending := range waiting {
		pending.reply <- JobFired{Why: "The scheduler stopped before icebath reported the result."}
	}
}

func (c *clockRuns) close() {
	c.mu.Lock()
	running := c.running
	c.running, c.closed = map[string]*clockRun{}, true
	c.mu.Unlock()
	for _, r := range running {
		r.end()
	}
}
