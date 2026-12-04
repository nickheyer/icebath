package monitoring

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
)

// Most events one request carries
const batchSize = 512

// How long the first events that come wait for those that follow them, so they go in one request
const gather = 2 * time.Second

// Longest the stop of the service gives what is left: the measures once more, the events waiting and this process's stop
const flushTime = 5 * time.Second

// The work of the monitoring service until the context ends: every registrant that looks at how its feature stands looking every while,
// and while the export is on the measures sent every interval and the events as they come. As it stops, what is left is sent within the
// time it has
func (m *Monitoring) Run(ctx context.Context) error {
	m.secret()
	// The plan is read again on a change of the settings, never on a timer
	replanned := make(chan struct{}, 1)
	stop := m.config.Follow(func() {
		select {
		case replanned <- struct{}{}:
		default:
		}
	})
	defer stop()
	plan := m.Plan()
	m.taken(plan.On && (plan.Events || plan.Spans), plan.On && plan.Logs, plan.Queue)
	m.opening()
	m.Tell(Event{Name: Started, Labels: map[string]string{"kind": string(m.Purpose())}})
	watchers := &watching{ctx: ctx, m: m}
	watchers.set(m.watched(plan))
	t := m.transport()
	var totals sentTotals
	due := time.Now()
running:
	for {
		if plan.On && plan.Metrics && !time.Now().Before(due) {
			m.sendMetrics(ctx, t, plan, &totals)
			due = time.Now().Add(plan.Interval)
		}
		if plan.On {
			m.sendEvents(ctx, t, plan)
		}
		// Only measures to send set a timer. With nothing to send the loop waits for an event or a change
		var timer *time.Timer
		var fire <-chan time.Time
		if plan.On && plan.Metrics {
			timer = time.NewTimer(max(time.Until(due), 0))
			fire = timer.C
		}
		select {
		case <-ctx.Done():
			break running
		case <-m.wake:
			// The first events of a burst wait a moment for the rest
			select {
			case <-ctx.Done():
				break running
			case <-time.After(gather):
			}
		case <-replanned:
		case <-fire:
		}
		if timer != nil {
			timer.Stop()
		}
		plan = m.Plan()
		m.taken(plan.On && (plan.Events || plan.Spans), plan.On && plan.Logs, plan.Queue)
		watchers.set(m.watched(plan))
	}
	watchers.set(false)
	m.Tell(Event{Name: Stopping, Labels: map[string]string{"kind": string(m.Purpose())}})
	if plan.On {
		flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), flushTime)
		plan.Retry = 0
		if plan.Metrics {
			m.sendMetrics(flush, t, plan, &totals)
		}
		m.sendEvents(flush, t, plan)
		cancel()
	}
	m.taken(false, false, plan.Queue)
	t.close()
	return nil
}

// watching runs the registrants' watchers while the plan has a use for their events.
type watching struct {
	ctx    context.Context
	m      *Monitoring
	cancel context.CancelFunc
	group  sync.WaitGroup
}

// set starts the watchers when on and stops them, waiting for each, when off.
func (w *watching) set(on bool) {
	switch {
	case on && w.cancel == nil:
		ctx, cancel := context.WithCancel(w.ctx)
		w.cancel = cancel
		for _, watcher := range w.m.watchers() {
			w.group.Go(func() { watch(ctx, watcher, w.m.Tell) })
		}
	case !on && w.cancel != nil:
		w.cancel()
		w.cancel = nil
		w.group.Wait()
	}
}

// watched reports whether the watchers' events have a use: the export takes events or measures, or /metrics is served.
func (m *Monitoring) watched(plan Plan) bool {
	return plan.On && (plan.Events || plan.Spans || plan.Logs || plan.Metrics) || m.config.GetBool(monitoringconfig.Scrape)
}

// One registrant looking at how its feature stands until the context ends, a panic of it said in the log and its looking over
func watch(ctx context.Context, watcher Watcher, tell func(Event)) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("watcher", fmt.Sprintf("%T", watcher)).Interface("panic", p).Msg("A part of monitoring broke as it looked")
		}
	}()
	watcher.Watch(ctx, tell)
}

// Sends the measures as they stand to the collector, and notes how it went. The totals of a send that went are what the next send of
// delta counts from
func (m *Monitoring) sendMetrics(ctx context.Context, t *transport, plan Plan, totals *sentTotals) {
	measures := m.Measure(ctx)
	request, next := m.metricsRequest(measures, plan.Delta, *totals, time.Now())
	items := 0
	for _, measure := range measures {
		items += len(measure.Points)
	}
	target := plan.Targets[SignalMetrics]
	refused, err := t.send(ctx, plan, target, request)
	m.noted(target, items, refused, err)
	if err == nil {
		*totals = next
	}
}

// Sends every event waiting, in batches: the events of the features and the warnings and errors of the log as log records, each as the
// settings let it, and the events of the features as spans too when the settings say so
func (m *Monitoring) sendEvents(ctx context.Context, t *transport, plan Plan) {
	for ctx.Err() == nil {
		batch := m.take(batchSize)
		if len(batch) == 0 {
			return
		}
		var records, spans []Told
		for _, told := range batch {
			if diagnostic(told.Name) {
				if plan.Logs {
					records = append(records, told)
				}
				continue
			}
			if plan.Events {
				records = append(records, told)
			}
			if plan.Spans {
				spans = append(spans, told)
			}
		}
		now := time.Now()
		if len(records) > 0 {
			m.sent(ctx, t, plan, SignalLogs, len(records), m.logsRequest(records, now))
		}
		if len(spans) > 0 {
			m.sent(ctx, t, plan, SignalTraces, len(spans), m.tracesRequest(spans))
		}
	}
}

// Sends one request of the signal and notes how it went
func (m *Monitoring) sent(ctx context.Context, t *transport, plan Plan, signal string, items int, request proto.Message) {
	target := plan.Targets[signal]
	refused, err := t.send(ctx, plan, target, request)
	m.noted(target, items, refused, err)
}

// Asks the collector whether it takes a request of each signal the settings send, by a request that carries nothing, once and without
// trying again: how each went
func (m *Monitoring) Reach(ctx context.Context) []Tried {
	plan := m.Plan()
	plan.Retry = 0
	t := m.transport()
	defer t.close()
	var out []Tried
	for _, signal := range Signals {
		target := plan.Targets[signal]
		tried := Tried{Signal: signal, Where: target.Shown, Protocol: target.Protocol}
		var request proto.Message
		switch {
		case signal == SignalMetrics && plan.Metrics:
			request, _ = m.metricsRequest(nil, false, sentTotals{}, time.Now())
		case signal == SignalLogs && (plan.Events || plan.Logs):
			request = m.logsRequest(nil, time.Now())
		case signal == SignalTraces && plan.Spans:
			request = m.tracesRequest(nil)
		}
		if request == nil {
			tried.Skipped, tried.Said = true, "Left out by the settings."
			out = append(out, tried)
			continue
		}
		began := time.Now()
		_, err := t.send(ctx, plan, target, request)
		tried.Took, tried.Went = time.Since(began), err == nil
		tried.Said = "Taken."
		if err != nil {
			tried.Said = err.Error()
		}
		out = append(out, tried)
	}
	return out
}

// What a test send of one signal came to
type Tried struct {
	Signal string
	// Where it went, as a user reads it, and by what protocol
	Where, Protocol string
	// The collector took it, otherwise why not. Or the settings leave the signal out, said in Skipped
	Went    bool
	Said    string
	Skipped bool
	// How long it took
	Took time.Duration
}

// Sends what the export would send now, once and without trying again, whether the export is on or not, as a user asks to see that the
// collector takes it: the measures as they stand, and a test event as a log record and as a span. Each signal the settings leave out is
// said as skipped
func (m *Monitoring) Test(ctx context.Context) []Tried {
	plan := m.Plan()
	plan.Retry = 0
	t := m.transport()
	defer t.close()
	m.Tell(Event{Name: Tested})
	test := Told{Name: Tested, Severity: Info, At: time.Now()}
	var out []Tried
	for _, signal := range Signals {
		target := plan.Targets[signal]
		tried := Tried{Signal: signal, Where: target.Shown, Protocol: target.Protocol}
		var request proto.Message
		items := 1
		switch signal {
		case SignalMetrics:
			if plan.Metrics {
				measures := m.Measure(ctx)
				request, _ = m.metricsRequest(measures, false, sentTotals{}, time.Now())
				items = 0
				for _, measure := range measures {
					items += len(measure.Points)
				}
			}
		case SignalLogs:
			if plan.Events || plan.Logs {
				request = m.logsRequest([]Told{test}, time.Now())
			}
		case SignalTraces:
			if plan.Spans {
				request = m.tracesRequest([]Told{test})
			}
		}
		if request == nil {
			tried.Skipped, tried.Said = true, "Left out by the settings."
			out = append(out, tried)
			continue
		}
		began := time.Now()
		refused, err := t.send(ctx, plan, target, request)
		tried.Took = time.Since(began)
		m.noted(target, items, refused, err)
		switch {
		case err != nil:
			tried.Said = err.Error()
		case refused > 0:
			tried.Went, tried.Said = true, fmt.Sprintf("Taken, though the collector refused %d of what it carried.", refused)
		default:
			tried.Went, tried.Said = true, "Taken."
		}
		out = append(out, tried)
	}
	return out
}
