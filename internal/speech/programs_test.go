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

	"github.com/lotekrelay/icebath/v2/internal/config"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
)

// programmed initializes a test Config with speech programs validation and writes YAML text to config.yaml.
func programmed(t *testing.T, text string) (Programs, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := (&Speech{}).SpeechPrograms()
	p.names = func(cfg *config.Config) map[string]bool {
		out := map[string]bool{"herald": false}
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

// Sample YAML fixture with a selected provider, a sibling provider, and a top-level TTS program entry with comments.
const ours = "tts:\n  provider: mine\n  # top-level program\n  legacy:\n    command: old -o {output_path} {input_path} ${OLD_FLAGS}\n" +
	"    voice: ${OLD_VOICE}\n  providers:\n    # the first\n    mine:\n" +
	"      command: say -o {output_path} -f {input_path} --key ${SAY_KEY}\n      voice: ${SAY_VOICE}\n" +
	"    # the second\n    other:\n      command: other {input_path} {output_path}\n"

func TestRenameKeepsTheProgramInPlace(t *testing.T) {
	p, cfg, path := programmed(t, ours)
	t.Setenv("SAY_KEY", "a-key-never-written")
	before := file(t, path)
	chosen, err := p.Rename(cfg, "mine", "yours")
	if err != nil || !chosen {
		t.Fatalf("Rename returned (%v, %v)", chosen, err)
	}
	// Program stays in place with its comments and env references, and provider selection updates.
	want := strings.Replace(strings.Replace(before, "    mine:\n", "    yours:\n", 1), "  provider: mine\n", "  provider: yours\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("after rename, config = \n%s\nwant\n%s", got, want)
	}
	// Renaming to the same name is a no-op and reports selection state.
	if chosen, err := p.Rename(cfg, "yours", "yours"); err != nil || !chosen {
		t.Fatalf("no-op Rename returned (%v, %v)", chosen, err)
	}
	// Renaming an unselected program leaves provider selection unchanged.
	before = file(t, path)
	if chosen, err := p.Rename(cfg, "other", "another"); err != nil || chosen {
		t.Fatalf("unselected Rename returned (%v, %v)", chosen, err)
	}
	if got, want := file(t, path), strings.Replace(before, "    other:\n", "    another:\n", 1); got != want {
		t.Fatalf("after unselected rename, config =\n%s\nwant\n%s", got, want)
	}
}

func TestSettingsRenameFollowsTheChoice(t *testing.T) {
	_, cfg, path := programmed(t, ours)
	before := file(t, path)
	// Renaming via config.Rename triggers the guard and updates the selected provider.
	if err := cfg.Rename(speechconfig.TTSCommands+".mine", "yours"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(strings.Replace(before, "    mine:\n", "    yours:\n", 1), "  provider: mine\n", "  provider: yours\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("after config.Rename, config =\n%s\nwant\n%s", got, want)
	}
	// Conflicting, reserved, or table-level renames fail without modifying the file.
	before = file(t, path)
	for _, rename := range [][2]string{{"yours", "herald"}, {"yours", "other"}, {"yours", "legacy"}, {"yours", "providers"}} {
		if err := cfg.Rename(speechconfig.TTSCommands+"."+rename[0], rename[1]); err == nil {
			t.Fatalf("expected error renaming %s to %s", rename[0], rename[1])
		}
	}
	if err := cfg.Rename(speechconfig.TTSCommands, "programs"); err == nil {
		t.Fatal("expected error renaming providers table")
	}
	// Renaming the required command field fails; renaming optional fields succeeds in place.
	if err := cfg.Rename(speechconfig.TTSCommands+".yours.command", "cmd"); err == nil {
		t.Fatal("expected error renaming required command field")
	}
	if got := file(t, path); got != before {
		t.Fatalf("rejected renames modified file:\n%s", got)
	}
	if err := cfg.Rename(speechconfig.TTSCommands+".yours.voice", "model"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      voice: ${SAY_VOICE}\n", "      model: ${SAY_VOICE}\n", 1); got != want {
		t.Fatalf("after field rename, config =\n%s\nwant\n%s", got, want)
	}
	// Renaming a missing program key is a no-op.
	if err := cfg.Rename(speechconfig.TTSCommands+".missing", "found"); err != nil {
		t.Fatal(err)
	}
}

func TestRenameMovesAProgramOfOld(t *testing.T) {
	p, cfg, path := programmed(t, strings.Replace(ours, "provider: mine", "provider: legacy", 1))
	before := file(t, path)
	chosen, err := p.Rename(cfg, "legacy", "moved")
	if err != nil || !chosen {
		t.Fatalf("Rename returned (%v, %v)", chosen, err)
	}
	// Relocated entry moves from tts into tts.providers with env references intact and updates provider choice.
	if got := cfg.Stored(speechconfig.TTSCommands + ".moved"); !reflect.DeepEqual(got, map[string]any{
		"command": "old -o {output_path} {input_path} ${OLD_FLAGS}", "voice": "${OLD_VOICE}"}) {
		t.Fatalf("stored relocated entry = %v", got)
	}
	if cfg.Stored(speechconfig.TTS+".legacy") != nil {
		t.Fatal("old top-level key was not removed")
	}
	got := file(t, path)
	rest := strings.Replace(before, "  # top-level program\n  legacy:\n    command: old -o {output_path} {input_path} ${OLD_FLAGS}\n"+
		"    voice: ${OLD_VOICE}\n", "", 1)
	rest = strings.Replace(rest, "  provider: legacy\n", "  provider: moved\n", 1)
	if !inOrder(rest, got) || strings.Contains(got, "legacy") {
		t.Fatalf("unexpected file contents after relocate:\n%s", got)
	}
}

func TestRenameOfOldRefusedWhole(t *testing.T) {
	p, cfg, path := programmed(t, ours)
	// Existing non-program entries under the target name are never overwritten.
	if err := cfg.Set(speechconfig.TTSCommands+".taken", "not a program"); err != nil {
		t.Fatal(err)
	}
	before := file(t, path)
	if _, err := p.Rename(cfg, "legacy", "taken"); err == nil {
		t.Fatal("expected error overwriting existing entry")
	}
	// Top-level entries with managed/locked child keys cannot be relocated.
	managed := filepath.Join(os.Getenv(config.ManagedDirEnv), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(managed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managed, []byte("tts:\n  legacy:\n    voice: pinned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := p.Rename(cfg, "legacy", "moved")
	if locked, ok := errors.AsType[*config.LockedError](err); !ok || locked == nil {
		t.Fatalf("expected LockedError relocating pinned program, got %v", err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("rejected relocations modified file:\n%s", got)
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
		t.Fatal("expected error renaming selected program while provider choice is locked")
	}
	if got := file(t, path); got != before {
		t.Fatalf("rejected rename modified file:\n%s", got)
	}
	// Unselected programs can still be renamed.
	if _, err := p.Rename(cfg, "other", "another"); err != nil {
		t.Fatal(err)
	}
}

func TestChangeWritesThatFieldAlone(t *testing.T) {
	p, cfg, path := programmed(t, ours)
	before := file(t, path)
	// Top-level program field updates preserve surrounding structure and comments.
	if err := p.Change(cfg, "legacy", "voice", "${NEW_VOICE}"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "    voice: ${OLD_VOICE}\n", "    voice: ${NEW_VOICE}\n", 1); got != want {
		t.Fatalf("after field change, config =\n%s\nwant\n%s", got, want)
	}
	// Changes that invalidate the command or omit field name fail regardless of location.
	if err := p.Change(cfg, "legacy", "command", "old"); err == nil {
		t.Fatal("expected error removing required placeholders from top-level program")
	}
	if err := p.Change(cfg, "mine", "command", "say"); err == nil {
		t.Fatal("expected error removing required placeholders")
	}
	if err := p.Change(cfg, "mine", "", "x"); err == nil {
		t.Fatal("expected error for empty field name")
	}
	before = file(t, path)
	if err := p.Change(cfg, "mine", "voice", "${OTHER_VOICE}"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      voice: ${SAY_VOICE}\n", "      voice: ${OTHER_VOICE}\n", 1); got != want {
		t.Fatalf("after field change, config =\n%s\nwant\n%s", got, want)
	}
}

func TestProgramsAreJudgedAsTheyRun(t *testing.T) {
	_, cfg, _ := programmed(t, ours)
	// Env var placeholders are expanded during validation while preserving the unexpanded literal in config.
	t.Setenv("SAY_COMMAND", "say -o {output_path} {input_path}")
	if err := cfg.Change(speechconfig.TTSCommands+".ref", map[string]any{"command": "${SAY_COMMAND}"}); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored(speechconfig.TTSCommands + ".ref.command"); got != "${SAY_COMMAND}" {
		t.Fatalf("stored command = %v, want ${SAY_COMMAND}", got)
	}
	if err := cfg.Change(speechconfig.TTSCommands+".bad", map[string]any{"command": "${NO_SUCH_COMMAND}"}); err == nil {
		t.Fatal("expected error for command expanding to empty string")
	}
}

func TestKeyFindsAProgramInAnyCase(t *testing.T) {
	p, cfg, _ := programmed(t, strings.Replace(ours, "    mine:\n", "    Mine:\n", 1))
	if got := p.Key(cfg, "mine"); got != speechconfig.TTSCommands+".Mine" {
		t.Fatalf("Key(mine) = %q, want %s.Mine", got, speechconfig.TTSCommands)
	}
	if got := p.Key(cfg, "legacy"); got != speechconfig.TTS+".legacy" {
		t.Fatalf("Key(legacy) = %q, want %s.legacy", got, speechconfig.TTS)
	}
	if got := p.Key(cfg, "provider"); got != "" {
		t.Fatalf("Key(provider) = %q, want empty", got)
	}
}

func TestProgramsRejectBuiltInVoiceNames(t *testing.T) {
	sp, cfg := testSpeechHost(t)
	p := sp.SpeechPrograms()
	cfg.Guard(p.Table, p.Guard())
	if err := cfg.Change(speechconfig.TTSCommands+".custom", map[string]any{"command": "say -o {output_path} {input_path}"}); err != nil {
		t.Fatal(err)
	}
	for _, reserved := range []string{speechconfig.AutoVoice, None} {
		err := cfg.Change(speechconfig.TTSCommands+"."+reserved, map[string]any{"command": "say -o {output_path} {input_path}"})
		if err == nil || !strings.Contains(err.Error(), "is a built-in icebath service name") {
			t.Errorf("adding program %q error = %v, want built-in name rejection", reserved, err)
		}
		_, err = p.Rename(cfg, "custom", reserved)
		if err == nil || !strings.Contains(err.Error(), "is a built-in icebath service name") {
			t.Errorf("renaming program to %q error = %v, want built-in name rejection", reserved, err)
		}
	}
}

// inOrder reports whether all lines in before appear in after in the same order.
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
