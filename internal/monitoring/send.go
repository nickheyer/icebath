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

	monitoringconfig "github.com/nickheyer/icebath/v2/internal/monitoring/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Send reports how one signal reaches the collector, for the monitoring screen, the doctor and the install report
type Send struct {
	Signal string
	// Where and Protocol are the collector address and the protocol, in the form the user reads
	Where, Protocol string
	// Last is when the collector last took a send for the signal, and Tried is when icebath last tried a send
	Last, Tried time.Time
	// Failure is why the last try failed. It is empty once a send goes through
	Failure string
	// Failures counts the failed sends since the process started. Sent, Refused and Lost count the items that the collector took, the
	// items that it refused, and the items that icebath dropped after their send failed for good
	Failures            int
	Sent, Refused, Lost int64
}

// Sends returns the send state for each signal that icebath tried, in signal order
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

// noted records how a send for the signal went: the item count, the items that the collector refused, and why the send failed. The log
// reports a failure when it begins or changes, and reports the first send that goes through after a failure, never each repeated failure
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

// failure describes a try that did not go through. err is the sentence that the user reads, retry reports whether a later try may go,
// and after is the wait that the collector requested, or zero without a requested wait
type failure struct {
	err   error
	retry bool
	after time.Duration
}

// answerRead is the size limit, in bytes, for the collector answer that icebath reads
const answerRead = 64 << 10

// longestWait caps the wait between two tries when the collector gives no time for the next try
const longestWait = 30 * time.Second

// transport sends the requests for one export run or one test. A request over HTTP gets its client from client, and each gRPC
// connection stays open while its target keeps the same address, encryption and certificate files
type transport struct {
	env   httpx.Env
	mu    sync.Mutex
	conns map[string]*grpc.ClientConn
}

// transport returns a new transport for the environment in the monitoring settings
func (m *Monitoring) transport() *transport {
	return &transport{env: m.config.Getenv, conns: map[string]*grpc.ClientConn{}}
}

// close closes every gRPC connection
func (t *transport) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, conn := range t.conns {
		conn.Close()
		delete(t.conns, key)
	}
}

// send sends the request for the signal to its target and returns how many items the collector refused, or why it did not take them. It
// tries again while the collector or the network allows a later try and the retry time for the batch lasts. Between tries it waits for
// the time that the collector gives, otherwise for twice the last wait, starting from a second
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
			// A random quarter of the wait keeps several icebaths that failed together from trying again together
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

// once makes a single try within the time limit for a request
func (t *transport) once(ctx context.Context, limit time.Duration, target Target, request proto.Message) (int64, *failure) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if target.Protocol == monitoringconfig.GRPC {
		return t.called(ctx, target, request)
	}
	return t.posted(ctx, target, request)
}

// posted posts the request over HTTP with a protobuf or JSON body for the protocol, and gzips the body when the target asks for gzip. A
// redirect that the client does not follow is a failure that names the redirect address
func (t *transport) posted(ctx context.Context, target Target, request proto.Message) (int64, *failure) {
	asJSON := target.Protocol == monitoringconfig.JSON
	body, err := encoded(request, asJSON)
	if err != nil {
		return 0, &failure{err: fmt.Errorf("The request body could not be encoded: %v.", err)}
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
		return 0, &failure{err: fmt.Errorf("The collector address %s is not a valid request URL.", target.Shown)}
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
		// The client for the target certificates has its own transport, so its idle connections close after this try
		defer client.CloseIdleConnections()
	}
	answer, err := client.Do(post)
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
	if moved, err := answer.Location(); err == nil && answer.StatusCode < 400 {
		shown := (&url.URL{Scheme: moved.Scheme, Host: moved.Host, Path: moved.Path}).String()
		fail.err = fmt.Errorf("The collector at %s answered %s and redirected the request to %s, which icebath does not follow. Set the "+
			"collector address to %s if the collector moved there.", target.Shown, answer.Status, shown, shown)
	}
	switch answer.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		fail.retry = true
		fail.after, _ = httpx.RetryAfter(answer.Header.Get("Retry-After"))
	}
	return 0, fail
}

// client returns the HTTP client for the target requests. It uses the proxy and authorities in the environment and the certificates that
// the target sets, and it checks each redirect with follow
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

// follow is the redirect check for the requests over HTTP. A redirect that changes the method comes back as the answer: a 301, 302 or 303
// would turn the post into a GET without the telemetry, and the collector answer to that GET would count the lost items as taken. Every
// other redirect goes through httpx.Redirect, so the headers, the user info and the telemetry stay on the collector origin, and a 307 or
// 308 to another origin comes back as the answer
func follow(next *http.Request, via []*http.Request) error {
	if next.Method != via[0].Method {
		return http.ErrUseLastResponse
	}
	return httpx.Redirect(next, via)
}

// answered returns the collector answer for the user: the status and its full message, read in the OTLP form (a Google RPC status in
// the protocol encoding) or as JSON in any other shape.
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

// refusedOf returns how many items in a send the collector refused, read from its answer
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

// retried lists the gRPC codes that allow a later try, from the OTLP list. A refusal for exhausted resources allows a later try only when
// the collector gives a wait
var retried = []codes.Code{codes.Canceled, codes.DeadlineExceeded, codes.Aborted, codes.OutOfRange, codes.Unavailable, codes.DataLoss}

// called sends the request over gRPC on the connection for its target.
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
		strs.Line(strings.TrimSuffix(status.Message(), "."))), retry: slices.Contains(retried, status.Code())}
	for _, detail := range status.Details() {
		if info, ok := detail.(*errdetails.RetryInfo); ok && info.GetRetryDelay() != nil {
			fail.after = info.GetRetryDelay().AsDuration()
			fail.retry = fail.retry || status.Code() == codes.ResourceExhausted
		}
	}
	return 0, fail
}

// dial returns the gRPC connection to the target address and makes it on the first request. The connection uses TLS with the environment
// authorities and the certificates that the target sets, unless the target is plain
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
	// The dial passes the collector address unresolved to the icebath dialer, which tries IPv4 first while the process prefers IPv4. A
	// custom gRPC dialer skips the gRPC proxy from the environment, so this dial does the same work: it goes through the proxy that
	// HTTPS_PROXY sets for the address, respects NO_PROXY, sends CONNECT with the proxy credentials and the gRPC user agent, and makes
	// TLS through the tunnel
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

// collectorPort returns the collector address with a port. It adds port 443 when the address has no port, like the gRPC name resolver
func collectorPort(address string) string {
	if _, _, err := net.SplitHostPort(address); err != nil {
		return net.JoinHostPort(strings.Trim(address, "[]"), "443")
	}
	return address
}
