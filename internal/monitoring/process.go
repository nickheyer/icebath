package monitoring

import (
	"context"
	runtimemetrics "runtime/metrics"
	"slices"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// osUsage stores OS-reported process resource metrics (-1 when unavailable).
type osUsage struct {
	// Current and peak resident set size in bytes.
	resident, peak int64
	// Open file, socket, and handle count.
	files int64
	// Total user and system CPU time in seconds.
	cpu float64
}

// usage reads process resource usage from pkg/proc.
func usage() osUsage {
	self := proc.ReadSelf()
	return osUsage{resident: self.Resident, peak: self.Peak, files: self.Files, cpu: self.CPU()}
}

// own provides built-in process and monitoring export metrics.
type own struct {
	monitoring *Monitoring
}

// runtimeNames lists Go runtime/metrics names sampled for process metrics.
var runtimeNames = []string{"/memory/classes/total:bytes", "/memory/classes/heap/objects:bytes", "/sched/goroutines:goroutines",
	"/gc/cycles/total:gc-cycles"}

// runtimeRead samples Go runtime metrics in runtimeNames order.
func runtimeRead() []float64 {
	samples := make([]runtimemetrics.Sample, len(runtimeNames))
	for i, name := range runtimeNames {
		samples[i].Name = name
	}
	runtimemetrics.Read(samples)
	out := make([]float64, len(samples))
	for i, sample := range samples {
		switch sample.Value.Kind() {
		case runtimemetrics.KindUint64:
			out[i] = float64(sample.Value.Uint64())
		case runtimemetrics.KindFloat64:
			out[i] = sample.Value.Float64()
		}
	}
	return out
}

// Supported OpenTelemetry export signal names.
const (
	SignalMetrics = "metrics"
	SignalLogs    = "logs"
	SignalTraces  = "traces"
)

// Signals lists all supported telemetry signal names.
var Signals = []string{SignalMetrics, SignalLogs, SignalTraces}

func (o own) Metrics() []Metric {
	m := o.monitoring
	runtimeOf := func(i int) func(ctx context.Context) []Point {
		return func(ctx context.Context) []Point {
			return []Point{{Value: Shared(ctx, "process.runtime", runtimeRead)[i]}}
		}
	}
	osOf := func(read func(osUsage) float64) func(ctx context.Context) []Point {
		return func(ctx context.Context) []Point {
			if value := read(Shared(ctx, "process.os", usage)); value >= 0 {
				return []Point{{Value: value}}
			}
			return nil
		}
	}
	signal := []Label{{Name: "signal", Values: Signals}}
	return append([]Metric{
		{Name: "icebath.process.uptime", About: "Process uptime in seconds", Unit: "s", Kind: Gauge,
			Read: func(context.Context) []Point { return []Point{{Value: time.Since(m.started).Seconds()}} }},
		{Name: "icebath.process.memory", About: "Total memory obtained from the OS by the Go runtime", Unit: "By", Kind: Gauge,
			Read: runtimeOf(0)},
		{Name: "icebath.process.memory.heap", About: "Heap memory used by live objects in this process", Unit: "By", Kind: Gauge,
			Read: runtimeOf(1)},
		{Name: "icebath.process.memory.resident", About: "Current resident memory for this process when supported", Unit: "By",
			Kind: Gauge, Read: osOf(func(u osUsage) float64 { return float64(u.resident) })},
		{Name: "icebath.process.memory.peak", About: "Peak resident memory for this process when supported",
			Unit: "By", Kind: Gauge, Read: osOf(func(u osUsage) float64 { return float64(u.peak) })},
		{Name: "icebath.process.goroutines", About: "Goroutines in this process", Unit: "{goroutine}", Kind: Gauge, Read: runtimeOf(2)},
		{Name: "icebath.process.open_files", About: "Open files, sockets, and handles for this process when supported",
			Unit: "{file}", Kind: Gauge, Read: osOf(func(u osUsage) float64 { return float64(u.files) })},
		{Name: "icebath.process.cpu", About: "Total CPU time used by this process", Unit: "s", Kind: Counter,
			Read: osOf(func(u osUsage) float64 { return u.cpu })},
		{Name: "icebath.process.gc", About: "Garbage collections in this process", Unit: "{cycle}", Kind: Counter, Read: runtimeOf(3)},
		{Name: "icebath.process.kind", About: "Process role: server or embedded", Unit: "1", Kind: Gauge,
			Labels: []Label{{Name: "kind", Values: []string{string(install.Server), string(install.Embedded)}}},
			Read: func(context.Context) []Point {
				return []Point{{Labels: map[string]string{"kind": string(m.Purpose())}, Value: 1}}
			}},
		{Name: "icebath.process.previous_exit", About: "Exit classification of the previous server process",
			Unit: "1", Kind: Gauge, Labels: []Label{{Name: "class", Values: logs.ExitClasses}},
			Read: func(context.Context) []Point {
				return []Point{{Labels: map[string]string{"class": logs.PreviousExit()}, Value: 1}}
			}},
		{Name: "icebath.computer.memory.pressure", About: "Host memory pressure level: ok, elevated, critical, or unknown",
			Unit: "1", Kind: Gauge, Labels: []Label{{Name: "level", Values: PressureLevels}},
			Read: func(context.Context) []Point {
				return []Point{{Labels: map[string]string{"level": hostPressure.read()}, Value: 1}}
			}},
		{Name: "icebath.monitoring.events.waiting", About: "Events waiting to be sent to the collector", Unit: "{event}", Kind: Gauge,
			Read: func(context.Context) []Point {
				waiting, _ := m.Queued()
				return []Point{{Value: float64(waiting)}}
			}},
		{Name: "icebath.monitoring.events.dropped", About: "Events dropped due to export queue overflow", Unit: "{event}", Kind: Counter,
			Read: func(context.Context) []Point {
				_, dropped := m.Queued()
				return []Point{{Value: float64(dropped)}}
			}},
		{Name: "icebath.monitoring.export.failures", About: "Failed collector export requests by signal", Unit: "{send}", Kind: Counter,
			Labels: signal, Read: func(context.Context) []Point {
				var out []Point
				for _, sent := range m.Sends() {
					out = append(out, Point{Labels: map[string]string{"signal": sent.Signal}, Value: float64(sent.Failures)})
				}
				return out
			}},
		{Name: "icebath.monitoring.export.age", About: "Seconds since the last successful export by signal", Unit: "s", Kind: Gauge,
			Labels: signal, Read: func(context.Context) []Point {
				var out []Point
				for _, sent := range m.Sends() {
					if !sent.Last.IsZero() {
						out = append(out, Point{Labels: map[string]string{"signal": sent.Signal}, Value: time.Since(sent.Last).Seconds()})
					}
				}
				return out
			}},
	}, slices.Concat(logMetrics(), computerMetrics())...)
}

// Built-in host lifecycle and test event names.
const (
	// Emitted when the monitoring service starts.
	Started = "icebath.process.started"
	// Emitted when the monitoring service begins shutting down.
	Stopping = "icebath.process.stopping"
	// Emitted when a user triggers a manual collector test.
	Tested = "icebath.monitoring.test"
)

func ownHappenings() []Happening {
	kind := []Label{{Name: "kind", Values: []string{string(install.Server), string(install.Embedded)}}}
	return append([]Happening{
		{Name: Started, About: "icebath process started", Severity: Info, Labels: kind},
		{Name: Stopping, About: "icebath process stopping", Severity: Info, Labels: kind},
		{Name: Tested, About: "User sent a test telemetry batch", Severity: Info},
	}, logHappenings()...)
}
