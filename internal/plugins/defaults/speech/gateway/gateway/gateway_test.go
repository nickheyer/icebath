package gateway

import (
	"context"
	"errors"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Test TTS voice that writes text to disk and streams space-separated words as PCM.
var parrot = speech.Voice{Name: "parrot", Title: "Parrot",
	Synthesize: func(_ context.Context, _ *speech.Job, request speech.Request) (string, error) {
		return request.Path, os.WriteFile(request.Path, []byte("spoken: "+request.Text), 0o600)
	},
	Stream: &speech.Stream{Open: func(_ context.Context, _ *speech.Job, text string) (*speech.PCM, error) {
		if strings.Contains(text, "unspeakable") {
			return nil, errors.New("synthesis error")
		}
		var chunks iter.Seq2[[]byte, error] = func(yield func([]byte, error) bool) {
			for _, word := range strings.Fields(text) {
				if !yield([]byte(word), nil) {
					return
				}
			}
		}
		return &speech.PCM{Rate: 24000, Chunks: chunks}, nil
	}}}

// Test TTS voice supporting transcoded Opus voice notes.
var lark = speech.Voice{Name: "lark", Title: "Lark", Opus: speech.TranscodedOpus,
	Synthesize: func(_ context.Context, _ *speech.Job, request speech.Request) (string, error) {
		return request.Path, os.WriteFile(request.Path, []byte("sung: "+request.Text), 0o600)
	}}

// Test recognizers: a local file-reading recognizer and a failing cloud recognizer.
var (
	listener = speech.Recognizer{Name: "listener", Title: "Listener", Local: true, Rank: 1,
		Transcribe: func(_ context.Context, _ *speech.Job, path string, _ speech.Hints) speech.Transcript {
			data, err := os.ReadFile(path)
			switch said := string(data); {
			case err != nil:
				return speech.Failure(err.Error())
			case said == "static":
				return speech.Transcript{Success: true, NoSpeech: true}
			default:
				return speech.Transcript{Success: true, Text: said, Provider: "listener"}
			}
		}}
	distant = speech.Recognizer{Name: "distant", Title: "Distant", Cloud: true,
		Transcribe: func(context.Context, *speech.Job, string, speech.Hints) speech.Transcript {
			return speech.Failure("The service is down.")
		}}
)

// played records streamed TTS clips and chunks.
type played struct {
	mu     sync.Mutex
	clips  []string
	words  []string
	closed chan bool
}

func (p *played) Clip(format string, rate int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clips = append(p.clips, format)
	return nil
}

func (p *played) Write(data []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.words = append(p.words, string(data))
	return nil
}

func (p *played) Close(cut bool) error {
	p.closed <- cut
	return nil
}

// said returns all written chunks joined by spaces.
func (p *played) said() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.words, " ")
}

// wires maps platform names to their preferred voice-note formats.
type wires map[string]string

func (wires) Voices(*config.Config) []speech.Voice              { return nil }
func (wires) Recognizers(*config.Config) []speech.Recognizer    { return nil }
func (wires) Engines(*config.Config) []speech.Engine            { return nil }
func (wires) ChatApps(*config.Config) []config.Option           { return nil }
func (w wires) VoiceFormat(_ *config.Config, app string) string { return w[app] }

// speaking initializes a test speech instance and profile directory.
func speaking(t *testing.T) (*speech.Speech, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	providers := provider.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	hk := hooks.New(cfg)
	sp := speech.New(cfg, packages.New(cfg), terminal.New(cfg, hk), &providers.Registry, &credentials.New().Registry, &transport.New(cfg).Registry,
		helpers, hk, &tools.New(cfg, nil).Registry)
	sp.Register(speech.Services{Speakers: []speech.Voice{parrot, lark}, Recognizing: []speech.Recognizer{listener, distant}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]any{speechconfig.TTSProvider: "parrot", speechconfig.STTProvider: "listener", speechconfig.StreamingMinLen: 1} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { cfg.Close() })
	return sp, cfg, dir
}

func TestSpeechOfTheChats(t *testing.T) {
	sp, cfg, dir := speaking(t)
	bridge := chats{speech: sp}
	if _, ok := any(bridge).(gateway.Speech); !ok {
		t.Fatal("chats is no gateway.Speech, so the gateway cannot take it as the speech of the chat apps")
	}
	ctx := context.Background()
	recording := func(name, says string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(says), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// Transcribe audio using the configured recognizer, treating no-speech results as empty.
	for says, want := range map[string]string{" what now ": "what now", "static": ""} {
		if got, err := bridge.Transcribe(ctx, cfg, recording("note.ogg", says), false); err != nil || got != want {
			t.Fatalf("got %q, %v; want %q", got, err, want)
		}
	}
	if _, err := bridge.Transcribe(ctx, cfg, recording("note.txt", "words"), false); err == nil {
		t.Fatal("expected error for unsupported recording extension")
	}
	// Cloud STT failure falls back to the local recognizer.
	if err := cfg.Set(speechconfig.STTProvider, "distant"); err != nil {
		t.Fatal(err)
	}
	if got, err := bridge.Transcribe(ctx, cfg, recording("live.wav", "still heard"), true); err != nil || got != "still heard" {
		t.Fatalf("got %q, %v; want %q", got, err, "still heard")
	}
	// Synthesize strips markdown formatting and produces an audio file.
	if !bridge.Speaks(cfg) {
		t.Fatal("expected Speaks to be true")
	}
	files, err := bridge.Speak(ctx, cfg, "testapp", "It is **noon**.")
	if err != nil || len(files) != 1 || files[0].Kind != gateway.Audio || files[0].Size == 0 {
		t.Fatalf("Speak failed: %+v, %v", files, err)
	}
	if data, err := os.ReadFile(files[0].Path); err != nil || string(data) != "spoken: It is noon." {
		t.Fatalf("unexpected synthesized file content %q, %v", data, err)
	}
	if err := cfg.Set(speechconfig.TTSProvider, "nobody"); err != nil {
		t.Fatal(err)
	}
	if bridge.Speaks(cfg) {
		t.Fatal("expected Speaks to be false for unknown provider")
	}
	if err := cfg.Set(speechconfig.TTSProvider, "parrot"); err != nil {
		t.Fatal(err)
	}
	// Streaming TTS processes complete sentences and drops buffered fragments on Restart.
	room := &played{closed: make(chan bool, 1)}
	reading := bridge.Read(ctx, cfg, "testapp", room)
	reading.Feed("First one. Sec")
	reading.Feed("ond one. Third")
	reading.Restart()
	reading.Feed("Other words here")
	reading.Flush()
	reading.Feed("Last of all. ")
	reading.Close(false)
	select {
	case cut := <-room.closed:
		if cut {
			t.Fatal("expected cut to be false on normal Close")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for reading to close")
	}
	if got := room.said(); got != "First one. Other words here Last of all." || !slices.Contains(room.clips, "pcm") {
		t.Fatalf("unexpected playback %q, clips=%q", got, room.clips)
	}
	// Aborting playback prevents further output, and a sentence the voice cannot synthesize is skipped while the rest is read.
	cut := &played{closed: make(chan bool, 1)}
	reading = bridge.Read(ctx, cfg, "testapp", cut)
	reading.Close(true)
	reading.Feed("Too late. ")
	if !<-cut.closed || cut.said() != "" {
		t.Fatalf("aborted reading unexpectedly played %q", cut.said())
	}
	failing := &played{closed: make(chan bool, 1)}
	reading = bridge.Read(ctx, cfg, "testapp", failing)
	reading.Feed("An unspeakable thing. And more after it. ")
	reading.Close(false)
	if <-failing.closed || failing.said() != "And more after it." {
		t.Fatalf("reading past a sentence the voice could not synthesize played %q, want only the sentence after it", failing.said())
	}
}

// Mock ffmpeg script that prepends format headers and fails on files containing "broken".
const ffmpeg = `#!/bin/sh
for out; do :; done
from=""
last=""
for arg; do
	if [ "$last" = "-i" ]; then from="$arg"; fi
	last="$arg"
done
if grep -q broken "$from"; then echo "no sound in it" >&2; exit 1; fi
case "$out" in
	*.ogg) printf 'OggS............................OpusHead of ' > "$out" ;;
	*.m4a) printf '....ftypM4A  of ' > "$out" ;;
	*.amr) printf '#!AMR\nof ' > "$out" ;;
esac
cat "$from" >> "$out"
`

func TestVoiceMessagesOfTheChats(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mock ffmpeg uses a POSIX shell script")
	}
	sp, cfg, dir := speaking(t)
	programs := filepath.Join(dir, "programs")
	if err := os.MkdirAll(programs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(programs, "ffmpeg"), []byte(ffmpeg), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", programs+string(os.PathListSeparator)+os.Getenv("PATH"))
	bridge := chats{speech: sp}
	ctx := context.Background()
	file := func(name, holds string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(holds), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	scratch := terminal.Scratch(cfg.ProfileDir("default"))
	// Transcoding converts audio to the requested voice-note format inside the profile scratch folder.
	song := file("song.mp3", "ID3 a song")
	for format, begins := range map[string]string{"ogg": "OggS", "m4a": "....ftyp", "amr": "#!AMR\n", ".OGG": "OggS"} {
		made, ok := bridge.Voiced(ctx, cfg, song, format)
		if !ok || made == song || filepath.Dir(made) != scratch || !strings.EqualFold(filepath.Ext(made), "."+strings.TrimPrefix(format, ".")) {
			t.Fatalf("Voiced(%s) returned %q, %v", format, made, ok)
		}
		if data, err := os.ReadFile(made); err != nil || !strings.HasPrefix(string(data), begins) || !strings.HasSuffix(string(data), "of ID3 a song") {
			t.Errorf("Voiced(%s) produced %q, %v", format, data, err)
		}
		// Files already in the target format are returned unchanged.
		if again, ok := bridge.Voiced(ctx, cfg, made, format); !ok || again != made {
			t.Errorf("Voiced(%s) re-transcoded %q, %v", format, again, ok)
		}
		os.Remove(made)
	}
	// Ogg Vorbis is transcoded to Ogg Opus for voice notes.
	vorbis := file("old.ogg", "OggS............................\x01vorbis")
	if made, ok := bridge.Voiced(ctx, cfg, vorbis, "ogg"); !ok || made == vorbis {
		t.Errorf("expected Ogg Vorbis to be transcoded, got %q, %v", made, ok)
	} else {
		os.Remove(made)
	}
	// Unsupported formats, missing inputs, and ffmpeg failures return false without leaving temp files.
	for what, try := range map[string][2]string{"unsupported format": {song, "silk"}, "empty format": {song, ""},
		"missing input": {filepath.Join(dir, "none.mp3"), "ogg"}, "corrupt input": {file("bad.mp3", "broken"), "ogg"}} {
		if made, ok := bridge.Voiced(ctx, cfg, try[0], try[1]); ok || made != "" {
			t.Errorf("%s returned %q", what, made)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(scratch, "voice-*")); len(left) != 0 {
		t.Errorf("unexpected leftover temp files: %q", left)
	}
	// TTS output respects each platform's preferred voice-note format.
	sp.Register(wires{"pigeon": "ogg", "wire": "amr"})
	if err := cfg.Set(speechconfig.TTSProvider, "lark"); err != nil {
		t.Fatal(err)
	}
	for app, marked := range map[string]bool{"pigeon": true, "wire": true, "telegram": true, "testapp": false} {
		job := sp.Job(cfg)
		job.Platform = app
		made := job.TextToSpeech(ctx, speech.Call{Text: "It is noon."})
		if !made.Success || strings.HasPrefix(made.MediaTag, "[[audio_as_voice]]") != marked {
			t.Errorf("TextToSpeech(%s) MediaTag=%q, err=%v", app, made.MediaTag, made.Error)
		}
		// Ogg Opus is generated directly when supported by the platform.
		if ogg := strings.HasSuffix(made.FilePath, ".ogg"); ogg != (app == "pigeon" || app == "telegram") || made.VoiceCompatible != ogg {
			t.Errorf("TextToSpeech(%s) FilePath=%q, VoiceCompatible=%v", app, made.FilePath, made.VoiceCompatible)
		}
		for _, path := range made.FilePaths {
			os.Remove(path)
		}
	}
	// Providers without Opus support still emit audio files for non-Opus platforms.
	if err := cfg.Set(speechconfig.TTSProvider, "parrot"); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"pigeon", "wire"} {
		job := sp.Job(cfg)
		job.Platform = app
		made := job.TextToSpeech(ctx, speech.Call{Text: "It is noon."})
		if !made.Success || strings.HasPrefix(made.MediaTag, "[[audio_as_voice]]") != (app == "wire") || made.VoiceCompatible {
			t.Errorf("TextToSpeech(%s) MediaTag=%q, err=%v", app, made.MediaTag, made.Error)
		}
		for _, path := range made.FilePaths {
			os.Remove(path)
		}
	}
	if speech.VoiceNoteType("ogg") != "audio/ogg" || speech.VoiceNoteType(".M4A") != "audio/mp4" || speech.VoiceNoteType("amr") != "audio/amr" ||
		speech.VoiceNoteType("silk") != "" {
		t.Error("VoiceNoteType returned unexpected MIME types")
	}
}
