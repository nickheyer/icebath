package server

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	monitoringconfig "github.com/lotekrelay/icebath/v2/internal/monitoring/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	monitoringv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/monitoring/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/monitoring/v1/monitoringv1connect"
)

type service struct {
	config     *config.Config
	monitoring *monitoring.Monitoring
	server     *server.Server

	// Answers of the Test requests that carried a request ID
	tested server.Receipts[*monitoringv1.TestResponse]
}

func Register(host *server.Server, cfg *config.Config, mo *monitoring.Monitoring) {
	host.Register(&service{config: cfg, monitoring: mo, server: host})
}

func (s *service) Mount(services *connect.Server) {
	monitoringv1connect.RegisterMonitoringServiceHandler(services, s)
}

// Guards keeps making a /metrics token to the user: it saves a new key to the server's metrics and hands it to the caller, as a
// ConfigService write of the token variable needs CanLower.
func (s *service) Guards() map[string]string {
	return map[string]string{
		monitoringv1connect.MonitoringServiceTokenProcedure: server.CanLower,
	}
}

// Routes exposes /metrics using monitoring's own access-control settings.
func (s *service) Routes(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
	mux.HandleFunc(monitoring.ScrapePath, s.monitoring.Serve)
}

func (s *service) Overview(ctx context.Context, _ *monitoringv1.OverviewRequest) (*monitoringv1.OverviewResponse, error) {
	mo := s.monitoring
	plan := mo.Plan()
	queued, dropped := mo.Queued()
	response := &monitoringv1.OverviewResponse{On: plan.On, Off: plan.Off, Interval: durationpb.New(plan.Interval),
		Timeout: durationpb.New(plan.Timeout), Retry: durationpb.New(plan.Retry), Delta: plan.Delta, Queued: int32(queued),
		Queue: int32(plan.Queue), Dropped: dropped, Problems: plan.Problems, Kind: string(mo.Purpose()),
		Scrape: s.config.GetBool(monitoringconfig.Scrape), Access: s.config.GetString(monitoringconfig.Access),
		Token: s.config.Getenv(monitoringconfig.TokenVariable) != ""}
	if issue := mo.KeyIssue(); issue != "" {
		response.Problems = append(response.Problems, issue)
	}
	if at, _ := s.server.Serving(); at != "" {
		response.ScrapeAt = "http://" + at + monitoring.ScrapePath
	}
	sends := mo.Sends()
	for _, name := range monitoring.Signals {
		target := plan.Targets[name]
		signal := &monitoringv1.Signal{Name: name, Where: target.Shown, Protocol: target.Protocol, Compression: target.Compression,
			Standard: target.Standard, Sent: sentBy(plan, name)}
		for header := range target.Headers {
			signal.Headers = append(signal.Headers, header)
		}
		slices.Sort(signal.Headers)
		if i := slices.IndexFunc(sends, func(sent monitoring.Send) bool { return sent.Signal == name }); i >= 0 {
			sent := sends[i]
			signal.Failure, signal.Failures, signal.Taken, signal.Refused, signal.Lost = sent.Failure, int32(sent.Failures), sent.Sent,
				sent.Refused, sent.Lost
			if !sent.Last.IsZero() {
				signal.Last = timestamppb.New(sent.Last)
			}
			if !sent.Tried.IsZero() {
				signal.Tried = timestamppb.New(sent.Tried)
			}
		}
		response.Signals = append(response.Signals, signal)
	}
	attributes, unsent := mo.Resource()
	response.Unsent = unsent
	for _, attribute := range attributes {
		response.Resource = append(response.Resource, &monitoringv1.Attribute{Key: attribute.Key, Value: attribute.Value})
		switch attribute.Key {
		case "icebath.install.id":
			response.Ids = append(response.Ids, &monitoringv1.Id{What: "This install", Id: attribute.Value})
		case "service.instance.id":
			response.Ids = append(response.Ids, &monitoringv1.Id{What: "This process", Id: attribute.Value})
		}
	}
	names, _ := profile.Names(s.config)
	for _, name := range names {
		response.Ids = append(response.Ids, &monitoringv1.Id{What: "Profile " + name, Id: mo.Opaque(name)})
	}
	return response, nil
}

// sentBy reports whether signal is enabled in plan.
func sentBy(plan monitoring.Plan, signal string) bool {
	switch signal {
	case monitoring.SignalMetrics:
		return plan.Metrics
	case monitoring.SignalLogs:
		return plan.Events || plan.Logs
	}
	return plan.Spans
}

func (s *service) Measures(ctx context.Context, request *monitoringv1.MeasuresRequest) (*monitoringv1.MeasuresResponse, error) {
	word := strings.ToLower(strings.TrimSpace(request.GetWord()))
	response := &monitoringv1.MeasuresResponse{}
	for _, measure := range s.monitoring.Measure(ctx) {
		if word != "" && !strings.Contains(measure.Name, word) {
			continue
		}
		out := &monitoringv1.Measure{Name: measure.Name, About: measure.About, Unit: measure.Unit, Kind: measure.Kind.String()}
		for _, sample := range measure.Points {
			out.Points = append(out.Points, &monitoringv1.Point{Labels: s.labels(sample.Labels), Value: sample.Value, Buckets: sample.Buckets,
				Bounds: sample.Bounds, Sum: sample.Sum})
		}
		response.Measures = append(response.Measures, out)
	}
	return response, nil
}

// labels converts internal Pairs into proto Labels with local and exported values.
func (s *service) labels(pairs []monitoring.Pair) []*monitoringv1.Label {
	out := make([]*monitoringv1.Label, 0, len(pairs))
	for _, pair := range pairs {
		out = append(out, &monitoringv1.Label{Name: pair.Name, Value: pair.Value, Sent: s.monitoring.Leaving(pair)})
	}
	return out
}

func (s *service) Events(context.Context, *monitoringv1.EventsRequest) (*monitoringv1.EventsResponse, error) {
	response := &monitoringv1.EventsResponse{}
	for _, told := range s.monitoring.Recent() {
		event := &monitoringv1.Event{Name: told.Name, Severity: told.Severity.String(), Cause: string(told.Cause), Labels: s.labels(told.Labels),
			At: timestamppb.New(told.At)}
		for _, n := range told.Values {
			event.Values = append(event.Values, &monitoringv1.Value{Name: n.Name, Value: n.Value})
		}
		response.Events = append(response.Events, event)
	}
	return response, nil
}

func (s *service) Test(ctx context.Context, request *monitoringv1.TestRequest) (*monitoringv1.TestResponse, error) {
	key := request.GetRequestId()
	return s.tested.Once(ctx, "", key, func() (*monitoringv1.TestResponse, error) {
		// A test a request with a request ID started sends every signal when its caller leaves, so the request sent again gets the answer.
		ctx := ctx
		if key != "" {
			ctx = context.WithoutCancel(ctx)
		}
		response := &monitoringv1.TestResponse{}
		for _, tried := range s.monitoring.Test(ctx) {
			response.Tried = append(response.Tried, &monitoringv1.Tried{Signal: tried.Signal, Where: tried.Where, Protocol: tried.Protocol,
				Went: tried.Went, Said: tried.Said, Skipped: tried.Skipped, Took: durationpb.New(tried.Took)})
		}
		return response, nil
	})
}

func (s *service) Token(ctx context.Context, _ *monitoringv1.TokenRequest) (*monitoringv1.TokenResponse, error) {
	// The token opens /metrics, which describes every profile this server hosts, so a connection held to one profile is not handed it.
	if _, scoped := server.Scoped(ctx); scoped {
		return nil, connect.NewError(connect.CodePermissionDenied, "The /metrics token opens the metrics of every profile on this server, "+
			"so only an icebath client connected for every profile can make one.")
	}
	token, err := s.monitoring.Token()
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Failed to save /metrics token: "+err.Error()+".")
	}
	return &monitoringv1.TokenResponse{Token: token, Variable: monitoringconfig.TokenVariable}, nil
}
