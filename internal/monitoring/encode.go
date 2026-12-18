package monitoring

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strings"
	"sync"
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

// scope is the OTLP instrumentation scope name.
const scope = "icebath.monitoring"

// resource builds the OTLP Resource attributes describing this process.
func (m *Monitoring) resource() *resourcepb.Resource {
	attributes, _ := m.Resource()
	out := &resourcepb.Resource{}
	for _, attribute := range attributes {
		out.Attributes = append(out.Attributes, text(attribute.Key, attribute.Value))
	}
	return out
}

// instrumentation returns the OTLP InstrumentationScope for this build.
func instrumentation() *commonpb.InstrumentationScope {
	return &commonpb.InstrumentationScope{Name: scope, Version: release()}
}

// text creates a string OTLP KeyValue attribute.
func text(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

// number creates a float64 OTLP KeyValue attribute.
func number(key string, value float64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: value}}}
}

// Leaving returns the exported label value, hashing opaque user-defined values.
func (m *Monitoring) Leaving(label Pair) string {
	if label.Opaque {
		return m.Opaque(label.Value)
	}
	return label.Value
}

// attributes converts label pairs into OTLP KeyValue attributes.
func (m *Monitoring) attributes(labels []Pair, prefix string) []*commonpb.KeyValue {
	out := make([]*commonpb.KeyValue, 0, len(labels))
	for _, label := range labels {
		out = append(out, text(prefix+label.Name, m.Leaving(label)))
	}
	return out
}

// nanos converts a timestamp to OTLP Unix nanoseconds.
func nanos(t time.Time) uint64 {
	if t.IsZero() {
		return 0
	}
	return uint64(t.UnixNano())
}

// sentTotals tracks the last exported cumulative sample per metric and label set for delta computation.
type sentTotals struct {
	at     time.Time
	totals map[string]Sample
}

// metricsRequest encodes measures into an OTLP metrics request and returns the snapshot for subsequent delta exports.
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

// severity maps an event Severity to its OTLP severity number and label.
func severity(s Severity) (logspb.SeverityNumber, string) {
	switch s {
	case Warning:
		return logspb.SeverityNumber_SEVERITY_NUMBER_WARN, "WARN"
	case Error:
		return logspb.SeverityNumber_SEVERITY_NUMBER_ERROR, "ERROR"
	}
	return logspb.SeverityNumber_SEVERITY_NUMBER_INFO, "INFO"
}

// said converts an event's cause, labels, and numeric values into prefixed OTLP attributes.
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

// logsRequest encodes events into an OTLP log export request.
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

// tracesRequest encodes events as zero-duration OTLP spans in individual traces.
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

// random returns n random bytes for trace or span IDs.
func random(n int) []byte {
	out := make([]byte, n)
	rand.Read(out)
	return out
}

// encoded serializes an OTLP request as protobuf or OTLP JSON with numeric enums and hex trace/span IDs.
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

// idFields lists OTLP JSON fields encoded as hex rather than protobuf base64.
var idFields = sync.OnceValue(func() map[string]bool { return map[string]bool{"traceId": true, "spanId": true, "parentSpanId": true} })

// hexIDs converts base64 trace/span ID fields in OTLP JSON to lowercase hex.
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
			ids := idFields()
			for key, value := range node {
				if text, ok := value.(string); ok && ids[key] {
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
