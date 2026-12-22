package audio

import (
	"runtime"
	"slices"
	"strings"
	"testing"
)

// soundless clears the variables that point at a sound server.
func soundless(t *testing.T) {
	t.Helper()
	for _, name := range []string{"PULSE_SERVER", "PIPEWIRE_REMOTE", "PULSE_RUNTIME_PATH", "SSH_TTY", "SSH_CONNECTION", "WSL_DISTRO_NAME"} {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
}

func TestDetectOverSSHWithoutASoundServer(t *testing.T) {
	soundless(t)
	t.Setenv("SSH_CLIENT", "192.0.2.1 50000 22")
	env := Detect()
	if !env.SSH || env.Forwarded {
		t.Fatalf("SSH %t forwarded %t, want an SSH session with no sound server", env.SSH, env.Forwarded)
	}
	at := slices.IndexFunc(env.Problems, func(p Problem) bool { return strings.Contains(p.Cause, "over SSH") })
	if at < 0 || env.Available {
		t.Fatalf("problems %+v, want the SSH problem and no availability", env.Problems)
	}
	if p := env.Problems[at]; !strings.Contains(p.Fix, "PULSE_SERVER") || !strings.Contains(p.Detail, "export PULSE_SERVER") {
		t.Fatalf("the SSH problem %+v does not tell how to reach a sound server", p)
	}
}

func TestDetectOverSSHWithAForwardedSoundServer(t *testing.T) {
	soundless(t)
	t.Setenv("SSH_CLIENT", "192.0.2.1 50000 22")
	t.Setenv("PULSE_SERVER", "tcp:192.0.2.1:4713")
	env := Detect()
	if !env.Forwarded || !slices.ContainsFunc(env.Notices, func(n string) bool { return strings.Contains(n, "over SSH") }) {
		t.Fatalf("forwarded %t notices %v, want the SSH notice for a forwarded sound server", env.Forwarded, env.Notices)
	}
	if slices.ContainsFunc(env.Problems, func(p Problem) bool { return strings.Contains(p.Cause, "over SSH") }) {
		t.Fatalf("problems %+v hold the SSH problem although the sound server is forwarded", env.Problems)
	}
}

func TestProblemSentence(t *testing.T) {
	p := Problem{Cause: "the sound system failed to start", Fix: "Error: none."}
	if got := p.Sentence(); got != "The sound system failed to start. Error: none." {
		t.Fatalf("Sentence() = %q", got)
	}
	if fix := PortAudioProblem().Fix; fix == "" || !strings.HasSuffix(fix, ".") {
		t.Fatalf("PortAudioProblem().Fix = %q, want an install sentence", fix)
	}
}

func TestPlayersForThisSystem(t *testing.T) {
	list := players("speech.wav")
	var names []string
	for _, argv := range list {
		if !strings.Contains(strings.Join(argv, " "), "speech.wav") {
			t.Fatalf("player %v is not given the file", argv)
		}
		names = append(names, argv[0])
	}
	if !slices.Contains(names, "ffplay") {
		t.Fatalf("players %v, want ffplay among them", names)
	}
	switch runtime.GOOS {
	case "darwin":
		if names[0] != "afplay" || deviceOutput() {
			t.Fatalf("players %v, want afplay first and no PortAudio output on a Mac", names)
		}
	case "windows":
		if names[0] != "powershell.exe" {
			t.Fatalf("players %v, want PowerShell first for a WAV file on Windows", names)
		}
	case "linux":
		if names[len(names)-1] != "aplay" {
			t.Fatalf("players %v, want aplay last on Linux", names)
		}
	}
}
