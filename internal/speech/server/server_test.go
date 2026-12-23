package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/voice"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	speechv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/speech/v1/speechv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/vad"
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

	srv := &service{config: cfg, speech: sp, profiles: pr, lives: map[string]*live{}, voice: voice.New(sp, cfg, pr, nil)}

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
	vo := voice.New(sp, cfg, pr, nil)
	t.Cleanup(func() { _ = vo.Close() })
	srv := &service{config: cfg, speech: sp, profiles: pr, lives: map[string]*live{}, voice: vo}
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
		speechv1connect.SpeechServiceInstallEngineProcedure,
	} {
		if guards[procedure] != server.CanLower {
			t.Errorf("Guards()[%s] = %q, want %q", procedure, guards[procedure], server.CanLower)
		}
	}
	voiceGuards := (&voiceService{}).Guards()
	for _, procedure := range []string{speechv1connect.VoiceServiceStartHereProcedure, speechv1connect.VoiceServiceStopHereProcedure} {
		if voiceGuards[procedure] != server.CanLower {
			t.Errorf("Guards()[%s] = %q, want %q", procedure, voiceGuards[procedure], server.CanLower)
		}
	}
}

func TestListenTranscribesTheWholeRecordingOfARecognizerThatDoesNotStream(t *testing.T) {
	srv, cfg, sp, _ := newTestService(t)
	recordings := make(chan *speech.Wave, 1)
	sp.Register(speech.Services{Recognizing: []speech.Recognizer{{Name: "scribe", Title: "Scribe", Local: true, Rank: 1,
		Transcribe: func(_ context.Context, _ *speech.Job, path string, _ speech.Hints) speech.Transcript {
			w, err := speech.ReadWave(path)
			if err != nil {
				return speech.Failure(err.Error())
			}
			recordings <- w
			return speech.Recognizer{Name: "scribe"}.Heard("take a note")
		}}}})
	if err := cfg.Set(speechconfig.STTProvider, "scribe"); err != nil {
		t.Fatal(err)
	}
	services := connect.NewServer()
	srv.Mount(services)
	client := speechv1connect.NewSpeechServiceClient(connect.NewClient(connectinprocess.New(services)))
	ctx := t.Context()
	scratch := terminal.Scratch(cfg.ProfileDir(profile.Default))
	kept := func() []string {
		found, err := filepath.Glob(filepath.Join(scratch, "icebath-dictation-*"))
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	open := func() (speechv1connect.SpeechServiceListenClientStream, string) {
		t.Helper()
		stream, err := client.Listen(ctx, &speechv1.ListenRequest{Profile: profile.Default, Rate: speech.LiveRate, Endpoint: true})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { stream.Close() })
		first, err := stream.Receive()
		if opened := first.GetOpened(); err != nil || opened.GetId() == "" || opened.GetProvider() != "scribe" {
			t.Fatalf("the first event = (%v, %v), want a session to feed, opened with the scribe", first, err)
		}
		return stream, first.GetOpened().GetId()
	}
	feed := func(id string, level int16, length time.Duration) {
		t.Helper()
		piece := make([]int16, speech.LiveRate/10)
		for i := range piece {
			piece[i] = level
		}
		for range int(length / (100 * time.Millisecond)) {
			if _, err := client.Feed(ctx, &speechv1.FeedRequest{Id: id, Pcm: vad.Bytes(piece)}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// The server ends the audio once the user went quiet, and the end transcribes all of it at once.
	stream, id := open()
	feed(id, 1000, time.Second)
	feed(id, 0, 4*time.Second)
	if ended, err := stream.Receive(); err != nil || !ended.GetEnded() {
		t.Fatalf("after the user went quiet = (%v, %v), want the server's end of speech", ended, err)
	}
	if _, err := client.Feed(ctx, &speechv1.FeedRequest{Id: id, End: true}); err != nil {
		t.Fatal(err)
	}
	last, err := stream.Receive()
	if final := last.GetFinal(); err != nil || !final.GetSuccess() || final.GetText() != "take a note" || final.GetProvider() != "scribe" {
		t.Fatalf("the last event = (%v, %v), want the scribe's transcript of the recording", last, err)
	}
	select {
	case w := <-recordings:
		if w.Rate != speech.LiveRate || w.Channels != 1 || w.Width != 2 || len(w.Frames) != 5*speech.LiveRate*2 {
			t.Fatalf("the recording is %d Hz, %d channels, %d bytes per sample and %d bytes long, want all 5 seconds fed as 16 kHz mono PCM",
				w.Rate, w.Channels, w.Width, len(w.Frames))
		}
	default:
		t.Fatal("the recognizer was given no recording")
	}
	if found := kept(); len(found) != 0 {
		t.Fatalf("recordings left behind: %v", found)
	}

	// A cancelled dictation drops its recording.
	stream, id = open()
	feed(id, 1000, 500*time.Millisecond)
	if _, err := client.Feed(ctx, &speechv1.FeedRequest{Id: id, Cancel: true}); err != nil {
		t.Fatal(err)
	}
	if last, err := stream.Receive(); err != nil || last.GetFinal().GetError() != "cancelled" {
		t.Fatalf("after a cancel = (%v, %v), want the cancelled transcript", last, err)
	}
	if found := kept(); len(found) != 0 {
		t.Fatalf("a cancelled recording was left behind: %v", found)
	}

	// A profile that cannot transcribe is refused at once, with why and what fixes it.
	if err := cfg.Set(speechconfig.STTEnabled, false); err != nil {
		t.Fatal(err)
	}
	refused, err := client.Listen(ctx, &speechv1.ListenRequest{Profile: profile.Default, Rate: speech.LiveRate})
	if err == nil {
		t.Cleanup(func() { refused.Close() })
		_, err = refused.Receive()
	}
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "Transcribe is off") {
		t.Fatalf("Listen with transcription off = %v, want FailedPrecondition saying that Transcribe is off", err)
	}
}

func TestMicrophonesAndSpeakersSelectTheSettingsDevice(t *testing.T) {
	found := []voice.AudioDevice{
		{Name: "USB Mic", Host: "ALSA", Value: "USB Mic, ALSA", Index: 3},
		{Name: "USB Mic", Host: "PulseAudio", Value: "USB Mic, PulseAudio", Index: 4},
		{Name: "Built-in", Host: "ALSA", Default: true, Value: "Built-in", Index: 5},
	}
	for _, c := range []struct {
		held    string
		at      int
		warning string
	}{
		{"", 2, ""},
		{"built-in", 2, ""},
		{"usb pulse", 1, ""},
		{"USB Mic", -1, "matches 2 devices"},
		{"nothing here", -1, "does not match any listed device"},
		{"4", 1, "uses device index 4"},
	} {
		picked := voice.Select(found, c.held, c.held, "Microphone (wake_word.input_device)", "Wake word detection")
		if picked.At != c.at || !strings.Contains(picked.Warning, c.warning) || c.warning == "" && picked.Warning != "" {
			t.Errorf("Select(%q) = %+v, want device %d and a warning with %q", c.held, picked, c.at, c.warning)
		}
	}
}
