package service

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	configapi "github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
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

func testWhisperJob(t *testing.T) (*whisper, *speech.Job) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(configapi.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(configapi.ManagedSystemEnv, "")
	t.Setenv(speechconfig.LocalCommandEnv, "")
	cfg := configapi.New(dir)
	pk := packages.New(cfg)
	hk := hooks.New(cfg)
	tm := terminal.New(cfg, hk)
	providers := provider.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	sp := speech.New(cfg, pk, tm, &providers.Registry, &credentials.New().Registry, &transport.New(cfg).Registry,
		helpers, hk, &tools.New(cfg, nil).Registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		cfg.Close()
	})
	return &whisper{packages: pk}, sp.Job(cfg)
}

func TestBundledAndProgramArgvPreserveSpecialPaths(t *testing.T) {
	binary := "/opt/whisper tools/whisper-cli"
	weights := `/tmp/my weights/model "v1" 'a' {x}.bin`
	vad := `/tmp/vad dir/vad {y}.bin`
	audio := `/tmp/my recordings/clip's "1".wav`
	output := `/tmp/out dir`

	got := bundledArgs(binary, weights, vad, audio, output, "en")
	want := []string{
		binary,
		"-m", weights,
		"-f", audio,
		"-l", "en",
		"-t", "4",
		"-bs", "5",
		"-bo", "5",
		"-ng",
		"-nt",
		"-otxt",
		"-of", filepath.Join(output, "transcript"),
		"--vad",
		"-vm", vad,
		"-vsd", "500",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("bundledArgs = %q, want %q", got, want)
	}

	withoutModel := programArgs("/usr/bin/whisper", audio, output, "en", "")
	wantNoModel := []string{"/usr/bin/whisper", audio, "--output_format", "txt", "--output_dir", output, "--language", "en"}
	if !slices.Equal(withoutModel, wantNoModel) {
		t.Fatalf("programArgs(no model) = %q, want %q", withoutModel, wantNoModel)
	}

	withModel := programArgs("/usr/bin/whisper", audio, output, "en", "model-a")
	wantWithModel := []string{"/usr/bin/whisper", audio, "--model", "model-a", "--output_format", "txt", "--output_dir", output, "--language", "en"}
	if !slices.Equal(withModel, wantWithModel) {
		t.Fatalf("programArgs(with model) = %q, want %q", withModel, wantWithModel)
	}
}

func TestCustomTemplateRunsThroughShellTemplate(t *testing.T) {
	w, job := testWhisperJob(t)

	// Unknown placeholders fail cleanly through ShellTemplate's *speech.ValueError.
	if err := job.Config.Set(speechconfig.LocalCommand, `tool -f {unknown}`); err != nil {
		t.Fatal(err)
	}
	audio := filepath.Join(t.TempDir(), "sample.wav")
	if err := os.WriteFile(audio, []byte("RIFF0000WAVE"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := w.transcribe(context.Background(), job, audio, speech.Hints{})
	if bad.Success || !strings.Contains(bad.Error, "{unknown}") {
		t.Fatalf("transcribe(unknown placeholder) = %+v, want failure naming {unknown}", bad)
	}

	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell template execution test runs on Unix")
	}

	// Custom template with ${HOME} and quoted paths delivers placeholder values unchanged via ShellTemplate.
	spacedDir := filepath.Join(t.TempDir(), "my 'clips' {x}")
	if err := os.MkdirAll(spacedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	specialAudio := filepath.Join(spacedDir, "clip '1' {y}.wav")
	if err := os.WriteFile(specialAudio, []byte("RIFF0000WAVE"), 0o600); err != nil {
		t.Fatal(err)
	}
	template := `_="${HOME}" && printf '%s' "{input_path}" > "{output_dir}/transcript.txt"`
	if err := job.Config.Set(speechconfig.LocalCommand, template); err != nil {
		t.Fatal(err)
	}
	res := w.transcribe(context.Background(), job, specialAudio, speech.Hints{Language: "en", Model: "model-a"})
	if !res.Success {
		t.Fatalf("transcribe(custom template) failed: %+v", res)
	}
	if res.Text != specialAudio {
		t.Fatalf("transcribe(custom template) text = %q, want %q", res.Text, specialAudio)
	}
}
