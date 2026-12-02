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

	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How one signal goes to the collector, as the screen, the doctor and the report of the install say it
type Send struct {
	Signal string
	// Where it goes and by what protocol, as a person reads them
	Where, Protocol string
	// When the collector last took a send of it, and when one was last tried
	Last, Tried time.Time
	// Why the last try failed, empty once one went
	Failure string
	// Since the process started: sends that failed, and the items the collector took, refused, and those dropped unsent as their send
	// failed for good
	Failures            int
	Sent, Refused, Lost int64
}

// How each signal went to the collector, of those tried, in the order of the signals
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

// Notes how a send of the signal went: the items it carried, those the collector refused, and why it failed. The log says a failure as it
// begins or changes and the send that goes after one, not each failure again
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
			Msg("The collector did not take what was sent")
	case err == nil && was != "":
		log.Info().Str("signal", target.Signal).Str("collector", target.Shown).Msg("The collector takes what is sent again")
	}
}

// What one try of a request came to when it did not go: why, a sentence a person reads, whether a later try may go, and the wait the
// collector asked for, none when it asked none
type failure struct {
	err   error
	retry bool
	after time.Duration
}

// Most of an answer of the collector that is read
const answerRead = 64 << 10

// Longest wait between two tries of a request the collector did not say when to try again
const longestWait = 30 * time.Second

// The ways requests reach the collector for one run of the export or one test: clients of HTTP and connections of gRPC, each kept while the
// target it was made for stays the same
type transport struct {
	env   httpx.Env
	mu    sync.Mutex
	conns map[string]*grpc.ClientConn
}

func (m *Monitoring) transport() *transport {
	return &transport{env: m.config.Getenv, conns: map[string]*grpc.ClientConn{}}
}

// Closes every connection of gRPC
func (t *transport) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, conn := range t.conns {
		conn.Close()
		delete(t.conns, key)
	}
}

// Sends the request of the signal to its target, tried again while the collector or the network says a later try may go and the time a
// batch is tried for lasts, waiting as the collector asks or twice as long each time from a second: how many items the collector refused,
// or why it did not take them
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
			// A quarter of the wait random, so several icebaths that failed together do not try again together
			pause = wait - wait/8 + time.Duration(rand.Int64N(int64(wait/4)+1))
			wait = min(wait*2, longestWait)
		}
		if time.Now().Add(pause).After(deadline) {
			if plan.Retry > 0 {
				return 0, fmt.Errorf("%s It was tried again for %s.", strings.TrimSuffix(fail.err.Error(), "."), strs.Span(plan.Retry))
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

// One try of the request, within the time a request has
func (t *transport) once(ctx context.Context, limit time.Duration, target Target, request proto.Message) (int64, *failure) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if target.Protocol == monitoringconfig.GRPC {
		return t.called(ctx, target, request)
	}
	return t.posted(ctx, target, request)
}

// The request posted over HTTP, its body protobuf or JSON as the protocol says, gzipped when the target says so
func (t *transport) posted(ctx context.Context, target Target, request proto.Message) (int64, *failure) {
	asJSON := target.Protocol == monitoringconfig.JSON
	body, err := encoded(request, asJSON)
	if err != nil {
		return 0, &failure{err: fmt.Errorf("What was to be sent could not be written: %v.", err)}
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
		return 0, &failure{err: fmt.Errorf("The address of the collector, %s, is not one a request can go to.", target.Shown)}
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
	answer, err := t.client(target).Do(post)
	if err != nil {
		timedOut := errors.Is(err, context.DeadlineExceeded)
		if timedOut {
			return 0, &failure{err: fmt.Errorf("The collector at %s did not answer in time.", target.Shown), retry: true}
		}
		return 0, &failure{err: fmt.Errorf("The collector at %s can't be reached: %v.", target.Shown, httpx.Unaddressed(err)), retry: true}
	}
	defer answer.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(answer.Body, answerRead))
	if answer.StatusCode >= 200 && answer.StatusCode < 300 {
		return refusedOf(target.Signal, data, asJSON || strings.Contains(answer.Header.Get("Content-Type"), "json")), nil
	}
	fail := &failure{err: fmt.Errorf("The collector at %s answered %s.", target.Shown, answered(answer, data))}
	switch answer.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		fail.retry = true
		fail.after, _ = httpx.RetryAfter(answer.Header.Get("Retry-After"))
	}
	return 0, fail
}

// Client of the target's requests over HTTP: the environment's proxy and authorities, and the certificates the target names
func (t *transport) client(target Target) *http.Client {
	if target.TLS == nil {
		return &http.Client{Transport: httpx.Transport(t.env)}
	}
	given := target.TLS.Clone()
	if given.RootCAs == nil {
		given.RootCAs = httpx.Pool(t.env)
	}
	custom := httpx.Transport(t.env).Clone()
	custom.TLSClientConfig = given
	return &http.Client{Transport: custom}
}

// What the collector answered as a person reads it: the status and the message it gave, read as OTLP gives it (a status of Google's RPC in
// the protocol's form) or as JSON in any other shape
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
		said += ": " + strs.Clip(strs.Line(message), 200)
	}
	return said
}

// How many items of a send the collector says it refused, read from its answer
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

// Codes of gRPC a later try may go after, as OTLP lists them; a refusal for being out of resources only when the collector says when to try
var retried = []codes.Code{codes.Canceled, codes.DeadlineExceeded, codes.Aborted, codes.OutOfRange, codes.Unavailable, codes.DataLoss}

// The request called over gRPC, on the connection of its target
func (t *transport) called(ctx context.Context, target Target, request proto.Message) (int64, *failure) {
	conn, err := t.dial(target)
	if err != nil {
		return 0, &failure{err: fmt.Errorf("The collector at %s can't be reached: %v.", target.Shown, err)}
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
	fail := &failure{err: fmt.Errorf("The collector at %s answered %s: %s.", target.Shown, status.Code(),
		strs.Clip(strs.Line(strings.TrimSuffix(status.Message(), ".")), 200)), retry: slices.Contains(retried, status.Code())}
	for _, detail := range status.Details() {
		if info, ok := detail.(*errdetails.RetryInfo); ok && info.GetRetryDelay() != nil {
			fail.after = info.GetRetryDelay().AsDuration()
			fail.retry = fail.retry || status.Code() == codes.ResourceExhausted
		}
	}
	return 0, fail
}

// The connection of gRPC to the target's address, made the first time it is asked for: encrypted with the environment's authorities and
// the certificates the target names, unless the target goes plain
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
	// The collector's address is handed unresolved to the dial of every connection of icebath, IPv4 first where the process prefers it. A
	// dialer of gRPC's own skips its proxy of the environment, so the dial does what gRPC would: through the proxy HTTPS_PROXY names for the
	// address, NO_PROXY respected, by CONNECT with the proxy's credentials and the user agent gRPC sends, TLS made through the tunnel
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

// The collector's address with a port, 443 where it names none, as gRPC's resolver of names gives it
func collectorPort(address string) string {
	if _, _, err := net.SplitHostPort(address); err != nil {
		return net.JoinHostPort(strings.Trim(address, "[]"), "443")
	}
	return address
}
