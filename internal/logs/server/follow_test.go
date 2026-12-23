package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	logsconfig "github.com/lotekrelay/icebath/v2/internal/logs/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	logsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/logs/v1/logsv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/logx"
)

// served returns the settings and the logs of a server on a settings folder of its own, with the profile default active, and a client
// that reaches its LogsService in process, as a program that embeds the server does.
func served(t *testing.T) (*config.Config, *logs.Logs, logsv1connect.LogsServiceClient) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	lg := logs.New(cfg)
	srv := server.New(cfg)
	Register(srv, cfg, lg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lg.FolderOf("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Close()
		cfg.Close()
	})
	return cfg, lg, logsv1connect.NewLogsServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
}

// recordLine is the JSON line of record n.
func recordLine(n int) string {
	at := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Second).Format(time.RFC3339)
	return `{"level":"info","time":"` + at + `","message":"record ` + strconv.Itoa(n) + `"}` + "\n"
}

// numbersOf appends the numbers of records to got.
func numbersOf(t *testing.T, got []int, records []*logsv1.Record) []int {
	t.Helper()
	for _, record := range records {
		n, err := strconv.Atoi(strings.TrimPrefix(record.GetMessage(), "record "))
		if err != nil {
			t.Fatalf("the log returned a record the test did not write: %q", record.GetText())
		}
		got = append(got, n)
	}
	return got
}

// TestAFollowResumesWhereItStopped verifies that a follow cancelled part way through, and opened again with the offsets and marks of the
// last response it received, gets every record written since, none twice, while the log rotates under the follow and while nothing
// follows it.
func TestAFollowResumesWhereItStopped(t *testing.T) {
	cfg, lg, logsClient := served(t)
	if err := cfg.Set(logsconfig.Backups, 20); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(lg.FolderOf("default"), "probe.log")
	// The log rotates by rename every few records, as a log a process writes by path does, and keeps every file the test fills.
	out := logx.NewFile(path, 512, 20)
	t.Cleanup(func() { out.Close() })
	write := func(from, to int) {
		t.Helper()
		for n := from; n < to; n++ {
			if _, err := out.Write([]byte(recordLine(n))); err != nil {
				t.Fatal(err)
			}
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	receive := func(stream logsv1connect.LogsServiceFollowClientStream) *logsv1.FollowResponse {
		t.Helper()
		response, err := stream.Receive()
		if err != nil {
			t.Fatalf("Follow ended with %v", err)
		}
		return response
	}

	write(0, 10)
	read, err := logsClient.Read(ctx, &logsv1.ReadRequest{Profile: "default", File: "probe", Older: true})
	if err != nil {
		t.Fatal(err)
	}
	got := numbersOf(t, nil, read.GetRecords())
	offsets, marks := read.GetOffsets(), read.GetMarks()
	if len(offsets) != 1 || len(marks) != 1 || marks[0] == "" {
		t.Fatalf("Read gave offsets %v and marks %q, want one of each for the log's one file", offsets, marks)
	}

	following, stop := context.WithCancel(ctx)
	stream, err := logsClient.Follow(following, &logsv1.FollowRequest{Profile: "default", File: "probe", Offsets: offsets, Marks: marks})
	if err != nil {
		t.Fatal(err)
	}
	if first := receive(stream); len(first.GetRecords()) != 0 || !slices.Equal(first.GetOffsets(), offsets) {
		t.Errorf("the first response = %d records at %v, want none at the offsets Read gave, %v", len(first.GetRecords()),
			first.GetOffsets(), offsets)
	}
	write(10, 20)
	for len(got) == 0 || got[len(got)-1] < 19 {
		response := receive(stream)
		got = numbersOf(t, got, response.GetRecords())
		offsets, marks = response.GetOffsets(), response.GetMarks()
	}
	// Written while the follow still runs, then the follow is cancelled before the test receives any of them.
	write(20, 30)
	stop()
	stream.Close()
	// Written while nothing follows the log.
	write(30, 60)

	stream, err = logsClient.Follow(ctx, &logsv1.FollowRequest{Profile: "default", File: "probe", Offsets: offsets, Marks: marks})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	for got[len(got)-1] < 59 {
		got = numbersOf(t, got, receive(stream).GetRecords())
	}
	var want []int
	for n := range 60 {
		want = append(want, n)
	}
	if !slices.Equal(got, want) {
		t.Errorf("Read and the two follows gave records %v, want %v", got, want)
	}
	if older := logx.Older(path, 20); len(older) < 3 {
		t.Errorf("the log rotated %d times, want at least 3 so the follows crossed rotations", len(older))
	}
}

// TestAFollowRefusesOffsetsThatDoNotFitTheLog verifies that offsets for another number of files and marks this server did not give end
// the follow with invalid_argument, which tells a client to read the log again.
func TestAFollowRefusesOffsetsThatDoNotFitTheLog(t *testing.T) {
	_, lg, logsClient := served(t)
	if err := os.WriteFile(filepath.Join(lg.FolderOf("default"), "probe.log"), []byte(recordLine(0)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, request := range []*logsv1.FollowRequest{
		{Profile: "default", File: "probe", Offsets: []int64{10, 20}},
		{Profile: "default", File: "probe", Offsets: []int64{10}, Marks: []string{"not a mark"}},
		{Profile: "default", File: "probe", Offsets: []int64{10}, Marks: []string{"", ""}},
		{Profile: "default", File: "probe", Offsets: []int64{-1}},
	} {
		stream, err := logsClient.Follow(t.Context(), request)
		if err == nil {
			_, err = stream.Receive()
			stream.Close()
		}
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Errorf("Follow(%v) = %v, want invalid_argument", request, err)
		}
	}
}

// TestReadOffersTheChoicesOfTheWholeLog verifies that the components, sessions and levels Read returns come from every record that passed
// the filter, the ones before the records it returns included, with levels from the least to the most severe.
func TestReadOffersTheChoicesOfTheWholeLog(t *testing.T) {
	_, lg, logsClient := served(t)
	var text strings.Builder
	add := func(n int, level, caller, session string) {
		at := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC).Add(time.Duration(n) * time.Second).Format(time.RFC3339)
		fmt.Fprintf(&text, `{"level":%q,"time":%q,"caller":%q,"session":%q,"message":"record %d"}`+"\n", level, at, caller, session, n)
	}
	// The first records carry components, sessions and levels that the last 500 records leave out.
	add(0, "error", "internal/gateway/run.go:10", "s-early")
	add(1, "warn", "internal/plugins/defaults/platforms/telegram/send.go:5", "s-early")
	add(2, "debug", "internal/mcp/client.go:3", "")
	for n := 3; n < 600; n++ {
		add(n, "info", "internal/sessions/store.go:1", "s-late")
	}
	if err := os.WriteFile(filepath.Join(lg.FolderOf("default"), "probe.log"), []byte(text.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	read, err := logsClient.Read(t.Context(), &logsv1.ReadRequest{Profile: "default", File: "probe"})
	if err != nil {
		t.Fatal(err)
	}
	if got := numbersOf(t, nil, read.GetRecords()); len(got) != 500 || got[0] != 100 || !read.GetCut() {
		t.Errorf("Read returned %d records from %v (cut %t), want the last 500 from record 100, cut", len(got), got[:min(len(got), 1)],
			read.GetCut())
	}
	for name, c := range map[string]struct{ got, want []string }{
		"components": {read.GetComponents(), []string{"gateway", "mcp", "sessions", "telegram"}},
		"sessions":   {read.GetSessions(), []string{"s-early", "s-late"}},
		"levels":     {read.GetLevels(), []string{"debug", "info", "warn", "error"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("Read %s = %q, want %q", name, c.got, c.want)
		}
	}

	// A filter narrows the choices to the records it passes, also those beyond the count.
	read, err = logsClient.Read(t.Context(), &logsv1.ReadRequest{Profile: "default", File: "probe", Filter: &logsv1.Filter{Level: "warn"},
		Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	if got := numbersOf(t, nil, read.GetRecords()); !slices.Equal(got, []int{1}) || !read.GetCut() {
		t.Errorf("Read of warnings and up, one record = %v (cut %t), want record 1, cut", got, read.GetCut())
	}
	for name, c := range map[string]struct{ got, want []string }{
		"components": {read.GetComponents(), []string{"gateway", "telegram"}},
		"sessions":   {read.GetSessions(), []string{"s-early"}},
		"levels":     {read.GetLevels(), []string{"warn", "error"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("Read of warnings and up: %s = %q, want %q", name, c.got, c.want)
		}
	}
}
