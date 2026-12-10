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

// batchSize is the maximum events sent per export request.
const batchSize = 512

// gather delays export briefly to batch burst events into one request.
const gather = 2 * time.Second

// flushTime bounds the final export flush during shutdown.
const flushTime = 5 * time.Second

// Run runs watchers and exports metrics and queued events until ctx is canceled, flushing pending data on shutdown.
func (m *Monitoring) Run(ctx context.Context) error {
	m.secret()
	// Reload the export plan on configuration changes rather than polling.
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
		// Only schedule a periodic timer when metric export is active.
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
			// Coalesce burst events before exporting.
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

// watching manages registered watcher goroutines based on active telemetry demand.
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

// watched reports whether any active export or scrape endpoint requires watchers.
func (m *Monitoring) watched(plan Plan) bool {
	return plan.On && (plan.Events || plan.Spans || plan.Logs || plan.Metrics) || m.config.GetBool(monitoringconfig.Scrape)
}

// watch runs a single Watcher and logs any panic without crashing the service.
func watch(ctx context.Context, watcher Watcher, tell func(Event)) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("watcher", fmt.Sprintf("%T", watcher)).Interface("panic", p).Msg("Monitoring watcher panicked")
		}
	}()
	watcher.Watch(ctx, tell)
}

// sendMetrics collects and exports current metrics, advancing delta baselines on success.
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

// sendEvents drains queued events in batches as OTLP log records and trace spans.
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

// sent exports one signal batch and records the delivery outcome.
func (m *Monitoring) sent(ctx context.Context, t *transport, plan Plan, signal string, items int, request proto.Message) {
	target := plan.Targets[signal]
	refused, err := t.send(ctx, plan, target, request)
	m.noted(target, items, refused, err)
}

// Reach probes collector connectivity for each enabled signal with an empty request.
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
			tried.Skipped, tried.Said = true, "Disabled in settings."
			out = append(out, tried)
			continue
		}
		began := time.Now()
		_, err := t.send(ctx, plan, target, request)
		tried.Took, tried.Went = time.Since(began), err == nil
		tried.Said = "Accepted."
		if err != nil {
			tried.Said = err.Error()
		}
		out = append(out, tried)
	}
	return out
}

// Tried records the result of probing or testing one export signal.
type Tried struct {
	Signal string
	// Redacted collector endpoint and transport protocol.
	Where, Protocol string
	// Delivery outcome: whether the collector accepted it, status detail, or skip flag.
	Went    bool
	Said    string
	Skipped bool
	// Request round-trip duration.
	Took time.Duration
}

// Test sends current metrics and a test event once to each enabled signal, returning per-signal results.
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
			tried.Skipped, tried.Said = true, "Disabled in settings."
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
			tried.Went, tried.Said = true, fmt.Sprintf("Accepted, though the collector rejected %d items.", refused)
		default:
			tried.Went, tried.Said = true, "Accepted."
		}
		out = append(out, tried)
	}
	return out
}
