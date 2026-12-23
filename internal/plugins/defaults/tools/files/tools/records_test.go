package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// TestIcebathsRecordsOfExtensionsStayOutOfTheFileTools verifies that the agent's file tools neither read nor write what icebath keeps
// about extensions in a profile (such as OAuth sign-ins), that the guard the extensions host asks for an extension's own file requests
// refuses them too, and that a folder of a project that happens to share the state folder's name is still the project's.
func TestIcebathsRecordsOfExtensionsStayOutOfTheFileTools(t *testing.T) {
	o, _, work := hostTestOps(t)
	o.track = o.r.memory.track(o.cfg, "sess-records", "default/local/session:sess-records")
	// Every write the person would be asked about is approved, so what refuses one is the guard alone.
	o.call = &tools.Call{Name: WriteFile, SessionID: "sess-records", Env: &tools.Env{Config: o.cfg, Cwd: work,
		Approve: func(context.Context, string, string) error { return nil },
		Gate:    func(context.Context, tools.Gate) error { return nil }}}
	profile := o.cfg.ProfileDir("default")
	state := filepath.Join(profile, "extension-state", "sample-a")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	signIn := filepath.Join(state, "oauth.json")
	if err := os.WriteFile(signIn, []byte(`{"access_token":"sample-access-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{signIn, state} {
		if reply := o.read(path, 1, 50); !strings.Contains(reply, "credential store") || strings.Contains(reply, "sample-access-token") {
			t.Errorf("read_file %s = %s, want it refused as a credential store", path, reply)
		}
		if refusal := o.r.Unreadable(o.cfg, path); refusal == "" {
			t.Errorf("the guard extensions are held to lets %s be read", path)
		}
	}
	for _, path := range []string{signIn, filepath.Join(state, "cards.json")} {
		o.write(path, "{}\n", false)
		if data, err := os.ReadFile(path); err == nil && string(data) == "{}\n" || err != nil && !os.IsNotExist(err) {
			t.Errorf("write_file %s went through: %q, %v", path, data, err)
		}
		if refusal := o.r.Unwritable(o.cfg, path); refusal == "" {
			t.Errorf("the guard extensions are held to lets %s be written", path)
		}
	}
	project := filepath.Join(work, "extension-state", "notes.txt")
	if err := os.MkdirAll(filepath.Dir(project), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project, []byte("project notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if reply := o.read(project, 1, 50); !strings.Contains(reply, "project notes") {
		t.Errorf("read_file of a project's own extension-state folder = %s, want its text", reply)
	}
	o.write(project, "more notes\n", false)
	if data, err := os.ReadFile(project); err != nil || string(data) != "more notes\n" {
		t.Errorf("write_file of a project's own extension-state folder = %q, %v, want it written", data, err)
	}
}
