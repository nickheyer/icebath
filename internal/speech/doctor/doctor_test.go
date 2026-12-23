package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

func TestVoiceCheckReportsUnknownUnreadyAndReady(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	pk := packages.New(cfg)
	tm := terminal.New(cfg, nil)
	providers := provider.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	ax := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	sp := speech.New(cfg, pk, tm, &providers.Registry, new(credentials.Registry), new(transport.Registry), ax, nil, new(tools.Registry))

	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	ready := false
	sp.Register(speech.Services{Speakers: []speech.Voice{
		{Name: "bench", Title: "Bench", Local: true, Ready: func(*speech.Job) bool { return ready }},
	}})

	c := checks{speech: sp}

	// Unknown tts.provider yields Fail with key "unknown" and a Repair resetting to auto.
	if err := cfg.Set(speechconfig.TTSProvider, "nobody"); err != nil {
		t.Fatal(err)
	}
	findings, err := c.voice(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Status != doctor.Fail || findings[0].Key != "unknown" || findings[0].Repair == nil {
		t.Fatalf("unknown voice findings = %+v, want single Fail finding with key unknown and Repair", findings)
	}
	msg, err := findings[0].Repair(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "Replies now use the first ready voice") {
		t.Errorf("Repair message = %q, want 'Replies now use the first ready voice'", msg)
	}
	if got := cfg.GetString(speechconfig.TTSProvider); got != speechconfig.AutoVoice {
		t.Errorf("tts.provider after Repair = %q, want %q", got, speechconfig.AutoVoice)
	}

	// Auto with nothing ready yields key "none": Note while speak_replies is off, Fail when on.
	findings, err = c.voice(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Key != "none" || findings[0].Status != doctor.Note {
		t.Fatalf("auto none (speak_replies off) = %+v, want Note with key none", findings)
	}
	if err := cfg.Set(speechconfig.SpeakReplies, true); err != nil {
		t.Fatal(err)
	}
	findings, err = c.voice(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Key != "none" || findings[0].Status != doctor.Fail {
		t.Fatalf("auto none (speak_replies on) = %+v, want Fail with key none", findings)
	}

	// Ready voice yields Good.
	ready = true
	findings, err = c.voice(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Status != doctor.Good {
		t.Fatalf("ready voice findings = %+v, want single Good finding", findings)
	}
}
