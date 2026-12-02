package extensionsdk

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// Scheduler outside icebath that decides when the jobs of the profile run, such as a service of triggers, which a person picks as
// Scheduler under Jobs. Deciding when jobs run is a matter of trust, so the manifest grants the kind scheduler, which the person agrees to
// as the extension installs:
//
//	grants:
//	  kinds: [scheduler]
//	  net: [triggers.example]
//
// icebath claims each fire, so no two icebaths run one occurrence of a job, and fires a job itself once it passed its grace unfired. A
// whole extension that fires what a service of triggers says is due:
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
	// As Scheduler names it, and as a person knows it
	Name, Title, About string
	// Variables it needs set before it can decide
	Needs []string
	// Decides for the profile until ctx ends: handed the jobs as they stand and fire, which fires one through icebath and waits for what came
	// of it. Returning is giving up, which leaves the jobs to icebath's own clock until icebath starts it again
	Run func(ctx context.Context, jobs []ScheduledJob, fire func(ctx context.Context, f JobFire) (JobFired, error)) error
	// Told the jobs changed, the whole set again; nil for a scheduler that keeps nothing of them
	Changed func(ctx context.Context, jobs []ScheduledJob) error
	// Told a job is about to be saved, an error refusing the save in its words; nil for one that keeps no trigger for each job
	Register func(ctx context.Context, job ScheduledJob) error
	// Closes what fires of a process that ended left half done, answering how many; nil for one that keeps none
	Recover func(ctx context.Context) (int, error)
	// Whether it can decide now, a check that costs nothing; nil for always
	Check func(ctx context.Context) bool
}

// A job as a scheduler is told of it: how its schedule is written (cron, interval or once, with the expression, the length between runs or
// the time of its one run), the schedule as a person reads it, the zone it is read in, when it runs next, zero for none, and whether it
// runs at all
type ScheduledJob struct {
	ID, Name, Kind, Expr, Schedule, Zone string
	Next                                 time.Time
	On                                   bool
}

// A fire of a job: the occurrence due now, any time when Manual, and one of a job paused or done too when Force
type JobFire struct {
	Job           string
	Manual, Force bool
}

// What came of a fire: claimed and running, with the occurrence it fired, zero for one fired by hand; or why not, such as another claim
// holding it or its occurrence fired already
type JobFired struct {
	Fired bool
	Why   string
	At    time.Time
}

// How long a poll of icebath waits for fires before it answers none, during which the scheduler runs on in a module too
const clockHold = 20 * time.Second

func (s JobScheduler) bind() (*binding, error) {
	name, err := named("job scheduler", "a name", s.Name)
	if err != nil {
		return nil, err
	}
	if s.Run == nil {
		return nil, fmt.Errorf("job scheduler %s has no run function", name)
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

// Jobs as the protocol carries them, as a scheduler reads them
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

// Starts of the scheduler deciding now, by handle
type clockRuns struct {
	mu      sync.Mutex
	made    int
	running map[string]*clockRun
	// The scheduler was disposed or the extension unloaded, so a start asked for late is refused
	closed bool
}

// One start of the scheduler deciding: what ends it, the fires it asked for that wait to go, those sent that wait for what came of them,
// in the order they were sent, and why it ended once it did
type clockRun struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	queued []*pendingFire
	sent   []*pendingFire
	woken  chan struct{}
	ended  bool
	err    error
}

// A fire the scheduler asked for and the answer it waits on
type pendingFire struct {
	fire  JobFire
	reply chan JobFired
}

// Starts the scheduler deciding on a context of its own, which icebath's stop ends, and answers the handle of the start
func (c *clockRuns) start(run func(context.Context, []ScheduledJob, func(context.Context, JobFire) (JobFired, error)) error,
	jobs []ScheduledJob) (*protocolv1.ClockStarted, error) {
	ctx, cancel := context.WithCancel(context.Background())
	r := &clockRun{cancel: cancel, woken: make(chan struct{}, 1)}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		cancel()
		return nil, errors.New("the job scheduler was disposed or the extension unloaded")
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

// Fires one job through icebath: the fire goes with the answer to icebath's next ask, and what came of it comes with the ask after
func (r *clockRun) fire(ctx context.Context, f JobFire) (JobFired, error) {
	pending := &pendingFire{fire: f, reply: make(chan JobFired, 1)}
	r.mu.Lock()
	if r.ended {
		r.mu.Unlock()
		return JobFired{}, errors.New("the scheduler stopped deciding")
	}
	r.queued = append(r.queued, pending)
	r.mu.Unlock()
	r.wake()
	select {
	case fired := <-pending.reply:
		return fired, nil
	case <-ctx.Done():
		return JobFired{}, ctx.Err()
	}
}

// Answers what came of the fires sent last, then hands icebath the fires asked for since, waiting a while for some when there are none;
// the end of the scheduler said as lost
func (c *clockRuns) poll(ctx context.Context, handle string, told []*protocolv1.ClockTold) (*protocolv1.ClockFires, error) {
	c.mu.Lock()
	r := c.running[handle]
	c.mu.Unlock()
	if r == nil {
		return nil, wire.Unknown("the job scheduler has no start %s", handle)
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
		unanswered.reply <- JobFired{Why: "icebath said nothing of what came of it."}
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
		out.Fires = append(out.Fires, &protocolv1.ClockFire{Job: pending.fire.Job, Manual: pending.fire.Manual, Force: pending.fire.Force})
	}
	r.sent, r.queued = r.queued, nil
	if r.ended && len(out.Fires) == 0 {
		out.Lost = "The scheduler stopped deciding."
		if r.err != nil {
			out.Lost = r.err.Error()
		}
	}
	return out, nil
}

// Ends a start, the fires waiting on it answered that it stopped
func (c *clockRuns) stop(handle string) {
	c.mu.Lock()
	r := c.running[handle]
	delete(c.running, handle)
	c.mu.Unlock()
	if r != nil {
		r.end()
	}
}

// Ends the start and answers every fire waiting on it
func (r *clockRun) end() {
	r.cancel()
	r.mu.Lock()
	waiting := append(r.sent, r.queued...)
	r.sent, r.queued, r.ended = nil, nil, true
	r.mu.Unlock()
	for _, pending := range waiting {
		pending.reply <- JobFired{Why: "The scheduler was stopped before icebath said what came of it."}
	}
}

// Ends every start, as the scheduler is disposed or the extension unloads
func (c *clockRuns) close() {
	c.mu.Lock()
	running := c.running
	c.running, c.closed = map[string]*clockRun{}, true
	c.mu.Unlock()
	for _, r := range running {
		r.end()
	}
}
