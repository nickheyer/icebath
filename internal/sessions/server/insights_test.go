package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/insights"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// analyzed is a store that answers each usage read with the rows a test gives it, each row marked with the read in its task, and keeps
// what each read was asked
type analyzed struct {
	sessions.Store
	rows  []sessions.UsageRow
	asked []string
}

func (a *analyzed) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": a} }

// read answers the read named verb
func (a *analyzed) read(verb, profile string, after time.Time) ([]sessions.UsageRow, error) {
	a.asked = append(a.asked, fmt.Sprintf("%s %s %d", verb, profile, after.Unix()))
	out := make([]sessions.UsageRow, len(a.rows))
	for i, row := range a.rows {
		row.Task = verb
		out[i] = row
	}
	return out, nil
}

func (a *analyzed) DailyUsage(_ context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	return a.read("daily", profile, after)
}

func (a *analyzed) ModelUsage(_ context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	return a.read("models", profile, after)
}

func (a *analyzed) SessionRoutes(_ context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	return a.read("routes", profile, after)
}

func (a *analyzed) RouteToolCalls(_ context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	return a.read("route_tool_calls", profile, after)
}

func (a *analyzed) CallRoutes(_ context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	return a.read("call_routes", profile, after)
}

func (a *analyzed) TaskRoutes(_ context.Context, profile string, after time.Time) ([]sessions.UsageRow, error) {
	return a.read("tasks", profile, after)
}

// UsageSummary answers a summary over no session: every sum nil
func (a *analyzed) UsageSummary(_ context.Context, profile string, after time.Time, modelRows bool) (sessions.UsageRow, error) {
	a.asked = append(a.asked, fmt.Sprintf("totals %s %d %t", profile, after.Unix(), modelRows))
	return sessions.UsageRow{}, nil
}

// analyticsService is the sessions service over the store as the storage that the settings select, in the profile default
func analyticsService(t *testing.T, store *analyzed) *service {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	host.Register(store)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return &service{config: cfg, sessions: host}
}

// The analytics answer carries each read in its own list and the summary as the totals, all of the profile in use and of every session
// when the request sets no moment. A nil sum or average and a zero time of last use leave their fields unset, and a set one reaches the
// client as it is
func TestAnalyticsCarriesEachReadOfTheProfile(t *testing.T) {
	five, two, mean := int64(5), int64(2), 2.5
	store := &analyzed{rows: []sessions.UsageRow{
		{Day: "2026-01-02", Model: "m-a", Provider: "p-1", Input: &five, Calls: &two, Estimated: 0.5, Actual: 0.25, Sessions: 3,
			LastUsed: time.Unix(100, 0), AverageTokens: &mean},
		{Model: "m-b"},
	}}
	srv := analyticsService(t, store)
	response, err := srv.Analytics(t.Context(), &sessionsv1.AnalyticsRequest{ModelRowsOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	every := time.Time{}.Unix()
	want := []string{fmt.Sprintf("totals default %d true", every)}
	for _, verb := range []string{"daily", "models", "routes", "route_tool_calls", "call_routes", "tasks"} {
		want = append(want, fmt.Sprintf("%s default %d", verb, every))
	}
	if !slices.Equal(store.asked, want) {
		t.Fatalf("the reads were asked %q, want %q", store.asked, want)
	}
	if response.GetProfile() != "default" {
		t.Fatalf("the answer names the profile %q, want default", response.GetProfile())
	}
	totals := response.GetTotals()
	if totals == nil || totals.Input != nil || totals.ApiCalls != nil || totals.AverageTokens != nil || totals.LastUsed != nil || totals.GetSessions() != 0 {
		t.Fatalf("the totals of no session are %v, want every sum unset", totals)
	}
	for verb, rows := range map[string][]*sessionsv1.UsageRow{"daily": response.GetDaily(), "models": response.GetModels(), "routes": response.GetRoutes(),
		"route_tool_calls": response.GetRouteToolCalls(), "call_routes": response.GetCallRoutes(), "tasks": response.GetTasks()} {
		if len(rows) != 2 {
			t.Fatalf("the list of %s holds %d rows, want 2", verb, len(rows))
		}
		set, unset := rows[0], rows[1]
		if set.GetTask() != verb || set.GetDay() != "2026-01-02" || set.GetModel() != "m-a" || set.GetProvider() != "p-1" || set.Input == nil ||
			*set.Input != 5 || set.ApiCalls == nil || *set.ApiCalls != 2 || set.Output != nil || set.ToolCalls != nil || set.GetEstimatedCost() != 0.5 ||
			set.GetActualCost() != 0.25 || set.GetSessions() != 3 || set.LastUsed == nil || !set.GetLastUsed().AsTime().Equal(time.Unix(100, 0)) ||
			set.AverageTokens == nil || *set.AverageTokens != 2.5 {
			t.Fatalf("the list of %s carries %v, want the row as the store gave it", verb, set)
		}
		if unset.GetTask() != verb || unset.GetModel() != "m-b" || unset.Input != nil || unset.ApiCalls != nil || unset.LastUsed != nil ||
			unset.AverageTokens != nil {
			t.Fatalf("the list of %s carries %v, want its nil sums, zero time and nil average unset", verb, unset)
		}
	}
}

// A moment in the request bounds every read, and a moment that is no valid time is refused as an invalid argument before any read
func TestAnalyticsTakesTheMomentOfTheRequest(t *testing.T) {
	store := &analyzed{}
	srv := analyticsService(t, store)
	if _, err := srv.Analytics(t.Context(), &sessionsv1.AnalyticsRequest{After: timestamppb.New(time.Unix(1000, 0))}); err != nil {
		t.Fatal(err)
	}
	if len(store.asked) != 7 || store.asked[0] != "totals default 1000 false" || store.asked[6] != "tasks default 1000" {
		t.Fatalf("the reads were asked %q, want every read after 1000", store.asked)
	}
	store.asked = nil
	_, err := srv.Analytics(t.Context(), &sessionsv1.AnalyticsRequest{After: &timestamppb.Timestamp{Seconds: 1, Nanos: 2_000_000_000}})
	if connect.CodeOf(err) != connect.CodeInvalidArgument || len(store.asked) != 0 {
		t.Fatalf("a moment with two seconds of nanoseconds gave %v and the reads %q, want an invalid argument and no read", err, store.asked)
	}
}

// The insights answer carries the messages stored beside those shown, and the tool results stored by tool
func TestInsightedCarriesWhatIsStored(t *testing.T) {
	out := insighted("default", insights.Report{StoredMessages: 11, Stored: insights.Roles{User: 2, Assistant: 5, Tool: 4},
		Results: []insights.Tally{{Name: "terminal", Count: 3, Share: 75}}})
	if out.GetStoredMessages() != 11 || out.GetStoredUserMessages() != 2 || out.GetStoredAssistantMessages() != 5 || out.GetStoredToolMessages() != 4 ||
		len(out.GetToolResults()) != 1 || out.GetToolResults()[0].GetName() != "terminal" || out.GetToolResults()[0].GetCount() != 3 ||
		out.GetToolResults()[0].GetShare() != 75 {
		t.Fatalf("the answer carries %v", out)
	}
}
