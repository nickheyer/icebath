package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/diagnostics"
	diagnosticsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/diagnostics/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/diagnostics/v1/diagnosticsv1connect"
)

// TestDumpsAndProfilesAnswerARepeatOnce verifies that a HeapDump sent again with the same request ID gets the first dump and writes no
// other, that a CpuProfile sent again gets the first profile without recording again, and that another request ID, and none, write and
// record anew.
func TestDumpsAndProfilesAnswerARepeatOnce(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	s := &service{diagnostics: diagnostics.New(cfg)}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	// A client in this process is on the computer that runs icebath.
	services := connect.NewServer()
	diagnosticsv1connect.RegisterDiagnosticsServiceHandler(services, s)
	c := diagnosticsv1connect.NewDiagnosticsServiceClient(connect.NewClient(connectinprocess.New(services)))
	ctx := t.Context()

	dump := func(id string) (*diagnosticsv1.HeapDumpResponse, error) {
		return c.HeapDump(ctx, &diagnosticsv1.HeapDumpRequest{RequestId: id})
	}
	first, err := dump("request-a")
	if err != nil || first.GetDump().GetFacts() == "" {
		t.Fatalf("HeapDump = %v, %v, want a dump", first, err)
	}
	if again, err := dump("request-a"); err != nil || !proto.Equal(first, again) || s.diagnostics.Newest().Facts != first.GetDump().GetFacts() {
		t.Errorf("HeapDump sent again with its request ID = %v, %v (newest %s), want the first dump and no other",
			again, err, s.diagnostics.Newest().Facts)
	}
	for _, id := range []string{"request-b", ""} {
		before := s.diagnostics.Newest().Facts
		if other, err := dump(id); err != nil || other.GetDump().GetFacts() == before || s.diagnostics.Newest().Facts == before {
			t.Errorf("HeapDump with request ID %q = %v, %v, want a dump of its own", id, other, err)
		}
	}

	profile := func(id string) (*diagnosticsv1.CpuProfileResponse, error) {
		return c.CpuProfile(ctx, &diagnosticsv1.CpuProfileRequest{Duration: durationpb.New(100 * time.Millisecond), RequestId: id})
	}
	recorded, err := profile("request-a")
	if err != nil || recorded.GetPath() == "" {
		t.Fatalf("CpuProfile = %v, %v, want a profile", recorded, err)
	}
	if again, err := profile("request-a"); err != nil || !proto.Equal(recorded, again) {
		t.Errorf("CpuProfile sent again with its request ID = %v, %v, want the first profile", again, err)
	}
	for _, id := range []string{"request-b", ""} {
		// Every recording takes its own time to the nanosecond, so a profile recorded again answers apart from the first.
		if other, err := profile(id); err != nil || proto.Equal(other, recorded) {
			t.Errorf("CpuProfile with request ID %q = %v, %v, want a recording of its own", id, other, err)
		}
	}
}
