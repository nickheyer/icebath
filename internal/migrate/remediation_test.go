package migrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

func testMigrateConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// Verify Shown() redacts credentials embedded in Provider.Address, Server.URL, and Server.Command/Args.
func TestShownRedactsCredentialsInProviderAndServerAddresses(t *testing.T) {
	secretKey := "sk-proj-1234567890abcdefghijklmnopqrstuvwxyz"
	prov := Thing{Value: Provider{
		Name:    "custom",
		Address: "https://user:" + secretKey + "@gateway.example.test/v1?api_key=" + secretKey,
	}}
	if got := prov.Shown(); strings.Contains(got, secretKey) {
		t.Fatalf("Provider.Shown() leaked credential: %q", got)
	}

	urlSrv := Thing{Value: Server{
		Name: "remote-mcp",
		URL:  "https://admin:" + secretKey + "@mcp.example.test/sse?token=" + secretKey,
	}}
	if got := urlSrv.Shown(); strings.Contains(got, secretKey) {
		t.Fatalf("Server(URL).Shown() leaked credential: %q", got)
	}

	cmdSrv := Thing{Value: Server{
		Name:    "local-mcp",
		Command: "npx",
		Args:    []string{"-y", "mcp-client", "--api-key=" + secretKey},
	}}
	if got := cmdSrv.Shown(); strings.Contains(got, secretKey) {
		t.Fatalf("Server(Command).Shown() leaked credential: %q", got)
	}
}

// Verify partial Undo failure preserves undone status as Done, clears Landed on succeeded items,
// retains the import folder, and marks Undone on a retry once the failing item succeeds.
func TestPartialUndoPreservesRetryability(t *testing.T) {
	cfg := testMigrateConfig(t)
	m := New(cfg, nil, nil)

	failSecond := true
	undoneCalls := []string{}
	m.Register(Landers{{
		Kind: Setting{}.Kind(),
		Undo: func(_ context.Context, _ *config.Config, landed Landed, _ Earlier) (string, error) {
			undoneCalls = append(undoneCalls, landed.Said)
			if landed.Said == "second" && failSecond {
				return "", errors.New("temporary write error")
			}
			return "reverted " + landed.Said, nil
		},
	}})

	impID := "20261213-010000-sample"
	folder := Folder(cfg, impID)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, reportName), []byte("# report\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rec := Record{
		Version: recordVersion,
		Imports: []Import{{
			ID:     impID,
			Source: "sample",
			Title:  "Sample",
			Place:  "/tmp/sample",
			At:     time.Now().UTC(),
			State:  Done,
			Things: map[string]Held{
				"setting/first":  {Kind: Setting{}.Kind(), Title: "First", Turn: 1, Landed: &Landed{Said: "first"}},
				"setting/second": {Kind: Setting{}.Kind(), Title: "Second", Turn: 2, Landed: &Landed{Said: "second"}},
			},
		}},
	}
	if err := write(cfg, rec); err != nil {
		t.Fatal(err)
	}

	res, err := m.Undo(t.Context(), cfg, "sample", "", impID, nil)
	if err != nil {
		t.Fatalf("first Undo returned unexpected fatal error: %v", err)
	}
	if res.Failed != 1 {
		t.Fatalf("first Undo Failed = %d, want 1", res.Failed)
	}
	stored, err := Read(cfg)
	if err != nil {
		t.Fatal(err)
	}
	imp, ok := stored.Import(impID)
	if !ok || imp.State == Undone {
		t.Fatalf("import state after partial undo = %q, want %q", imp.State, Done)
	}
	if imp.Things["setting/first"].Landed != nil {
		t.Fatal("succeeded item setting/first kept non-nil Landed")
	}
	if imp.Things["setting/second"].Landed == nil {
		t.Fatal("failed item setting/second lost its Landed record")
	}
	if _, statErr := os.Stat(folder); err != nil || statErr != nil {
		t.Fatalf("import folder removed despite partial failure: %v", statErr)
	}

	// Retry after resolving the failure: only setting/second should run, and the import then transitions to Undone.
	failSecond = false
	undoneCalls = nil
	res, err = m.Undo(t.Context(), cfg, "sample", "", impID, nil)
	if err != nil || res.Failed != 0 {
		t.Fatalf("retry Undo = (%+v, %v), want 0 failures", res, err)
	}
	if !slices.Equal(undoneCalls, []string{"second"}) {
		t.Fatalf("retry Undo called %v, want [second]", undoneCalls)
	}
	stored, err = Read(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if imp, _ = stored.Import(impID); imp.State != Undone {
		t.Fatalf("import state after retry = %q, want %q", imp.State, Undone)
	}
}

// Verify Plan expands Preset into With/Without before Source.Read runs, and BotThings respects Without for BotRun.
func TestPresetExpandsBeforeSourceReadAndBotThingsHonorsWithout(t *testing.T) {
	cfg := testMigrateConfig(t)
	m := New(cfg, nil, nil)

	var seenAsk Ask
	m.Register(Sources{{
		Name:    "bot-source",
		Title:   "Bot Source",
		Options: BotOptions("Bot Source"),
		Presets: []Preset{
			{Name: "safe", Title: "Safe", Options: []string{BotIdentity, BotMemory}},
			{Name: "full", Title: "Full", Options: []string{BotIdentity, BotRoutines, BotRun}},
		},
		Find: func(*config.Config) []Place { return []Place{{Path: "/virtual", Label: "virtual"}} },
		Read: func(_ context.Context, _ *config.Config, _ Place, ask Ask) (Setup, error) {
			seenAsk = ask
			return BotThings("Bot Source", "bots", []Bot{{
				Name:         "helper",
				Instructions: "Stay concise.",
				Routines:     []Routine{{Name: "daily", Instruction: "Summarize logs", Schedule: "0 9 * * *"}},
			}}, ask), nil
		},
	}})

	plan, err := m.Plan(t.Context(), cfg, Ask{Source: "bot-source", Place: "/virtual", Preset: "safe"})
	if err != nil {
		t.Fatalf("Plan(safe) failed: %v", err)
	}
	if !slices.Contains(seenAsk.Without, BotRun) || !slices.Contains(seenAsk.Without, BotRoutines) {
		t.Fatalf("safe preset did not populate seenAsk.Without before Read: %+v", seenAsk)
	}
	for _, item := range plan.Items {
		if job, isJob := item.Thing.Value.(Job); isJob && (!job.Paused || item.Take) {
			t.Fatalf("safe preset produced active or taken routine job: %+v", item)
		}
	}

	// Explicit Without: [BotRun] overrides full preset so routines remain paused.
	planFullPaused, err := m.Plan(t.Context(), cfg, Ask{Source: "bot-source", Place: "/virtual", Preset: "full", Without: []string{BotRun}})
	if err != nil {
		t.Fatalf("Plan(full without BotRun) failed: %v", err)
	}
	foundPaused := false
	for _, item := range planFullPaused.Items {
		if job, isJob := item.Thing.Value.(Job); isJob {
			foundPaused = true
			if !job.Paused {
				t.Fatalf("expected routine job to stay paused when Without includes BotRun: %+v", job)
			}
		}
	}
	if !foundPaused {
		t.Fatal("expected routine job item in full plan")
	}
}
