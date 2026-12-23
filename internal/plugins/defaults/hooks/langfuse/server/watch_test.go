package server

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/client"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	langfuseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/langfuse/traces"
	"github.com/lotekrelay/icebath/v2/internal/server"
	langfusev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/langfuse/v1/langfusev1connect"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
)

// langfused returns settings over a folder of the test's own with the Langfuse settings registered, a default profile, and none of the
// environment variables that set or override them.
func langfused(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, name := range []string{"ICEBATH_LANGFUSE_PUBLIC_KEY", "LANGFUSE_PUBLIC_KEY", "ICEBATH_LANGFUSE_SECRET_KEY", "LANGFUSE_SECRET_KEY",
		"ICEBATH_LANGFUSE_BASE_URL", "LANGFUSE_BASE_URL", "LANGFUSE_HOST", "ICEBATH_LANGFUSE_SAMPLE_RATE", "LANGFUSE_SAMPLE_RATE",
		"LANGFUSE_TRACING_ENABLED", "OTEL_SDK_DISABLED", "ICEBATH_LANGFUSE_ENV", "LANGFUSE_TRACING_ENVIRONMENT"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	cfg := config.New(dir)
	langfuseconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestOnlyWhatReadsIsOpenToAnAgent verifies that an agent process may read the trace export state and its changes, and nothing that
// switches, tests or flushes export.
func TestOnlyWhatReadsIsOpenToAnAgent(t *testing.T) {
	want := []string{langfusev1connect.LangfuseServiceStatusProcedure, langfusev1connect.LangfuseServiceWatchProcedure}
	if got := slices.Sorted(slices.Values((&service{}).Reads())); !slices.Equal(got, want) {
		t.Fatalf("Reads() = %v, want %v", got, want)
	}
}

// TestWatchSendsOneStandingPerChange verifies that LangfuseService.Watch sends the standing at once, then exactly one standing for each
// change (a langfuse setting and a traced turn that opens), and nothing while nothing changes.
func TestWatchSendsOneStandingPerChange(t *testing.T) {
	cfg := langfused(t)
	traced := traces.New(cfg, nil)
	srv := server.New(cfg)
	srv.Register(&service{config: cfg, traces: traced})
	watcher := langfusev1connect.NewLangfuseServiceClient(client.InProcess(srv.Services, client.NewIdentity("default")))
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stream, err := watcher.Watch(ctx, &langfusev1.ProfileRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Watch error = %v", err)
	}
	defer stream.Close()
	got := make(chan *langfusev1.Standing, 8)
	go func() {
		defer close(got)
		for {
			answer, err := stream.Receive()
			if err != nil {
				return
			}
			got <- answer.GetStanding()
		}
	}()
	next := func(after string) *langfusev1.Standing {
		t.Helper()
		select {
		case standing, ok := <-got:
			if !ok {
				t.Fatalf("the watch ended before the standing after %s arrived", after)
			}
			return standing
		case <-time.After(10 * time.Second):
			t.Fatalf("no standing arrived after %s", after)
		}
		return nil
	}

	first := next("the watch opened")
	if first.GetEnabled() || first.GetSampleRate() != 1 || first.GetOpen() != 0 || first.GetHeadline() != "Off" ||
		first.GetMark() != statusv1.Mark_MARK_OFF {
		t.Fatalf("first standing = %v, want export off, every message traced and nothing open", first)
	}

	profile := cfg.In("default")
	if err := profile.Set(langfuseconfig.SampleRate, 0.5); err != nil {
		t.Fatal(err)
	}
	sampled := next("the sample rate changed")
	if sampled.GetSampleRate() != 0.5 || sampled.GetOpen() != 0 {
		t.Fatalf("standing after the sample rate changed = %v, want half the messages traced", sampled)
	}

	traced.Prompted(ctx, profile, traces.Of(profile), hooks.Prompt{Session: "session-a", Turn: "turn-a", Message: "Hello."})
	opened := next("a traced turn opened")
	if opened.GetOpen() != 1 || opened.GetSampleRate() != 0.5 {
		t.Fatalf("standing after a traced turn opened = %v, want one open turn", opened)
	}

	select {
	case standing := <-got:
		t.Fatalf("a standing arrived while nothing changed: %v", standing)
	case <-time.After(3 * settle):
	}
}
