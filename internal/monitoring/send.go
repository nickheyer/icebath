package monitoring

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	colllogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	collmetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	colltrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	rpcstatus "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	grpcgzip "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/metadata"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Send tracks delivery status and counters for one exported signal.
type Send struct {
	Signal string
	// Redacted collector endpoint and protocol name.
	Where, Protocol string
	// Timestamps of the last successful export and most recent attempt.
	Last, Tried time.Time
	// Error message from the last failed attempt; cleared on success.
	Failure string
	// Cumulative send failure and item delivery counters since process start.
	Failures            int
	Sent, Refused, Lost int64
}

// Sends returns delivery status for each attempted signal in signal order.
func (m *Monitoring) Sends() []Send {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Send
	for _, signal := range Signals {
		if sent, ok := m.signals[signal]; ok {
			out = append(out, *sent)
		}
	}
	return out
}

// noted updates signal delivery stats and logs failure transitions or recovery.
func (m *Monitoring) noted(target Target, items int, refused int64, err error) {
	now := time.Now()
	m.mu.Lock()
	sent, ok := m.signals[target.Signal]
	if !ok {
		sent = &Send{Signal: target.Signal}
		m.signals[target.Signal] = sent
	}
	was := sent.Failure
	sent.Where, sent.Protocol, sent.Tried = target.Shown, target.Protocol, now
	if err == nil {
		sent.Last, sent.Failure = now, ""
		sent.Sent += max(int64(items)-refused, 0)
		sent.Refused += refused
	} else {
		sent.Failures++
		sent.Failure = err.Error()
		sent.Lost += int64(items)
	}
	failure := sent.Failure
	m.mu.Unlock()
	switch {
	case err != nil && failure != was:
		log.Warn().Str("signal", target.Signal).Str("collector", target.Shown).Str("problem", failure).
			Msg("Collector rejected telemetry export")
	case err == nil && was != "":
		log.Info().Str("signal", target.Signal).Str("collector", target.Shown).Msg("Collector export recovered")
	}
}

// failure describes a failed export attempt, whether it is retryable, and any server-requested delay.
type failure struct {
	err   error
	retry bool
	after time.Duration
}

// answerRead caps collector response body reads in bytes.
const answerRead = 64 << 10

// longestWait caps exponential backoff between retries.
const longestWait = 30 * time.Second

// transport manages HTTP clients and pooled gRPC connections for telemetry export.
type transport struct {
	env   httpx.Env
	mu    sync.Mutex
	conns map[string]*grpc.ClientConn
}

// transport creates a transport using the configured environment lookup.
func (m *Monitoring) transport() *transport {
	return &transport{env: m.config.Getenv, conns: map[string]*grpc.ClientConn{}}
}

// close closes all cached gRPC client connections.
func (t *transport) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, conn := range t.conns {
		conn.Close()
		delete(t.conns, key)
	}
}

// send delivers a request with retries and backoff for transient errors within plan.Retry.
func (t *transport) send(ctx context.Context, plan Plan, target Target, request proto.Message) (int64, error) {
	deadline := time.Now().Add(plan.Retry)
	wait := time.Second
	for {
		refused, fail := t.once(ctx, plan.Timeout, target, request)
		if fail == nil {
			return refused, nil
		}
		if !fail.retry || ctx.Err() != nil {
			return 0, fail.err
		}
		pause := fail.after
		if pause == 0 {
			// Jitter the wait by +-12.5% to avoid synchronized retries.
			pause = wait - wait/8 + time.Duration(rand.Int64N(int64(wait/4)+1))
			wait = min(wait*2, longestWait)
		}
		if time.Now().Add(pause).After(deadline) {
			if plan.Retry > 0 {
				return 0, fmt.Errorf("%s Retried for %s.", strings.TrimSuffix(fail.err.Error(), "."), strs.Span(plan.Retry))
			}
			return 0, fail.err
		}
		timer := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, fail.err
		case <-timer.C:
		}
	}
}

// once executes a single export attempt bounded by limit.
func (t *transport) once(ctx context.Context, limit time.Duration, target Target, request proto.Message) (int64, *failure) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if target.Protocol == monitoringconfig.GRPC {
		return t.called(ctx, target, request)
	}
	return t.posted(ctx, target, request)
}

// posted sends an OTLP HTTP request (protobuf or JSON, optionally gzip-compressed) without following cross-origin or method-changing redirects.
func (t *transport) posted(ctx context.Context, target Target, request proto.Message) (int64, *failure) {
	asJSON := target.Protocol == monitoringconfig.JSON
	body, err := encoded(request, asJSON)
	if err != nil {
		return 0, &failure{err: fmt.Errorf("Failed to encode request body: %v.", err)}
	}
	if target.Compression == monitoringconfig.Gzip {
		var packed bytes.Buffer
		writer := gzip.NewWriter(&packed)
		writer.Write(body)
		writer.Close()
		body = packed.Bytes()
	}
	post, err := http.NewRequestWithContext(ctx, http.MethodPost, target.Address, bytes.NewReader(body))
	if err != nil {
		return 0, &failure{err: fmt.Errorf("Invalid collector URL %s.", target.Shown)}
	}
	post.Header.Set("Content-Type", "application/x-protobuf")
	if asJSON {
		post.Header.Set("Content-Type", "application/json")
	}
	if target.Compression == monitoringconfig.Gzip {
		post.Header.Set("Content-Encoding", "gzip")
	}
	post.Header.Set("User-Agent", "icebath/"+release())
	for name, value := range target.Headers {
		post.Header.Set(name, value)
	}
	client := t.client(target)
	if target.TLS != nil {
		// Close idle connections on per-target TLS transports after each attempt.
		defer client.CloseIdleConnections()
	}
	answer, err := client.Do(post)
	if err != nil {
		timedOut := errors.Is(err, context.DeadlineExceeded)
		if timedOut {
			return 0, &failure{err: fmt.Errorf("Timed out waiting for collector at %s.", target.Shown), retry: true}
		}
		return 0, &failure{err: fmt.Errorf("Cannot reach collector at %s: %v.", target.Shown, httpx.Unaddressed(err)), retry: true}
	}
	defer answer.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(answer.Body, answerRead))
	if answer.StatusCode >= 200 && answer.StatusCode < 300 {
		return refusedOf(target.Signal, data, asJSON || strings.Contains(answer.Header.Get("Content-Type"), "json")), nil
	}
	fail := &failure{err: fmt.Errorf("Collector at %s returned %s.", target.Shown, answered(answer, data))}
	if moved, err := answer.Location(); err == nil && answer.StatusCode < 400 {
		shown := (&url.URL{Scheme: moved.Scheme, Host: moved.Host, Path: moved.Path}).String()
		fail.err = fmt.Errorf("Collector at %s returned %s redirecting to %s (not followed). Update the collector endpoint to %s if it moved.", target.Shown, answer.Status, shown, shown)
	}
	switch answer.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		fail.retry = true
		fail.after, _ = httpx.RetryAfter(answer.Header.Get("Retry-After"))
	}
	return 0, fail
}

// client builds an HTTP client with environment proxy/CAs, target TLS config, and redirect policy.
func (t *transport) client(target Target) *http.Client {
	if target.TLS == nil {
		return &http.Client{Transport: httpx.Transport(t.env), CheckRedirect: follow}
	}
	given := target.TLS.Clone()
	if given.RootCAs == nil {
		given.RootCAs = httpx.Pool(t.env)
	}
	custom := httpx.Transport(t.env).Clone()
	custom.TLSClientConfig = given
	return &http.Client{Transport: custom, CheckRedirect: follow}
}

// follow blocks method-changing redirects (301/302/303) that would drop POST bodies and delegates 307/308 checks to httpx.Redirect.
func follow(next *http.Request, via []*http.Request) error {
	if next.Method != via[0].Method {
		return http.ErrUseLastResponse
	}
	return httpx.Redirect(next, via)
}

// answered formats the HTTP status and any OTLP or JSON error message from the response.
func answered(answer *http.Response, data []byte) string {
	said := answer.Status
	status := &rpcstatus.Status{}
	message := ""
	switch {
	case strings.Contains(answer.Header.Get("Content-Type"), "json"):
		if protojson.Unmarshal(data, status) == nil {
			message = status.GetMessage()
		} else {
			var body any
			if json.Unmarshal(data, &body) == nil {
				message = httpx.Message(body)
			}
		}
	case proto.Unmarshal(data, status) == nil:
		message = status.GetMessage()
	}
	if message = strings.TrimSpace(message); message != "" {
		said += ": " + strs.Line(message)
	}
	return said
}

// refusedOf extracts the partial rejection count from an OTLP HTTP response.
func refusedOf(signal string, data []byte, asJSON bool) int64 {
	if len(data) == 0 {
		return 0
	}
	read := func(message proto.Message) bool {
		if asJSON {
			return protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(data, message) == nil
		}
		return proto.Unmarshal(data, message) == nil
	}
	switch signal {
	case SignalMetrics:
		answer := &collmetrics.ExportMetricsServiceResponse{}
		if read(answer) {
			return answer.GetPartialSuccess().GetRejectedDataPoints()
		}
	case SignalLogs:
		answer := &colllogs.ExportLogsServiceResponse{}
		if read(answer) {
			return answer.GetPartialSuccess().GetRejectedLogRecords()
		}
	case SignalTraces:
		answer := &colltrace.ExportTraceServiceResponse{}
		if read(answer) {
			return answer.GetPartialSuccess().GetRejectedSpans()
		}
	}
	return 0
}

// retried lists retryable gRPC status codes; ResourceExhausted is retried only with RetryInfo.
var retried = []codes.Code{codes.Canceled, codes.DeadlineExceeded, codes.Aborted, codes.OutOfRange, codes.Unavailable, codes.DataLoss}

// called sends the request over gRPC on the connection for its target.
func (t *transport) called(ctx context.Context, target Target, request proto.Message) (int64, *failure) {
	conn, err := t.dial(target)
	if err != nil {
		return 0, &failure{err: fmt.Errorf("Cannot reach collector at %s: %v.", target.Shown, err)}
	}
	if len(target.Headers) > 0 {
		pairs := metadata.MD{}
		for name, value := range target.Headers {
			pairs.Set(strings.ToLower(name), value)
		}
		ctx = metadata.NewOutgoingContext(ctx, pairs)
	}
	var options []grpc.CallOption
	if target.Compression == monitoringconfig.Gzip {
		options = append(options, grpc.UseCompressor(grpcgzip.Name))
	}
	var refused int64
	switch request := request.(type) {
	case *collmetrics.ExportMetricsServiceRequest:
		var answer *collmetrics.ExportMetricsServiceResponse
		if answer, err = collmetrics.NewMetricsServiceClient(conn).Export(ctx, request, options...); err == nil {
			refused = answer.GetPartialSuccess().GetRejectedDataPoints()
		}
	case *colllogs.ExportLogsServiceRequest:
		var answer *colllogs.ExportLogsServiceResponse
		if answer, err = colllogs.NewLogsServiceClient(conn).Export(ctx, request, options...); err == nil {
			refused = answer.GetPartialSuccess().GetRejectedLogRecords()
		}
	case *colltrace.ExportTraceServiceRequest:
		var answer *colltrace.ExportTraceServiceResponse
		if answer, err = colltrace.NewTraceServiceClient(conn).Export(ctx, request, options...); err == nil {
			refused = answer.GetPartialSuccess().GetRejectedSpans()
		}
	}
	if err == nil {
		return refused, nil
	}
	status, _ := grpcstatus.FromError(err)
	fail := &failure{err: fmt.Errorf("Collector at %s returned %s: %s.", target.Shown, status.Code(),
		strs.Line(strings.TrimSuffix(status.Message(), "."))), retry: slices.Contains(retried, status.Code())}
	for _, detail := range status.Details() {
		if info, ok := detail.(*errdetails.RetryInfo); ok && info.GetRetryDelay() != nil {
			fail.after = info.GetRetryDelay().AsDuration()
			fail.retry = fail.retry || status.Code() == codes.ResourceExhausted
		}
	}
	return 0, fail
}

// dial returns or creates a pooled gRPC connection for target using TLS (unless Plain) and environment proxies.
func (t *transport) dial(target Target) (*grpc.ClientConn, error) {
	key := target.Address + "\x00" + fmt.Sprint(target.Plain) + "\x00" + target.certs
	t.mu.Lock()
	defer t.mu.Unlock()
	if conn, ok := t.conns[key]; ok {
		return conn, nil
	}
	creds := insecure.NewCredentials()
	if !target.Plain {
		given := &tls.Config{MinVersion: tls.VersionTLS12}
		if target.TLS != nil {
			given = target.TLS.Clone()
		}
		if given.RootCAs == nil {
			given.RootCAs = httpx.Pool(t.env)
		}
		creds = credentials.NewTLS(given)
	}
	// Use a custom dialer so gRPC routes through icebath's IPv4-first preference and HTTPS_PROXY/NO_PROXY tunnels.
	agent := "icebath/" + release()
	conn, err := grpc.NewClient("passthrough:///"+target.Address, grpc.WithTransportCredentials(creds), grpc.WithUserAgent(agent),
		grpc.WithContextDialer(func(ctx context.Context, address string) (net.Conn, error) {
			address = collectorPort(address)
			via, err := httpx.TunnelProxy(t.env, address)
			switch {
			case err != nil:
				return nil, err
			case via != nil:
				return httpx.DialTunnel(ctx, &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}, via, address,
					agent+" grpc-go/"+grpc.Version)
			}
			return httpx.Dial(ctx, "tcp", address)
		}))
	if err != nil {
		return nil, err
	}
	t.conns[key] = conn
	return conn, nil
}

// collectorPort ensures address includes a port, defaulting to 443.
func collectorPort(address string) string {
	if _, _, err := net.SplitHostPort(address); err != nil {
		return net.JoinHostPort(strings.Trim(address, "[]"), "443")
	}
	return address
}
