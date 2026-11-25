package monitoring

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	colllogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	colltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Scope every signal is sent under, as the collector names what made it
const scope = "icebath.monitoring"

// What every request says of the process, as OTLP carries it
func (m *Monitoring) resource() *resourcepb.Resource {
	attributes, _ := m.Resource()
	out := &resourcepb.Resource{}
	for _, attribute := range attributes {
		out.Attributes = append(out.Attributes, text(attribute.Key, attribute.Value))
	}
	return out
}

// The scope of every signal, with the version of this build
func instrumentation() *commonpb.InstrumentationScope {
	return &commonpb.InstrumentationScope{Name: scope, Version: release()}
}

// One attribute of text
func text(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

// One attribute of a number
func number(key string, value float64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: value}}}
}

// The value of a label as it leaves this computer: the id of what a person named, the word of the code as it is
func (m *Monitoring) Leaving(label Pair) string {
	if label.Opaque {
		return m.Opaque(label.Value)
	}
	return label.Value
}

// The labels of a point as attributes, each as it leaves this computer
func (m *Monitoring) attributes(labels []Pair, prefix string) []*commonpb.KeyValue {
	out := make([]*commonpb.KeyValue, 0, len(labels))
	for _, label := range labels {
		out = append(out, text(prefix+label.Name, m.Leaving(label)))
	}
	return out
}

// Time as OTLP counts it, nanoseconds since 1970
func nanos(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano())
}

// What the last send of the measures that the collector took said of each total, by measure and labels, so a send of what changed since
// says the difference
type sentTotals struct {
	at     time.Time
	totals map[string]Sample
}

// The measures as one request: gauges as they stand, totals and histograms as they stand since the process started or, for delta, as
// what changed since the send of last; the totals the request says, for the next send of delta once this one went
func (m *Monitoring) metricsRequest(measures []Measure, delta bool, last sentTotals, now time.Time) (*collmetrics.ExportMetricsServiceRequest,
	sentTotals) {
	start := m.started
	temporality := metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE
	if delta {
		temporality = metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA
		if !last.at.IsZero() {
			start = last.at
		}
	}
	next := sentTotals{at: now, totals: map[string]Sample{}}
	var metrics []*metricspb.Metric
	for _, measure := range measures {
		if len(measure.Points) == 0 {
			continue
		}
		metric := &metricspb.Metric{Name: measure.Name, Description: measure.About, Unit: measure.Unit}
		switch measure.Kind {
		case Gauge:
			gauge := &metricspb.Gauge{}
			for _, sample := range measure.Points {
				gauge.DataPoints = append(gauge.DataPoints, &metricspb.NumberDataPoint{Attributes: m.attributes(sample.Labels, ""),
					TimeUnixNano: nanos(now), Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: sample.Value}})
			}
			metric.Data = &metricspb.Metric_Gauge{Gauge: gauge}
		case Counter:
			sum := &metricspb.Sum{AggregationTemporality: temporality, IsMonotonic: true}
			for _, sample := range measure.Points {
				key := measure.Name + "\x00" + joined(sample.Labels)
				next.totals[key] = sample
				value := sample.Value
				if before, ok := last.totals[key]; delta && ok && before.Value <= value {
					value -= before.Value
				}
				sum.DataPoints = append(sum.DataPoints, &metricspb.NumberDataPoint{Attributes: m.attributes(sample.Labels, ""),
					StartTimeUnixNano: nanos(start), TimeUnixNano: nanos(now), Value: &metricspb.NumberDataPoint_AsDouble{AsDouble: value}})
			}
			metric.Data = &metricspb.Metric_Sum{Sum: sum}
		case Histogram:
			histogram := &metricspb.Histogram{AggregationTemporality: temporality}
			for _, sample := range measure.Points {
				key := measure.Name + "\x00" + joined(sample.Labels)
				next.totals[key] = sample
				buckets, count, total := sample.Buckets, sample.Value, sample.Sum
				point := &metricspb.HistogramDataPoint{Attributes: m.attributes(sample.Labels, ""), StartTimeUnixNano: nanos(start),
					TimeUnixNano: nanos(now), ExplicitBounds: sample.Bounds}
				if before, ok := last.totals[key]; delta && ok && before.Value <= count && len(before.Buckets) == len(buckets) {
					buckets = make([]uint64, len(sample.Buckets))
					for i := range buckets {
						buckets[i] = sample.Buckets[i] - min(before.Buckets[i], sample.Buckets[i])
					}
					count, total = count-before.Value, total-before.Sum
				} else {
					point.Min, point.Max = &sample.Low, &sample.Top
				}
				point.BucketCounts, point.Count, point.Sum = buckets, uint64(count), &total
				histogram.DataPoints = append(histogram.DataPoints, point)
			}
			metric.Data = &metricspb.Metric_Histogram{Histogram: histogram}
		}
		metrics = append(metrics, metric)
	}
	return &collmetrics.ExportMetricsServiceRequest{ResourceMetrics: []*metricspb.ResourceMetrics{{Resource: m.resource(),
		ScopeMetrics: []*metricspb.ScopeMetrics{{Scope: instrumentation(), Metrics: metrics}}}}}, next
}

// Severity of an event as OTLP numbers and names it
func severity(s Severity) (logspb.SeverityNumber, string) {
	switch s {
	case Warning:
		return logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "WARN"
	case Error:
		return logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR"
	}
	return logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO"
}

// What an event says as attributes: its cause, its labels and its numbers, each named with icebath first
func (m *Monitoring) said(told Told) []*commonpb.KeyValue {
	var out []*commonpb.KeyValue
	if told.Cause != "" {
		out = append(out, text("icebath."+CauseLabel, string(told.Cause)))
	}
	out = append(out, m.attributes(told.Labels, "icebath.")...)
	for _, n := range told.Values {
		out = append(out, number("icebath."+n.Name, n.Value))
	}
	return out
}

// The events as one request of log records: each named by its kind, its body the name, at its severity
func (m *Monitoring) logsRequest(events []Told, now time.Time) *colllogs.ExportLogsServiceRequest {
	records := make([]*logspb.LogRecord, 0, len(events))
	for _, told := range events {
		level, named := severity(told.Severity)
		records = append(records, &logspb.LogRecord{TimeUnixNano: nanos(told.At), ObservedTimeUnixNano: nanos(now), SeverityNumber: level,
			SeverityText: named, Body: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: told.Name}}, EventName: told.Name,
			Attributes: m.said(told)})
	}
	return &colllogs.ExportLogsServiceRequest{ResourceLogs: []*logspb.ResourceLogs{{Resource: m.resource(),
		ScopeLogs: []*logspb.ScopeLogs{{Scope: instrumentation(), LogRecords: records}}}}}
}

// The events as one request of spans, as alpha sent them: each a span of no length of its own trace, an error for an event of errors
func (m *Monitoring) tracesRequest(events []Told) *colltrace.ExportTraceServiceRequest {
	spans := make([]*tracepb.Span, 0, len(events))
	for _, told := range events {
		span := &tracepb.Span{TraceId: random(16), SpanId: random(8), Name: told.Name, Kind: tracepb.Span_SPAN_KIND_INTERNAL,
			StartTimeUnixNano: nanos(told.At), EndTimeUnixNano: nanos(told.At), Attributes: m.said(told)}
		if told.Severity == Error {
			span.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR}
		}
		spans = append(spans, span)
	}
	return &colltrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{Resource: m.resource(),
		ScopeSpans: []*tracepb.ScopeSpans{{Scope: instrumentation(), Spans: spans}}}}}
}

// Random bytes of the length, as an id of a trace or a span
func random(n int) []byte {
	out := make([]byte, n)
	rand.Read(out)
	return out
}

// The request as its body goes over HTTP: protobuf, or JSON as OTLP writes it, enums as numbers and the ids of traces and spans in hex
func encoded(request proto.Message, asJSON bool) ([]byte, error) {
	if !asJSON {
		return proto.Marshal(request)
	}
	body, err := protojson.MarshalOptions{UseEnumNumbers: true}.Marshal(request)
	if err != nil {
		return nil, err
	}
	return hexIDs(body)
}

// Names of the fields of OTLP JSON that hold ids, which it writes in hex where protobuf's JSON writes bytes in base64
var idFields = map[string]bool{"traceId": true, "spanId": true, "parentSpanId": true}

// The JSON with every id field written in hex
func hexIDs(body []byte) ([]byte, error) {
	if !bytes.Contains(body, []byte(`"traceId"`)) && !bytes.Contains(body, []byte(`"spanId"`)) {
		return body, nil
	}
	read := json.NewDecoder(bytes.NewReader(body))
	read.UseNumber()
	var tree any
	if err := read.Decode(&tree); err != nil {
		return nil, err
	}
	var walk func(node any)
	walk = func(node any) {
		switch node := node.(type) {
		case map[string]any:
			for key, value := range node {
				if text, ok := value.(string); ok && idFields[key] {
					if raw, err := base64.StdEncoding.DecodeString(text); err == nil {
						node[key] = strings.ToLower(hex.EncodeToString(raw))
					}
					continue
				}
				walk(value)
			}
		case []any:
			for _, item := range node {
				walk(item)
			}
		}
	}
	walk(tree)
	return json.Marshal(tree)
}
