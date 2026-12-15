package voice

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
)

// A wake engine's access key counts only when the profile as this computer holds it carries the key, the keys the engine reads when it
// starts here; a computer that holds no such profile has no key, whatever keys the server reported.
func TestAWakeKeyCountsOnlyOnTheComputerThatListens(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("SAMPLE_WAKE_KEY", "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	keyed := speech.Engine{Name: "engine-a", KeyEnv: "SAMPLE_WAKE_KEY"}
	if Keyed(nil, keyed) {
		t.Fatal("an engine counted as keyed on a computer that holds no profile")
	}
	if !Keyed(nil, speech.Engine{Name: "engine-b"}) {
		t.Fatal("an engine that needs no key counted as unkeyed")
	}
	if Keyed(cfg, keyed) {
		t.Fatal("an engine counted as keyed before this computer held its key")
	}
	if err := os.WriteFile(cfg.EnvPath(), []byte("SAMPLE_WAKE_KEY=key-a\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !Keyed(cfg, keyed) {
		t.Fatal("an engine whose key this computer holds counted as unkeyed")
	}
}

// TestVoiceEngineStandingRejectsUnsupportedInstalled verifies voice.EngineStanding and voice.Listener
// delegate to speech's unified standing rules so Supported=false && Installed=true is never Ready.
func TestVoiceEngineStandingRejectsUnsupportedInstalled(t *testing.T) {
	sp := &speech.Speech{}
	unsupported := speech.Engine{
		Name:      "legacy",
		Title:     "Legacy",
		Supported: func(*speech.Speech) bool { return false },
		Installed: func(*speech.Speech, map[string]string) bool { return true },
	}
	st := EngineStanding(sp, nil, &speechv1.Wake{Phrase: "hey icebath"}, unsupported)
	if st.State != speech.CantRun || st.Cause == "" {
		t.Fatalf("voice.EngineStanding(Supported=false, Installed=true) = %+v, want CantRun with cause", st)
	}
}
