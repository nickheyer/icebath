package server

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
)

func TestServicesAndVoiceReportChosenAndResolvedVoice(t *testing.T) {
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
	pr := profile.New(cfg)

	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}

	sp.Register(speech.Services{Speakers: []speech.Voice{
		{Name: "herald", Title: "Herald Voice", Local: true, Ready: func(*speech.Job) bool { return true }},
		{Name: "cloud", Title: "Cloud Voice", Ready: func(*speech.Job) bool { return true }},
	}})

	srv := &service{config: cfg, speech: sp, profiles: pr, lives: map[string]*live{}, host: voice.NewHost(sp)}

	// Under auto, Services reports Voice="" and Speaking="herald", and Voice mirrors Chosen="" with Title="Herald Voice".
	listed, err := srv.Services(context.Background(), &speechv1.ServicesRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if listed.GetVoice() != "" || listed.GetSpeaking() != "herald" {
		t.Fatalf("Services(auto) Voice=%q Speaking=%q, want '' and 'herald'", listed.GetVoice(), listed.GetSpeaking())
	}
	status, err := srv.Voice(context.Background(), &speechv1.VoiceRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if spk := status.GetSpeaking(); spk.GetChosen() != "" || spk.GetVoice() != "herald" || spk.GetTitle() != "Herald Voice" {
		t.Fatalf("Voice(auto).Speaking = %+v, want Chosen='' Voice='herald' Title='Herald Voice'", spk)
	}

	// When explicitly named, Services reports Voice="cloud", and Voice mirrors Chosen="cloud" with Title="Cloud Voice".
	if err := cfg.Set(speechconfig.TTSProvider, "cloud"); err != nil {
		t.Fatal(err)
	}
	listed, err = srv.Services(context.Background(), &speechv1.ServicesRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if listed.GetVoice() != "cloud" {
		t.Fatalf("Services(cloud) Voice=%q, want 'cloud'", listed.GetVoice())
	}
	status, err = srv.Voice(context.Background(), &speechv1.VoiceRequest{Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	if spk := status.GetSpeaking(); spk.GetChosen() != "cloud" || spk.GetVoice() != "cloud" || spk.GetTitle() != "Cloud Voice" {
		t.Fatalf("Voice(cloud).Speaking = %+v, want Chosen='cloud' Voice='cloud' Title='Cloud Voice'", spk)
	}
}
