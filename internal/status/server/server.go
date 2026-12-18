package server

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

type service struct {
	config *config.Config
	status *status.Status
	// windows queries the calling window for its local terminal sections (window.go).
	windows *windows
}

// Register mounts StatusService and StatusWindowService and connects status reports to window asks.
func Register(host *server.Server, cfg *config.Config, su *status.Status) {
	register(host, cfg, su)
}

func register(host *server.Server, cfg *config.Config, su *status.Status) *windows {
	asked := &windows{}
	su.Join(asked)
	host.Register(&service{config: cfg, status: su, windows: asked})
	return asked
}

func (s *service) Mount(services *connect.Server) {
	statusv1connect.RegisterStatusServiceHandler(services, s)
	statusv1connect.RegisterStatusWindowServiceHandler(services, s)
}

// depths maps protobuf report depths to internal status depths.
var depths = sync.OnceValue(func() map[statusv1.Depth]status.Depth {
	return map[statusv1.Depth]status.Depth{
		statusv1.Depth_DEPTH_UNSPECIFIED: status.Brief,
		statusv1.Depth_DEPTH_FULL:        status.Full,
		statusv1.Depth_DEPTH_DEEP:        status.Deep,
	}
})

var marks = sync.OnceValue(func() map[status.Mark]statusv1.Mark {
	return map[status.Mark]statusv1.Mark{
		status.Plain: statusv1.Mark_MARK_UNSPECIFIED,
		status.Good:  statusv1.Mark_MARK_GOOD,
		status.Off:   statusv1.Mark_MARK_OFF,
		status.Warn:  statusv1.Mark_MARK_WARN,
		status.Bad:   statusv1.Mark_MARK_BAD,
	}
})

func (s *service) Report(ctx context.Context, request *statusv1.ReportRequest) (*statusv1.ReportResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	form := status.Ends
	if request.GetHidden() {
		form = status.Set
	}
	report := s.status.Report(ctx, cfg, depths()[request.GetDepth()], form, request.GetSection())
	response := &statusv1.ReportResponse{Late: int32(report.Late), Broken: int32(report.Broken), Left: report.Left(),
		Read: timestamppb.New(report.Read)}
	response.Sections = sectioned(lang.Of(ctx), report.Sections)
	return response, nil
}

// sectioned converts report sections into protobuf sections with localized titles.
func sectioned(said *lang.Language, sections []status.Section) []*statusv1.Section {
	out := make([]*statusv1.Section, len(sections))
	for i, section := range sections {
		out[i] = &statusv1.Section{Name: section.Name, Title: said.Copy("report:"+section.Name+":title", section.Title),
			Rows: rows(section.Rows), Window: section.Window, Order: int32(section.Order)}
	}
	return out
}

// rows converts status rows into protobuf rows with secrets already redacted.
func rows(in []status.Row) []*statusv1.Row {
	out := make([]*statusv1.Row, len(in))
	named := marks()
	for i, row := range in {
		out[i] = &statusv1.Row{Label: row.Label, Value: row.Value, Mark: named[row.Mark], Notes: row.Notes, Rows: rows(row.Rows)}
	}
	return out
}

func (s *service) Dump(ctx context.Context, request *statusv1.DumpRequest) (*statusv1.DumpResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &statusv1.DumpResponse{Text: s.status.Dump(ctx, cfg, request.GetKeys())}, nil
}

func (s *service) Health(ctx context.Context, request *statusv1.HealthRequest) (*statusv1.HealthResponse, error) {
	health := s.status.Health(ctx)
	if request.GetPublic() {
		health = health.Cut()
	}
	return healthOf(health), nil
}

// Routes serves the public cut of health at status.PublicPath to any caller, without the server password.
func (s *service) Routes(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
	mux.HandleFunc("GET "+status.PublicPath, s.public)
}

// public writes the public cut of health as JSON.
func (s *service) public(w http.ResponseWriter, r *http.Request) {
	body, err := json.Marshal(s.status.Health(r.Context()).Public())
	if err != nil {
		http.Error(w, "Failed to encode the status. Check the icebath log.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodGet {
		w.Write(body)
	}
}

// healthOf converts health into its protobuf answer.
func healthOf(h status.Health) *statusv1.HealthResponse {
	out := &statusv1.HealthResponse{Running: h.Running, State: h.State, ExitReason: h.ExitReason, Version: h.Version}
	for _, key := range slices.Sorted(maps.Keys(h.Platforms)) {
		p := h.Platforms[key]
		out.Platforms = append(out.Platforms, &statusv1.PlatformHealth{Key: key, State: p.State, ErrorCode: p.Code,
			NeedsAttention: p.Attention, RetryingSince: stamp(p.Retrying), UpdatedAt: stamp(p.Updated), ErrorMessage: p.Problem})
	}
	if m := h.Memory; m != nil {
		out.Memory = &statusv1.MemoryHealth{Pressure: m.Pressure, ResidentMb: status.Megabytes(m.Resident),
			SystemTotalMb: status.Megabytes(m.Total), SystemAvailableMb: status.Megabytes(m.Available), SwapUsedMb: status.Megabytes(m.Swap),
			SampledAt: stamp(m.Sampled), LastBootUnclean: m.Unclean, LastBootSuspectedOom: m.SuspectedOOM,
			LastBootWatchdogExit: m.Watchdog, LastBootMemoryStarved: m.Starved, LastBootOomKill: m.OOMKill, BootId: m.Boot,
			MemoryStall: stall(m.MemoryStall), IoStall: stall(m.IOStall)}
	}
	if d := h.Disk; d != nil {
		out.Disk = &statusv1.DiskHealth{Pressure: d.Pressure, TotalMb: status.Megabytes(d.Total), FreeMb: status.Megabytes(d.Free)}
		if used := d.Used(); used >= 0 {
			out.Disk.UsedPercent = &used
		}
	}
	if d := h.Delivery; d != nil {
		out.Report = &statusv1.ReportDelivery{Enabled: d.Enabled, Sender: d.Sender, Outcome: d.Outcome, StatusCode: int32(d.Code),
			LastAt: stamp(d.Last), NextAt: stamp(d.Next), Interval: durationpb.New(d.Interval), BootId: d.Boot, Seq: d.Seq, Note: d.Note}
	}
	return out
}

// stamp converts t to a protobuf timestamp, or nil for the zero time.
func stamp(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t)
}

// stall converts pressure stall percentages, or nil when unread.
func stall(s *status.Stall) *statusv1.PressureStall {
	if s == nil {
		return nil
	}
	return &statusv1.PressureStall{SomeAvg10: s.SomeAvg10, SomeAvg60: s.SomeAvg60, FullAvg10: s.FullAvg10, FullAvg60: s.FullAvg60}
}
