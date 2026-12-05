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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/speech"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// A voice that writes what it is asked to say into the file, and says it as PCM a word at a time
var parrot = speech.Voice{Name: "parrot", Title: "Parrot",
	Synthesize: func(_ context.Context, _ *speech.Job, request speech.Request) (string, error) {
		return request.Path, os.WriteFile(request.Path, []byte("spoken: "+request.Text), 0o600)
	},
	Stream: &speech.Stream{Open: func(_ context.Context, _ *speech.Job, text string) (*speech.PCM, error) {
		if strings.Contains(text, "unspeakable") {
			return nil, errors.New("the voice lost its words")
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

// A voice whose files become Opus in Ogg where an app plays that as a voice message
var lark = speech.Voice{Name: "lark", Title: "Lark", Opus: speech.TranscodedOpus,
	Synthesize: func(_ context.Context, _ *speech.Job, request speech.Request) (string, error) {
		return request.Path, os.WriteFile(request.Path, []byte("sung: "+request.Text), 0o600)
	}}

// A recognizer of this computer that hears what the file holds, and one on the network that hears nothing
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

// What a room plays of a reply read aloud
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

// The words played so far, as one line
func (p *played) said() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.words, " ")
}

// Chat apps that say which kind of file each plays as a voice message, by the name of the app
type wires map[string]string

func (wires) Voices(*config.Config) []speech.Voice              { return nil }
func (wires) Recognizers(*config.Config) []speech.Recognizer    { return nil }
func (wires) Engines(*config.Config) []speech.Engine            { return nil }
func (wires) ChatApps(*config.Config) []config.Option           { return nil }
func (w wires) VoiceFormat(_ *config.Config, app string) string { return w[app] }

// Speech with the test's voice and recognizers, over the settings of a profile of the test's own in the folder given back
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
	var _ gateway.Speech = bridge
	ctx := context.Background()
	recording := func(name, says string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(says), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	// A recording is heard by the recognizer of the profile, and silence is nothing said
	for says, want := range map[string]string{" what now ": "what now", "static": ""} {
		if got, err := bridge.Transcribe(ctx, cfg, recording("note.ogg", says), false); err != nil || got != want {
			t.Fatalf("heard %q, %v, want %q", got, err, want)
		}
	}
	if _, err := bridge.Transcribe(ctx, cfg, recording("note.txt", "words"), false); err == nil {
		t.Fatal("a file that is no recording was heard")
	}
	// A service on the network that fails gives way to the recognizer of this computer
	if err := cfg.Set(speechconfig.STTProvider, "distant"); err != nil {
		t.Fatal(err)
	}
	if got, err := bridge.Transcribe(ctx, cfg, recording("live.wav", "still heard"), true); err != nil || got != "still heard" {
		t.Fatalf("heard %q, %v", got, err)
	}
	// A reply is read into a file the chat is sent, its markup left out
	if !bridge.Speaks(cfg) {
		t.Fatal("the voice of the profile can't speak")
	}
	files, err := bridge.Speak(ctx, cfg, "testapp", "It is **noon**.")
	if err != nil || len(files) != 1 || files[0].Kind != gateway.Audio || files[0].Size == 0 {
		t.Fatalf("spoke %+v, %v", files, err)
	}
	if data, err := os.ReadFile(files[0].Path); err != nil || string(data) != "spoken: It is noon." {
		t.Fatalf("the file says %q, %v", data, err)
	}
	if err := cfg.Set(speechconfig.TTSProvider, "nobody"); err != nil {
		t.Fatal(err)
	}
	if bridge.Speaks(cfg) {
		t.Fatal("a voice nobody has speaks")
	}
	if err := cfg.Set(speechconfig.TTSProvider, "parrot"); err != nil {
		t.Fatal(err)
	}
	// A reply is read aloud a sentence at a time while it is written. A sentence is whole once the word after it came, and what was
	// taken and not read yet goes when the message is written again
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
			t.Fatal("a reading that ended was cut")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the reading never ended")
	}
	if got := room.said(); got != "First one. Other words here Last of all." || !slices.Contains(room.clips, "pcm") {
		t.Fatalf("played %q as %q", got, room.clips)
	}
	// A reading that is cut plays nothing more, and one whose voice fails ends
	cut := &played{closed: make(chan bool, 1)}
	reading = bridge.Read(ctx, cfg, "testapp", cut)
	reading.Close(true)
	reading.Feed("Too late. ")
	if !<-cut.closed || cut.said() != "" {
		t.Fatalf("a cut reading played %q", cut.said())
	}
	failing := &played{closed: make(chan bool, 1)}
	reading = bridge.Read(ctx, cfg, "testapp", failing)
	reading.Feed("An unspeakable thing. And more after it. ")
	reading.Close(false)
	if <-failing.closed || failing.said() != "" {
		t.Fatalf("a failing voice played %q", failing.said())
	}
}

// A program that stands in for ffmpeg: it writes what a file of the kind asked for begins with, and after it what the file it was
// given holds, and fails for a file that holds the word broken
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
		t.Skip("the stand-in for ffmpeg is a shell script")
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
	// A recording of another kind is made into the kind asked for, in a passing file of the profile
	song := file("song.mp3", "ID3 a song")
	for format, begins := range map[string]string{"ogg": "OggS", "m4a": "....ftyp", "amr": "#!AMR\n", ".OGG": "OggS"} {
		made, ok := bridge.Voiced(ctx, cfg, song, format)
		if !ok || made == song || filepath.Dir(made) != scratch || !strings.EqualFold(filepath.Ext(made), "."+strings.TrimPrefix(format, ".")) {
			t.Fatalf("a voice message of the kind %s was made at %q, %v", format, made, ok)
		}
		if data, err := os.ReadFile(made); err != nil || !strings.HasPrefix(string(data), begins) || !strings.HasSuffix(string(data), "of ID3 a song") {
			t.Errorf("the voice message of the kind %s holds %q, %v", format, data, err)
		}
		// What is of the kind already is the voice message as it is
		if again, ok := bridge.Voiced(ctx, cfg, made, format); !ok || again != made {
			t.Errorf("a voice message of the kind %s was made again at %q, %v", format, again, ok)
		}
		os.Remove(made)
	}
	// Sound of another kind in Ogg is no voice message yet, and is made into one
	vorbis := file("old.ogg", "OggS............................\x01vorbis")
	if made, ok := bridge.Voiced(ctx, cfg, vorbis, "ogg"); !ok || made == vorbis {
		t.Errorf("other sound in Ogg was taken for a voice message: %q, %v", made, ok)
	} else {
		os.Remove(made)
	}
	// Nothing is made of a kind nothing makes, of a recording that is not there, or of one ffmpeg makes nothing of, and nothing of
	// a try is left behind
	for what, try := range map[string][2]string{"a kind nothing makes": {song, "silk"}, "no kind": {song, ""},
		"a recording that is not there": {filepath.Join(dir, "none.mp3"), "ogg"}, "a recording that holds no sound": {file("bad.mp3", "broken"), "ogg"}} {
		if made, ok := bridge.Voiced(ctx, cfg, try[0], try[1]); ok || made != "" {
			t.Errorf("%s gave %q", what, made)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(scratch, "voice-*")); len(left) != 0 {
		t.Errorf("tries left %q behind", left)
	}
	// Speech reads a reply into what the app plays as a voice message, as what connects the app says it plays
	sp.Register(wires{"pigeon": "ogg", "wire": "amr"})
	if err := cfg.Set(speechconfig.TTSProvider, "lark"); err != nil {
		t.Fatal(err)
	}
	for app, marked := range map[string]bool{"pigeon": true, "wire": true, "telegram": true, "testapp": false} {
		job := sp.Job(cfg)
		job.Platform = app
		made := job.TextToSpeech(ctx, speech.Call{Text: "It is noon."})
		if !made.Success || strings.HasPrefix(made.MediaTag, "[[audio_as_voice]]") != marked {
			t.Errorf("what was read for %s is told as %q, %v", app, made.MediaTag, made.Error)
		}
		// Opus in Ogg is made as it is read where the app plays that, and any other kind as the reply is sent
		if ogg := strings.HasSuffix(made.FilePath, ".ogg"); ogg != (app == "pigeon" || app == "telegram") || made.VoiceCompatible != ogg {
			t.Errorf("what was read for %s is kept at %q, a voice message as it is: %v", app, made.FilePath, made.VoiceCompatible)
		}
		for _, path := range made.FilePaths {
			os.Remove(path)
		}
	}
	// A voice that gives no voice messages is sent as the sound it is, whatever the app plays
	if err := cfg.Set(speechconfig.TTSProvider, "parrot"); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"pigeon", "wire"} {
		job := sp.Job(cfg)
		job.Platform = app
		made := job.TextToSpeech(ctx, speech.Call{Text: "It is noon."})
		if !made.Success || strings.HasPrefix(made.MediaTag, "[[audio_as_voice]]") != (app == "wire") || made.VoiceCompatible {
			t.Errorf("what a plain voice read for %s is told as %q, %v", app, made.MediaTag, made.Error)
		}
		for _, path := range made.FilePaths {
			os.Remove(path)
		}
	}
	if speech.VoiceNoteType("ogg") != "audio/ogg" || speech.VoiceNoteType(".M4A") != "audio/mp4" || speech.VoiceNoteType("amr") != "audio/amr" ||
		speech.VoiceNoteType("silk") != "" {
		t.Error("the media types of the kinds of voice message are told wrong")
	}
}
