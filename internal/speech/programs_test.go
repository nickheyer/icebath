package speech

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
)

// Programs of yours that read text aloud, in the settings of a profile whose settings file holds the text, written once as icebath writes
// it so a write after it changes only what it writes; the programs, the settings and the path of the file. The services there are edge,
// which is icebath's, and every program of yours that runs a command, wherever it sits, as the services of programs are found; they are the
// voices the choice of a service takes, so a pin of one of them holds
func programmed(t *testing.T, text string) (Programs, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := (&Speech{}).SpeechPrograms()
	p.names = func(cfg *config.Config) map[string]bool {
		out := map[string]bool{"edge": false}
		for _, key := range []string{p.Table, p.Section} {
			for name, entry := range cast.ToStringMap(cfg.Stored(key)) {
				if held, ok := entry.(map[string]any); ok && held["command"] != nil {
					out[Normal(name)] = true
				}
			}
		}
		return out
	}
	voices := func(values *config.Config) []config.Option {
		var out []config.Option
		for _, name := range slices.Sorted(maps.Keys(p.names(values))) {
			out = append(out, config.Option{Value: name, Title: name})
		}
		return out
	}
	none := func(*config.Config) []config.Option { return nil }
	speechconfig.Register(cfg, voices, none, none, none, func() []config.Option { return nil })
	cfg.Guard(p.Table, p.Guard())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return p, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The program in use with a reference in its command and its voice, another beside it, and one of old sitting directly under tts, each with
// a comment
const ours = "tts:\n  provider: mine\n  # a program of old\n  legacy:\n    command: old -o {output_path} {input_path} ${OLD_FLAGS}\n" +
	"    voice: ${OLD_VOICE}\n  providers:\n    # the first\n    mine:\n" +
	"      command: say -o {output_path} -f {input_path} --key ${SAY_KEY}\n      voice: ${SAY_VOICE}\n" +
	"    # the second\n    other:\n      command: other {input_path} {output_path}\n"

func TestRenameKeepsTheProgramInPlace(t *testing.T) {
	p, cfg, path := programmed(t, ours)
	t.Setenv("SAY_KEY", "a-key-never-written")
	before := file(t, path)
	chosen, err := p.Rename(cfg, "mine", "yours")
	if err != nil || !chosen {
		t.Fatalf("renamed: %v %v", chosen, err)
	}
	// The program keeps its place, its comment and its references, and the choice of it follows it
	want := strings.Replace(strings.Replace(before, "    mine:\n", "    yours:\n", 1), "  provider: mine\n", "  provider: yours\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A name as it is already is no change, and still says whether the program is chosen
	if chosen, err := p.Rename(cfg, "yours", "yours"); err != nil || !chosen {
		t.Fatalf("renamed to its own name: %v %v", chosen, err)
	}
	// A program that is not chosen leaves the choice as it is
	before = file(t, path)
	if chosen, err := p.Rename(cfg, "other", "another"); err != nil || chosen {
		t.Fatalf("renamed the other: %v %v", chosen, err)
	}
	if got, want := file(t, path), strings.Replace(before, "    other:\n", "    another:\n", 1); got != want {
		t.Fatalf("renamed the other, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestSettingsRenameFollowsTheChoice(t *testing.T) {
	_, cfg, path := programmed(t, ours)
	before := file(t, path)
	// The settings rename a program in place through the guard of the table, which has the choice follow it
	if err := cfg.Rename(speechconfig.TTSCommands+".mine", "yours"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(strings.Replace(before, "    mine:\n", "    yours:\n", 1), "  provider: mine\n", "  provider: yours\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("renamed through the settings, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A name a service has, a name another program has, a name no program can have and the table itself are refused, the file as it was
	before = file(t, path)
	for _, rename := range [][2]string{{"yours", "edge"}, {"yours", "other"}, {"yours", "legacy"}, {"yours", "providers"}} {
		if err := cfg.Rename(speechconfig.TTSCommands+"."+rename[0], rename[1]); err == nil {
			t.Fatalf("renamed %s to %s", rename[0], rename[1])
		}
	}
	if err := cfg.Rename(speechconfig.TTSCommands, "programs"); err == nil {
		t.Fatal("the table of programs was renamed")
	}
	// A field renamed so the program has no command is refused; one the program runs without is renamed in place
	if err := cfg.Rename(speechconfig.TTSCommands+".yours.command", "cmd"); err == nil {
		t.Fatal("the command of a program was renamed away")
	}
	if got := file(t, path); got != before {
		t.Fatalf("refused renames changed the file:\n%s", got)
	}
	if err := cfg.Rename(speechconfig.TTSCommands+".yours.voice", "model"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      voice: ${SAY_VOICE}\n", "      model: ${SAY_VOICE}\n", 1); got != want {
		t.Fatalf("a field renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A program the settings hold nothing of is no rename
	if err := cfg.Rename(speechconfig.TTSCommands+".missing", "found"); err != nil {
		t.Fatal(err)
	}
}

func TestRenameMovesAProgramOfOld(t *testing.T) {
	p, cfg, path := programmed(t, strings.Replace(ours, "provider: mine", "provider: legacy", 1))
	before := file(t, path)
	chosen, err := p.Rename(cfg, "legacy", "moved")
	if err != nil || !chosen {
		t.Fatalf("renamed: %v %v", chosen, err)
	}
	// The program leaves tts for the table as it is written, references and all, the choice following it and the rest of the file as it was
	if got := cfg.Stored(speechconfig.TTSCommands + ".moved"); !reflect.DeepEqual(got, map[string]any{
		"command": "old -o {output_path} {input_path} ${OLD_FLAGS}", "voice": "${OLD_VOICE}"}) {
		t.Fatalf("the program is kept as %v", got)
	}
	if cfg.Stored(speechconfig.TTS+".legacy") != nil {
		t.Fatal("the program stayed where it was")
	}
	got := file(t, path)
	rest := strings.Replace(before, "  # a program of old\n  legacy:\n    command: old -o {output_path} {input_path} ${OLD_FLAGS}\n"+
		"    voice: ${OLD_VOICE}\n", "", 1)
	rest = strings.Replace(rest, "  provider: legacy\n", "  provider: moved\n", 1)
	if !inOrder(rest, got) || strings.Contains(got, "legacy") {
		t.Fatalf("moved, the file reads\n%s", got)
	}
}

func TestRenameOfOldRefusedWhole(t *testing.T) {
	p, cfg, path := programmed(t, ours)
	// Something that is no program under the new name already is never written over
	if err := cfg.Set(speechconfig.TTSCommands+".taken", "not a program"); err != nil {
		t.Fatal(err)
	}
	before := file(t, path)
	if _, err := p.Rename(cfg, "legacy", "taken"); err == nil {
		t.Fatal("a program of old was moved over something else")
	}
	// A program of old the administrator pins a part of is left where it is, the pin staying there
	managed := filepath.Join(os.Getenv(config.ManagedDirEnv), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(managed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managed, []byte("tts:\n  legacy:\n    voice: pinned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := p.Rename(cfg, "legacy", "moved")
	if locked, ok := errors.AsType[*config.LockedError](err); !ok || locked == nil {
		t.Fatalf("a pinned program of old was moved: %v", err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("refused moves changed the file:\n%s", got)
	}
}

func TestRenameRefusedWhenTheChoiceCantFollow(t *testing.T) {
	p, cfg, path := programmed(t, ours)
	managed := filepath.Join(os.Getenv(config.ManagedDirEnv), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(managed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managed, []byte("tts:\n  provider: mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := file(t, path)
	if _, err := p.Rename(cfg, "mine", "yours"); err == nil {
		t.Fatal("the program chosen was renamed while its choice is pinned")
	}
	if got := file(t, path); got != before {
		t.Fatalf("a refused rename changed the file:\n%s", got)
	}
	// One the choice does not name is renamed
	if _, err := p.Rename(cfg, "other", "another"); err != nil {
		t.Fatal(err)
	}
}

func TestChangeWritesThatFieldAlone(t *testing.T) {
	p, cfg, path := programmed(t, ours)
	before := file(t, path)
	// A field of a program of old is written by its own key, the rest of the program and its comment as written
	if err := p.Change(cfg, "legacy", "voice", "${NEW_VOICE}"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "    voice: ${OLD_VOICE}\n", "    voice: ${NEW_VOICE}\n", 1); got != want {
		t.Fatalf("a field of a program of old changed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A change that leaves the program unable to run is refused, wherever it sits
	if err := p.Change(cfg, "legacy", "command", "old"); err == nil {
		t.Fatal("a program of old was left without its placeholders")
	}
	if err := p.Change(cfg, "mine", "command", "say"); err == nil {
		t.Fatal("a program was left without its placeholders")
	}
	if err := p.Change(cfg, "mine", "", "x"); err == nil {
		t.Fatal("a field with no name was changed")
	}
	before = file(t, path)
	if err := p.Change(cfg, "mine", "voice", "${OTHER_VOICE}"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      voice: ${SAY_VOICE}\n", "      voice: ${OTHER_VOICE}\n", 1); got != want {
		t.Fatalf("a field of a program changed, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestProgramsAreJudgedAsTheyRun(t *testing.T) {
	_, cfg, _ := programmed(t, ours)
	// A command written as a reference runs as the variable it names, so it is judged so, and kept as written
	t.Setenv("SAY_COMMAND", "say -o {output_path} {input_path}")
	if err := cfg.Change(speechconfig.TTSCommands+".ref", map[string]any{"command": "${SAY_COMMAND}"}); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored(speechconfig.TTSCommands + ".ref.command"); got != "${SAY_COMMAND}" {
		t.Fatalf("the command is kept as %v", got)
	}
	if err := cfg.Change(speechconfig.TTSCommands+".bad", map[string]any{"command": "${NO_SUCH_COMMAND}"}); err == nil {
		t.Fatal("a command that reads as nothing was kept")
	}
}

func TestKeyFindsAProgramInAnyCase(t *testing.T) {
	p, cfg, _ := programmed(t, strings.Replace(ours, "    mine:\n", "    Mine:\n", 1))
	if got := p.Key(cfg, "mine"); got != speechconfig.TTSCommands+".Mine" {
		t.Fatalf("the program is found under %q", got)
	}
	if got := p.Key(cfg, "legacy"); got != speechconfig.TTS+".legacy" {
		t.Fatalf("the program of old is found under %q", got)
	}
	if got := p.Key(cfg, "provider"); got != "" {
		t.Fatalf("a setting of tts is found as a program under %q", got)
	}
}

// Whether every line of the text before is a line of the text after, in the same order
func inOrder(before, after string) bool {
	lines := strings.Split(after, "\n")
	at := 0
	for line := range strings.SplitSeq(before, "\n") {
		for at < len(lines) && lines[at] != line {
			at++
		}
		if at == len(lines) {
			return false
		}
		at++
	}
	return true
}
