package traces

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	colltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"

	"github.com/nickheyer/icebath/v2/internal/install"
)

// The SDK the spans say they come from, as alpha said it: Langfuse's ingestion reads the attributes of spans of this scope as its own
const (
	scopeName  = "langfuse-sdk"
	sdkName    = "python"
	sdkVersion = "4.15.2"
	// Version of Langfuse's ingestion the current SDK asks for, which shows a trace as it comes
	ingestionVersion = "4"
)

// Longest text Langfuse keeps of an attribute of the trace that every observation carries, past which alpha dropped it
const propagatedMost = 200

// Version of this build as a word, which the resource and the agent of requests name
func build() string {
	if fields := strings.Fields(install.Running().Shown()); len(fields) > 0 {
		return strings.TrimPrefix(fields[0], "v")
	}
	return "dev"
}

// One attribute of text
func text(key, value string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}}}
}

// One attribute of a whole number
func whole(key string, value int64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: value}}}
}

// One attribute of a number
func number(key string, value float64) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: value}}}
}

// One attribute of true or false
func flag(key string, value bool) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: value}}}
}

// One attribute of a list of texts
func texts(key string, values []string) *commonpb.KeyValue {
	list := &commonpb.ArrayValue{}
	for _, value := range values {
		list.Values = append(list.Values, &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: value}})
	}
	return &commonpb.KeyValue{Key: key, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: list}}}
}

// A value as the JSON Langfuse reads from an attribute, text as it is, as the SDK writes them
func serialized(value any) string {
	if text, ok := value.(string); ok {
		return text
	}
	var out bytes.Buffer
	write := json.NewEncoder(&out)
	write.SetEscapeHTML(false)
	if err := write.Encode(value); err != nil {
		return fmt.Sprintf(`"<not serializable value of type %T>"`, value)
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// An attribute of a value of metadata as alpha flattened them: text and whole numbers as they are, true or false, a number, anything else
// as its JSON
func attribute(key string, value any) *commonpb.KeyValue {
	switch value := value.(type) {
	case string:
		return text(key, value)
	case bool:
		return flag(key, value)
	case int:
		return whole(key, int64(value))
	case int32:
		return whole(key, int64(value))
	case int64:
		return whole(key, value)
	case float64:
		return number(key, value)
	case json.Number:
		if n, err := value.Int64(); err == nil {
			return whole(key, n)
		}
		if f, err := value.Float64(); err == nil {
			return number(key, f)
		}
	}
	return text(key, serialized(value))
}

// Instant as OTLP counts it, nanoseconds since 1970
func nanos(at time.Time) uint64 {
	if at.IsZero() {
		return 0
	}
	return uint64(at.UnixNano())
}

// Instant as the SDK writes a time into an attribute: the JSON of its ISO form in UTC
func instant(at time.Time) string {
	return serialized(at.UTC().Format("2006-01-02T15:04:05.000000Z"))
}

// The span of an observation, with what the trace says of itself as the observation was taken from the queue, its content made ready to
// leave by the capturer
func (c *capturer) spanOf(o *observation, tr trace, target Target) *tracepb.Span {
	c.trace, c.span = hex.EncodeToString(tr.id[:]), hex.EncodeToString(o.id[:])
	var attributes []*commonpb.KeyValue
	if tr.user != "" && utf8.RuneCountInString(tr.user) <= propagatedMost {
		attributes = append(attributes, text("user.id", tr.user))
	}
	if tr.session != "" && utf8.RuneCountInString(tr.session) <= propagatedMost {
		attributes = append(attributes, text("session.id", tr.session))
	}
	for _, key := range slices.Sorted(maps.Keys(tr.metadata)) {
		if value := tr.metadata[key]; utf8.RuneCountInString(value) <= propagatedMost {
			attributes = append(attributes, text("langfuse.trace.metadata."+key, value))
		}
	}
	var tags []string
	for _, tag := range tr.tags {
		if utf8.RuneCountInString(tag) <= propagatedMost {
			tags = append(tags, tag)
		}
	}
	if len(tags) > 0 {
		attributes = append(attributes, texts("langfuse.trace.tags", tags))
	}
	attributes = append(attributes, text("langfuse.trace.name", tr.name))
	if o.root {
		attributes = append(attributes, flag("langfuse.internal.is_app_root", true), flag("langfuse.internal.as_root", true))
	}
	attributes = append(attributes, text("langfuse.observation.type", o.kind))
	if target.Environment != "" {
		attributes = append(attributes, text("langfuse.environment", target.Environment))
	}
	if target.Release != "" {
		attributes = append(attributes, text("langfuse.release", target.Release))
	}
	if o.level != "" {
		attributes = append(attributes, text("langfuse.observation.level", o.level))
	}
	if o.status != "" {
		attributes = append(attributes, text("langfuse.observation.status_message", o.status))
	}
	if o.input != nil {
		attributes = append(attributes, text("langfuse.observation.input", serialized(c.value(o.input, "input"))))
	}
	if o.output != nil {
		attributes = append(attributes, text("langfuse.observation.output", serialized(c.value(o.output, "output"))))
	}
	for _, key := range slices.Sorted(maps.Keys(o.metadata)) {
		if value := o.metadata[key]; value != nil {
			attributes = append(attributes, attribute("langfuse.observation.metadata."+key, c.value(value, "metadata")))
		}
	}
	if o.kind == "generation" {
		if o.model != "" {
			attributes = append(attributes, text("langfuse.observation.model.name", o.model))
		}
		if len(o.parameters) > 0 {
			attributes = append(attributes, text("langfuse.observation.model.parameters", serialized(c.value(o.parameters, "metadata"))))
		}
		if len(o.usage) > 0 {
			attributes = append(attributes, text("langfuse.observation.usage_details", serialized(o.usage)))
		}
		if len(o.cost) > 0 {
			attributes = append(attributes, text("langfuse.observation.cost_details", serialized(o.cost)))
		}
		if !o.first.IsZero() {
			attributes = append(attributes, text("langfuse.observation.completion_start_time", instant(o.first)))
		}
	}
	if o.root {
		if tr.input != nil {
			attributes = append(attributes, text("langfuse.trace.input", serialized(c.value(tr.input, "input"))))
		}
		if tr.output != nil {
			attributes = append(attributes, text("langfuse.trace.output", serialized(c.value(tr.output, "output"))))
		}
	}
	span := &tracepb.Span{TraceId: append([]byte(nil), tr.id[:]...), SpanId: append([]byte(nil), o.id[:]...), Name: o.name,
		Kind: tracepb.Span_SPAN_KIND_INTERNAL, StartTimeUnixNano: nanos(o.start), EndTimeUnixNano: nanos(o.end), Attributes: attributes}
	if o.parent != [8]byte{} {
		span.ParentSpanId = append([]byte(nil), o.parent[:]...)
	}
	if o.level == "ERROR" {
		span.Status = &tracepb.Status{Code: tracepb.Status_STATUS_CODE_ERROR, Message: o.status}
	}
	return span
}

// What every span of a profile's requests says of where it comes from: the service, OpenTelemetry's resource attributes of the profile's
// variables, the environment and the release
func resourceOf(target Target) *resourcepb.Resource {
	attributes := []*commonpb.KeyValue{text("service.name", target.Service), text("telemetry.sdk.language", "go"),
		text("telemetry.sdk.name", "icebath"), text("telemetry.sdk.version", build())}
	for _, pair := range target.Resource {
		attributes = append(attributes, text(pair[0], pair[1]))
	}
	if target.Environment != "" {
		attributes = append(attributes, text("langfuse.environment", target.Environment))
	}
	if target.Release != "" {
		attributes = append(attributes, text("langfuse.release", target.Release))
	}
	return &resourcepb.Resource{Attributes: attributes}
}

// The spans as one request to Langfuse's ingestion, under the scope of the SDK with the project's public key
func request(target Target, spans []*tracepb.Span) *colltrace.ExportTraceServiceRequest {
	scope := &commonpb.InstrumentationScope{Name: scopeName, Version: sdkVersion, Attributes: []*commonpb.KeyValue{text("public_key", target.Public)}}
	return &colltrace.ExportTraceServiceRequest{ResourceSpans: []*tracepb.ResourceSpans{{Resource: resourceOf(target),
		ScopeSpans: []*tracepb.ScopeSpans{{Scope: scope, Spans: spans}}}}}
}
