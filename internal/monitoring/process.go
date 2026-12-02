package monitoring

import (
	"context"
	runtimemetrics "runtime/metrics"
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// What the system says of this process; -1 for what it does not say here
type osUsage struct {
	// Memory resident now, and the most it ever was, in bytes
	resident, peak int64
	// Files, sockets and other handles open
	files int64
	// Seconds of processor time it took, its own and the system's for it
	cpu float64
}

// What the system says of this process, as the one reading of it in pkg/proc has it
func usage() osUsage {
	self := proc.ReadSelf()
	return osUsage{resident: self.Resident, peak: self.Peak, files: self.Files, cpu: self.CPU()}
}

// The host's own measures: the process itself and the export
type own struct {
	monitoring *Monitoring
}

// What the Go runtime says of this process, by the names it reads them by
var runtimeNames = []string{"/memory/classes/total:bytes", "/memory/classes/heap/objects:bytes", "/sched/goroutines:goroutines",
	"/gc/cycles/total:gc-cycles"}

// The values of the runtime's names, in their order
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

// Signals the export sends, as the collector names them
const (
	SignalMetrics = "metrics"
	SignalLogs    = "logs"
	SignalTraces  = "traces"
)

// The signals in the order they are listed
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
		{Name: "icebath.process.uptime", About: "How long this process has run", Unit: "s", Kind: Gauge,
			Read: func(context.Context) []Point { return []Point{{Value: time.Since(m.started).Seconds()}} }},
		{Name: "icebath.process.memory", About: "Memory the Go runtime of this process holds from the system", Unit: "By", Kind: Gauge,
			Read: runtimeOf(0)},
		{Name: "icebath.process.memory.heap", About: "Memory the live objects of this process take", Unit: "By", Kind: Gauge,
			Read: runtimeOf(1)},
		{Name: "icebath.process.memory.resident", About: "Memory of this process resident now, where the system says it", Unit: "By",
			Kind: Gauge, Read: osOf(func(u osUsage) float64 { return float64(u.resident) })},
		{Name: "icebath.process.memory.peak", About: "The most memory of this process was ever resident, where the system says it",
			Unit: "By", Kind: Gauge, Read: osOf(func(u osUsage) float64 { return float64(u.peak) })},
		{Name: "icebath.process.goroutines", About: "Goroutines of this process", Unit: "{goroutine}", Kind: Gauge, Read: runtimeOf(2)},
		{Name: "icebath.process.open_files", About: "Files, sockets and handles this process has open, where the system says it",
			Unit: "{file}", Kind: Gauge, Read: osOf(func(u osUsage) float64 { return float64(u.files) })},
		{Name: "icebath.process.cpu", About: "Processor time this process took", Unit: "s", Kind: Counter,
			Read: osOf(func(u osUsage) float64 { return u.cpu })},
		{Name: "icebath.process.gc", About: "Garbage collections of this process", Unit: "{cycle}", Kind: Counter, Read: runtimeOf(3)},
		{Name: "icebath.process.kind", About: "What this process is, the server or a window", Unit: "1", Kind: Gauge,
			Labels: []Label{{Name: "kind", Values: []string{string(install.Server), string(install.Window)}}},
			Read: func(context.Context) []Point {
				return []Point{{Labels: map[string]string{"kind": string(m.Purpose())}, Value: 1}}
			}},
		{Name: "icebath.monitoring.events.waiting", About: "Events waiting to be sent to the collector", Unit: "{event}", Kind: Gauge,
			Read: func(context.Context) []Point {
				waiting, _ := m.Queued()
				return []Point{{Value: float64(waiting)}}
			}},
		{Name: "icebath.monitoring.events.dropped", About: "Events dropped unsent as too many waited", Unit: "{event}", Kind: Counter,
			Read: func(context.Context) []Point {
				_, dropped := m.Queued()
				return []Point{{Value: float64(dropped)}}
			}},
		{Name: "icebath.monitoring.export.failures", About: "Sends to the collector that failed, by signal", Unit: "{send}", Kind: Counter,
			Labels: signal, Read: func(context.Context) []Point {
				var out []Point
				for _, sent := range m.Sends() {
					out = append(out, Point{Labels: map[string]string{"signal": sent.Signal}, Value: float64(sent.Failures)})
				}
				return out
			}},
		{Name: "icebath.monitoring.export.age", About: "Time since the collector last took a send, by signal", Unit: "s", Kind: Gauge,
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

// Kinds of event the host tells of itself
const (
	// This process began to keep its measures and send them
	Started = "icebath.process.started"
	// This process is stopping
	Stopping = "icebath.process.stopping"
	// A person sent a test to the collector
	Tested = "icebath.monitoring.test"
)

func ownHappenings() []Happening {
	kind := []Label{{Name: "kind", Values: []string{string(install.Server), string(install.Window)}}}
	return append([]Happening{
		{Name: Started, About: "This process of icebath started", Severity: Info, Labels: kind},
		{Name: Stopping, About: "This process of icebath is stopping", Severity: Info, Labels: kind},
		{Name: Tested, About: "A person sent a test to the collector", Severity: Info},
	}, logHappenings()...)
}
