package speech

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

func testWakeConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("SAMPLE_WAKE_KEY", "")
	cfg := config.New(dir)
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

// TestWakeEngineNormalizationAndEngineStandings verifies WakeEngine normalization, WakeModel detection,
// and unified EngineStanding readiness checks.
func TestWakeEngineNormalizationAndEngineStandings(t *testing.T) {
	cfg := testWakeConfig(t)

	sp := &Speech{config: cfg}
	sp.Registry.host = sp
	sp.Register(Services{Waking: []Engine{
		{Name: "trained", Title: "Trained", Rank: 1, Model: "wake_word.trained.model", Installed: func(*Speech, map[string]string) bool { return true }},
		{Name: "open-kws", Title: "Open KWS", Rank: 2, Open: true, Installed: func(*Speech, map[string]string) bool { return false }},
		{Name: "keyed-kws", Title: "Keyed KWS", Rank: 3, KeyEnv: "SAMPLE_WAKE_KEY", Installed: func(*Speech, map[string]string) bool { return true }},
	}})

	// Mixed-case "Auto" without a configured model file selects the open-vocabulary engine.
	if sp.WakeModel(cfg, nil) {
		t.Fatal("WakeModel = true before any model path is configured")
	}
	eng, ok := sp.WakeEngine(cfg, "Auto", false)
	if !ok || eng.Name != "open-kws" {
		t.Fatalf("WakeEngine(Auto, false) = (%+v, %v), want open-kws", eng, ok)
	}
	if st, ok := sp.EngineStanding(cfg, "open-kws"); !ok || st.Ready || st.Installed || st.State != NotInstalled {
		t.Fatalf("EngineStanding(open-kws) = (%+v, %v), want Ready=false Installed=false State=NotInstalled", st, ok)
	}
	if st, ok := sp.EngineStanding(cfg, "trained"); !ok || st.Ready || st.Model || st.State != NeedsModelFile {
		t.Fatalf("EngineStanding(trained without model) = (%+v, %v), want Ready=false Model=false State=NeedsModelFile", st, ok)
	}
	if st, ok := sp.EngineStanding(cfg, "keyed-kws"); !ok || st.Ready || st.Keyed || st.State != NeedsAccessKey {
		t.Fatalf("EngineStanding(keyed-kws without key) = (%+v, %v), want Ready=false Keyed=false State=NeedsAccessKey", st, ok)
	}

	// Configuring the trained engine's model makes WakeModel true and selects Rank 1 ("trained").
	if err := cfg.Set("wake_word.trained.model", "/tmp/wake.tflite"); err != nil {
		t.Fatal(err)
	}
	if !sp.WakeModel(cfg, nil) {
		t.Fatal("WakeModel(cfg, nil) = false after configuring model")
	}
	if !sp.WakeModel(cfg, map[string]string{"wake_word.trained.model": "/tmp/wake.tflite"}) {
		t.Fatal("WakeModel with explicit settings = false, want true")
	}
	if sp.WakeModel(cfg, map[string]string{}) {
		t.Fatal("WakeModel with empty explicit settings = true, want false")
	}
	if eng, ok = sp.WakeEngine(cfg, speechconfig.AutoWake, sp.WakeModel(cfg, nil)); !ok || eng.Name != "trained" {
		t.Fatalf("WakeEngine(auto, true) = (%+v, %v), want trained", eng, ok)
	}
	if st, ok := sp.EngineStanding(cfg, "trained"); !ok || !st.Ready || st.State != Ready {
		t.Fatalf("EngineStanding(trained with model) = (%+v, %v), want Ready=true State=Ready", st, ok)
	}
}

// TestUnsupportedEngineIsNeverReadyEvenWhenInstalled verifies T172: an engine with Supported=false
// is never marked Ready even when Installed reports true.
func TestUnsupportedEngineIsNeverReadyEvenWhenInstalled(t *testing.T) {
	cfg := testWakeConfig(t)

	sp := &Speech{config: cfg}
	sp.Registry.host = sp
	sp.Register(Services{Waking: []Engine{
		{
			Name:      "unsupported-installed",
			Title:     "Legacy KWS",
			Rank:      1,
			Supported: func(*Speech) bool { return false },
			Installed: func(*Speech, map[string]string) bool { return true },
		},
		{
			Name:      "fallback",
			Title:     "Fallback KWS",
			Rank:      2,
			Open:      true,
			Supported: func(*Speech) bool { return true },
			Installed: func(*Speech, map[string]string) bool { return true },
		},
	}})

	st, ok := sp.EngineStanding(cfg, "unsupported-installed")
	if !ok {
		t.Fatal("EngineStanding(unsupported-installed) not found")
	}
	if st.Ready {
		t.Fatalf("EngineStanding(Supported=false, Installed=true) reported Ready=true: %+v", st)
	}
	if st.Supported || !st.Installed {
		t.Fatalf("Supported=%v Installed=%v, want false/true", st.Supported, st.Installed)
	}
	if st.State != CantRun {
		t.Fatalf("State = %q, want %q", st.State, CantRun)
	}
	if st.Cause == "" || st.Missing == "" || st.Fix == "" {
		t.Fatalf("expected non-empty Cause, Missing, and Fix for unsupported engine: %+v", st)
	}
}

// TestEngineKeyedReadsOnlyTheListeningProfile verifies that a wake engine's access key counts only when the profile of the computer that
// listens holds it: no profile means no key, an engine that needs none is always keyed, and a key counts once the profile's .env has it.
func TestEngineKeyedReadsOnlyTheListeningProfile(t *testing.T) {
	cfg := testWakeConfig(t)
	keyed := Engine{Name: "engine-a", KeyEnv: "SAMPLE_WAKE_KEY"}
	if EngineKeyed(nil, keyed) {
		t.Fatal("an engine counted as keyed on a computer that holds no profile")
	}
	if !EngineKeyed(nil, Engine{Name: "engine-b"}) {
		t.Fatal("an engine that needs no key counted as unkeyed")
	}
	if EngineKeyed(cfg, keyed) {
		t.Fatal("an engine counted as keyed before this computer held its key")
	}
	if err := os.WriteFile(cfg.EnvPath(), []byte("SAMPLE_WAKE_KEY=key-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !EngineKeyed(cfg, keyed) {
		t.Fatal("an engine whose key this computer holds counted as unkeyed")
	}
}

// TestEngineFixesNameSlashCommands verifies that the fix of each unready engine names a slash command a client can run, not a page.
func TestEngineFixesNameSlashCommands(t *testing.T) {
	cfg := testWakeConfig(t)
	sp := &Speech{config: cfg}
	sp.Registry.host = sp
	sp.Register(Services{Waking: []Engine{
		{Name: "absent", Title: "Absent", Installed: func(*Speech, map[string]string) bool { return false }},
		{Name: "locked", Title: "Locked", KeyEnv: "SAMPLE_WAKE_KEY", KeyLink: "https://example.com/keys"},
	}})
	for name, want := range map[string]string{"absent": "/wake install", "locked": "/wake key <key>"} {
		st, ok := sp.EngineStanding(cfg, name)
		if !ok || !strings.Contains(st.Fix, want) || strings.Contains(st.Fix, "Listener") {
			t.Errorf("EngineStanding(%s).Fix = %q, want it to name %s", name, st.Fix, want)
		}
	}
}
