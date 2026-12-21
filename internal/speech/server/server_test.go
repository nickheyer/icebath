package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/speech/voice"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
	speechv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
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

func newTestService(t *testing.T) (*service, *config.Config, *speech.Speech, *profile.Profiles) {
	t.Helper()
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
	t.Cleanup(func() { _ = sp.Close() })
	pr := profile.New(cfg)
	t.Cleanup(func() { _ = pr.Close() })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{profile.Default, "work"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use(profile.Default); err != nil {
		t.Fatal(err)
	}
	sp.Register(speech.Services{
		Speakers: []speech.Voice{
			{Name: "herald", Title: "Herald Voice", Local: true, Ready: func(*speech.Job) bool { return true }},
			{Name: "cloud", Title: "Cloud Voice", Ready: func(*speech.Job) bool { return true }},
		},
		Recognizing: []speech.Recognizer{
			{Name: "whisper", Title: "Whisper", Local: true, Rank: 1},
			{Name: "deep", Title: "Deep Speech", Rank: 2},
		},
		Talking: []speech.Talker{
			{Name: "realtime", Title: "Realtime Voice"},
		},
		Waking: []speech.Engine{
			{Name: "sherpa", Title: "Sherpa", Open: true},
			{Name: "openwakeword", Aliases: []string{"oww"}, Title: "openWakeWord"},
		},
	})
	srv := &service{config: cfg, speech: sp, profiles: pr, lives: map[string]*live{}, host: voice.NewHost(sp)}
	return srv, cfg, sp, pr
}

func TestChooseSelectsServicesAndResetsToAutomatic(t *testing.T) {
	srv, cfg, _, _ := newTestService(t)
	ctx := t.Context()

	// Unspecified kind fails validation.
	if _, err := srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Service: "cloud"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Choose(unspecified) err = %v, want InvalidArgument", err)
	}

	// Voice selection normalizes casing, resets on empty or "auto", and rejects unknown names.
	got, err := srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Service: " CLOUD "})
	if err != nil || got.GetService() != "cloud" {
		t.Fatalf("Choose(voice cloud) = (%+v, %v), want service=cloud", got, err)
	}
	if stored := cfg.GetString(speechconfig.TTSProvider); stored != "cloud" {
		t.Fatalf("tts.provider = %q, want cloud", stored)
	}
	if _, err := srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Service: "missing"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Choose(voice missing) err = %v, want InvalidArgument", err)
	}
	got, err = srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Service: ""})
	if err != nil || got.GetService() != "" {
		t.Fatalf("Choose(voice automatic) = (%+v, %v), want empty service", got, err)
	}
	if stored := cfg.GetString(speechconfig.TTSProvider); stored != speechconfig.AutoVoice {
		t.Fatalf("tts.provider after automatic = %q, want %q", stored, speechconfig.AutoVoice)
	}

	// Custom TTS programs can also be selected via Choose.
	if _, err := srv.AddProgram(ctx, &speechv1.AddProgramRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE,
		Name: "custom-tts", Command: "echo {input_path} > {output_path}"}); err != nil {
		t.Fatalf("AddProgram: %v", err)
	}
	got, err = srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_VOICE, Service: "custom-tts"})
	if err != nil || got.GetService() != "custom-tts" {
		t.Fatalf("Choose(custom-tts) = (%+v, %v), want service=custom-tts", got, err)
	}

	// Recognizer selection validates existence and supports Automatic.
	got, err = srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_RECOGNIZER, Service: "whisper"})
	if err != nil || got.GetService() != "whisper" || cfg.GetString(speechconfig.STTProvider) != "whisper" {
		t.Fatalf("Choose(recognizer whisper) = (%+v, %v, stored=%q)", got, err, cfg.GetString(speechconfig.STTProvider))
	}
	if _, err := srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_RECOGNIZER, Service: "missing"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Choose(recognizer missing) err = %v, want InvalidArgument", err)
	}
	got, err = srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_RECOGNIZER, Service: "auto"})
	if err != nil || got.GetService() != "" || cfg.GetString(speechconfig.STTProvider) != speechconfig.AutoRecognizer {
		t.Fatalf("Choose(recognizer auto) = (%+v, %v, stored=%q)", got, err, cfg.GetString(speechconfig.STTProvider))
	}

	// Live voice service selection validates existence and supports Automatic.
	got, err = srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_TALKER, Service: "realtime"})
	if err != nil || got.GetService() != "realtime" || cfg.GetString(speechconfig.LiveService) != "realtime" {
		t.Fatalf("Choose(talker realtime) = (%+v, %v, stored=%q)", got, err, cfg.GetString(speechconfig.LiveService))
	}
	if _, err := srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_TALKER, Service: "missing"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("Choose(talker missing) err = %v, want InvalidArgument", err)
	}
	got, err = srv.Choose(ctx, &speechv1.ChooseRequest{Profile: profile.Default, Kind: speechv1.Kind_KIND_TALKER, Service: ""})
	if err != nil || got.GetService() != "" || cfg.GetString(speechconfig.LiveService) != speechconfig.AutoLive {
		t.Fatalf("Choose(talker automatic) = (%+v, %v, stored=%q)", got, err, cfg.GetString(speechconfig.LiveService))
	}

	// Config guards reject unknown names and preserve valid environment references.
	if err := cfg.Change(speechconfig.TTSProvider, "missing"); err == nil {
		t.Fatal("cfg.Change(tts.provider, missing) succeeded, want error")
	}
	t.Setenv("ICEBATH_TEST_VOICE", "cloud")
	if err := cfg.Change(speechconfig.TTSProvider, "${ICEBATH_TEST_VOICE}"); err != nil {
		t.Fatalf("cfg.Change(tts.provider, env ref): %v", err)
	}
	if stored := cfg.Stored(speechconfig.TTSProvider); stored != "${ICEBATH_TEST_VOICE}" {
		t.Fatalf("stored tts.provider = %v, want ${ICEBATH_TEST_VOICE}", stored)
	}
	t.Setenv("ICEBATH_TEST_VOICE", "ghost")
	if err := cfg.Change(speechconfig.TTSProvider, "${ICEBATH_TEST_VOICE}"); err == nil ||
		!strings.Contains(err.Error(), "${ICEBATH_TEST_VOICE}") || strings.Contains(err.Error(), "ghost") {
		t.Fatalf("cfg.Change(tts.provider, invalid env ref) = %v, want error quoting reference only", err)
	}
	if err := cfg.Change(speechconfig.TTSProvider, nil); err != nil {
		t.Fatalf("cfg.Change(tts.provider, nil): %v", err)
	}
}

func TestSetWakeUpdatesProviderAndPhraseAtomically(t *testing.T) {
	srv, cfg, _, _ := newTestService(t)
	ctx := t.Context()
	str := func(s string) *string { return &s }

	// Calling SetWake without provider or phrase fails validation.
	if _, err := srv.SetWake(ctx, &speechv1.SetWakeRequest{Profile: profile.Default}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetWake(empty) err = %v, want InvalidArgument", err)
	}

	// Provider accepts canonical engine names, aliases, and automatic reset.
	got, err := srv.SetWake(ctx, &speechv1.SetWakeRequest{Profile: profile.Default, Provider: str("oww")})
	if err != nil || got.GetProvider() != "openwakeword" || got.GetPhrase() != speechconfig.DefaultPhrase {
		t.Fatalf("SetWake(provider oww) = (%+v, %v), want provider=openwakeword phrase=%q", got, err, speechconfig.DefaultPhrase)
	}
	if stored := cfg.GetString(speechconfig.WakeProvider); stored != "openwakeword" {
		t.Fatalf("wake_word.provider = %q, want openwakeword", stored)
	}

	// Phrase normalizes whitespace and casing, and empty restores the profile default.
	got, err = srv.SetWake(ctx, &speechv1.SetWakeRequest{Profile: profile.Default, Phrase: str("  Hey   Nova  ")})
	if err != nil || got.GetProvider() != "openwakeword" || got.GetPhrase() != "hey nova" {
		t.Fatalf("SetWake(phrase) = (%+v, %v), want provider=openwakeword phrase='hey nova'", got, err)
	}
	got, err = srv.SetWake(ctx, &speechv1.SetWakeRequest{Profile: profile.Default, Phrase: str("   ")})
	if err != nil || got.GetPhrase() != speechconfig.DefaultPhrase {
		t.Fatalf("SetWake(reset phrase) = (%+v, %v), want phrase=%q", got, err, speechconfig.DefaultPhrase)
	}
	got, err = srv.SetWake(ctx, &speechv1.SetWakeRequest{Profile: "work", Phrase: str("")})
	if err != nil || got.GetPhrase() != "hey work" {
		t.Fatalf("SetWake(work reset phrase) = (%+v, %v), want phrase='hey work'", got, err)
	}

	// Invalid inputs fail without mutating either setting.
	for _, bad := range []string{"hey\x00bot", "!!!", strings.Repeat("a", 121)} {
		if _, err := srv.SetWake(ctx, &speechv1.SetWakeRequest{Profile: profile.Default, Provider: str("sherpa"), Phrase: str(bad)}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("SetWake(bad phrase %q) err = %v, want InvalidArgument", bad, err)
		}
		if stored := cfg.GetString(speechconfig.WakeProvider); stored != "openwakeword" {
			t.Fatalf("wake_word.provider mutated on failed SetWake: got %q, want openwakeword", stored)
		}
	}
	if _, err := srv.SetWake(ctx, &speechv1.SetWakeRequest{Profile: profile.Default, Provider: str("unknown"), Phrase: str("hey studio")}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("SetWake(unknown provider) err = %v, want InvalidArgument", err)
	}
	if stored := cfg.GetString(speechconfig.WakePhrase); stored != "" {
		t.Fatalf("wake_word.phrase mutated on failed SetWake: got %q, want empty", stored)
	}

	// Valid provider and phrase update together atomically.
	got, err = srv.SetWake(ctx, &speechv1.SetWakeRequest{Profile: profile.Default, Provider: str("sherpa"), Phrase: str("Hey Studio")})
	if err != nil || got.GetProvider() != "sherpa" || got.GetPhrase() != "hey studio" {
		t.Fatalf("SetWake(both) = (%+v, %v), want provider=sherpa phrase='hey studio'", got, err)
	}
	got, err = srv.SetWake(ctx, &speechv1.SetWakeRequest{Profile: profile.Default, Provider: str("")})
	if err != nil || got.GetProvider() != speechconfig.AutoWake || got.GetPhrase() != "hey studio" {
		t.Fatalf("SetWake(auto provider) = (%+v, %v), want provider=auto phrase='hey studio'", got, err)
	}

	// Config guards validate wake settings directly as well.
	if err := cfg.Change(speechconfig.WakeProvider, "unknown"); err == nil {
		t.Fatal("cfg.Change(wake_word.provider, unknown) succeeded, want error")
	}
	if err := cfg.Change(speechconfig.WakePhrase, "!!!"); err == nil {
		t.Fatal("cfg.Change(wake_word.phrase, !!!) succeeded, want error")
	}
}

func TestSpeechGuardsProtectMutatingProcedures(t *testing.T) {
	guards := (&service{}).Guards()
	for _, procedure := range []string{
		speechv1connect.SpeechServiceAddProgramProcedure,
		speechv1connect.SpeechServiceChangeProgramProcedure,
		speechv1connect.SpeechServiceRemoveProgramProcedure,
		speechv1connect.SpeechServiceChooseProcedure,
		speechv1connect.SpeechServiceSetWakeProcedure,
	} {
		if guards[procedure] != server.CanLower {
			t.Errorf("Guards()[%s] = %q, want %q", procedure, guards[procedure], server.CanLower)
		}
	}
}
