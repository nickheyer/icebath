package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// The lease of the local backend that a finished command ran on
func leased() *terminal.Lease {
	return &terminal.Lease{Backend: terminal.Backend{Name: "local"}}
}

// The terminal result the model reads, read back from its JSON
func reading(t *testing.T, raw string) result {
	t.Helper()
	var out result
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("the terminal result %q is not JSON: %v", raw, err)
	}
	return out
}

// TestNoFragmentOfAHeldValueSurvivesTheOutputCap checks the upstream case of a password printed back to back past the output cap at three
// paddings, which put a head or tail cut inside a copy: every copy is masked before the cut, so no 4 character piece of it is left
func TestNoFragmentOfAHeldValueSurvivesTheOutputCap(t *testing.T) {
	r, cfg := sudoing(t)
	if err := cfg.Set(toolsconfig.OutputMaxBytes, 2000); err != nil {
		t.Fatal(err)
	}
	const typed = "Hunter2-typed-sudo-pw"
	terminal.PublishSudo(cfg.Profile(), typed)
	for _, pad := range []int{0, 7, 14} {
		output := strings.Repeat(".", pad) + strings.Repeat(typed, 300)
		out := reading(t, r.finish(context.Background(), calling(cfg, "s1"), leased(), request{}, `sudo true; read -r pw; printf %s "$pw"`, "", "",
			&terminal.Result{Output: output}))
		if !strings.Contains(out.Output, "TRUNCATED") {
			t.Fatalf("the output padded by %d was not cut: %q", pad, out.Output)
		}
		for i := 0; i+4 <= len(typed); i++ {
			if strings.Contains(out.Output, typed[i:i+4]) {
				t.Fatalf("the output padded by %d keeps the piece %q of the password: %q", pad, typed[i:i+4], out.Output)
			}
		}
	}
}

// TestSignalsOfTheCaptureReachTheSudoNotes checks that a finished command's sudo diagnostics, seen in the raw output before a password
// that is a word of them was masked, tell the result that sudo turned the password down and forget it, while the output stays masked
func TestSignalsOfTheCaptureReachTheSudoNotes(t *testing.T) {
	r, cfg := sudoing(t)
	r.host.SetSudoPassword(cfg, "s2", "attempt")
	terminal.PublishSudo(cfg.Profile(), "attempt")
	const rejection = "sudo: 1 incorrect password attempt"
	res := &terminal.Result{Output: terminal.Exact(cfg.Profile(), rejection), Code: 1, Signals: []string{rejection}}
	out := reading(t, r.finish(context.Background(), calling(cfg, "s2"), leased(), request{}, "sudo true", "", "", res))
	if !out.SudoAuthFailed || !out.SudoCacheCleared {
		t.Errorf("the rejection seen before the mask gives sudo_auth_failed %v and sudo_cache_cleared %v", out.SudoAuthFailed,
			out.SudoCacheCleared)
	}
	if kept := r.host.SudoPassword(cfg, "s2"); kept != "" {
		t.Errorf("the session keeps the rejected password %q", kept)
	}
	if strings.Contains(out.Output, rejection) {
		t.Errorf("the output shows the raw rejection: %q", out.Output)
	}
}

// TestOutputLimitWithNoPositiveCountKeepsTheDefault checks the upstream rule that an output limit that is not a positive count reads as
// the default 50,000 characters: a 60,000 character output keeps its head and tail and counts the 10,000 it cut
func TestOutputLimitWithNoPositiveCountKeepsTheDefault(t *testing.T) {
	r, cfg := sudoing(t)
	if err := cfg.Set(toolsconfig.OutputMaxBytes, 0); err != nil {
		t.Fatal(err)
	}
	if limit := outputLimit(cfg); limit != defaultOutputLimit {
		t.Fatalf("a limit of 0 reads as %d", limit)
	}
	output := strings.Repeat("line of output\n", 4000)
	out := reading(t, r.finish(context.Background(), calling(cfg, "s1"), leased(), request{}, "cat build.log", "", "",
		&terminal.Result{Output: output}))
	if !strings.Contains(out.Output, "TRUNCATED: 10,000 chars omitted out of 60,000 total") {
		t.Errorf("the output of 60,000 characters under a limit of 0 reads %d characters around %q", len(out.Output),
			out.Output[min(len(out.Output), 19_950):min(len(out.Output), 20_100)])
	}
}
