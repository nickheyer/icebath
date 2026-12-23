package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// keptBox is a persistent sandbox whose home is known or, when home is empty, cannot be found by asking the sandbox either.
type keptBox struct {
	home string
}

func (e *keptBox) Execute(context.Context, string, terminal.Exec) (*terminal.Result, error) {
	return &terminal.Result{Code: 1}, nil
}
func (e *keptBox) Cleanup(bool) error                                   { return nil }
func (e *keptBox) Backend() string                                      { return "far" }
func (e *keptBox) Cwd() string                                          { return "/srv/project" }
func (e *keptBox) SetCwd(string)                                        {}
func (e *keptBox) TempDir() string                                      { return "/tmp" }
func (e *keptBox) Mount() (string, string)                              { return "", "" }
func (e *keptBox) SandboxHome() string                                  { return e.home }
func (e *keptBox) Persistent() bool                                     { return true }
func (e *keptBox) SessionScoped() bool                                  { return false }
func (e *keptBox) HostFiles() bool                                      { return false }
func (e *keptBox) FetchFile(context.Context, string, string, int) error { return nil }
func (e *keptBox) FetchRealpath(_ context.Context, remote string) string {
	return remote
}

// mirrored returns file operations in a persistent sandbox of a backend that keeps each profile's icebath folder in a folder of its own
// under ~/.icebath-remote, the way the SSH backend does, for a sandbox whose home is home.
func mirrored(home string) *ops {
	env := &keptBox{home: home}
	backend := terminal.Backend{Name: "far", Remote: true, Home: "~/.icebath-remote",
		HomeFor: func(*config.Config) string { return "~/.icebath-remote/mine-0123456789ab" }}
	return &ops{ctx: context.Background(), env: env, lease: &terminal.Lease{Env: env, Backend: backend}, base: env.Cwd(),
		cache: &commands{env: env, found: map[string]bool{}, ordered: map[string]*string{}}}
}

// Verify the sandbox-mirror guard names the authoritative file relative to the profile's own folder, refuses a write into another
// profile's folder and names it as that profile's, still fires when the sandbox home is unknown, and leaves other paths alone.
func TestTheMirrorGuardNamesTheProfileFolder(t *testing.T) {
	own := "/home/u/.icebath-remote/mine-0123456789ab/skills/x/SKILL.md"
	other := "/home/u/.icebath-remote/theirs-ba9876543210/skills/x/SKILL.md"
	for _, home := range []string{"/home/u", ""} {
		o := mirrored(home)
		refusal := o.mirror(own)
		if !strings.Contains(refusal, "'skills/x/SKILL.md' under the real icebath folder") || strings.Contains(refusal, "another profile") ||
			!strings.Contains(refusal, "under '/home/u/.icebath-remote/mine-0123456789ab'") {
			t.Errorf("with home %q, a write to this profile's copy of a skill gave %q", home, refusal)
		}
		refusal = o.mirror(other)
		if !strings.Contains(refusal, "another profile") || strings.Contains(refusal, "authoritative file is") ||
			!strings.Contains(refusal, "under '/home/u/.icebath-remote'") {
			t.Errorf("with home %q, a write to another profile's copy of a skill gave %q", home, refusal)
		}
		for _, free := range []string{"/home/u/project/skills/x/SKILL.md", "/home/u/.icebath-remotely/x", "/home/u/.icebath-remote",
			"/home/u/.icebath-remote/mine-0123456789ab"} {
			if refusal := o.mirror(free); refusal != "" {
				t.Errorf("with home %q, a write to %s was refused: %q", home, free, refusal)
			}
		}
	}
	if refusal := mirrored("/home/u").mirror("/srv/u/.icebath-remote/mine-0123456789ab/skills/x/SKILL.md"); refusal != "" {
		t.Errorf("with the home known, a folder of the same name outside it was refused: %q", refusal)
	}
	if refusal := mirrored("").mirror("/srv/u/.icebath-remote/mine-0123456789ab/skills/x/SKILL.md"); !strings.Contains(refusal,
		"'skills/x/SKILL.md' under the real icebath folder") {
		t.Errorf("with the home unknown, the profile folder wherever it sits was not refused: %q", refusal)
	}
}
