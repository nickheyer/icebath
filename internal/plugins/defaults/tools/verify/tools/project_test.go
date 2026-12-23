package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	filesconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/config"
	filestools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/tools"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Verify that project() emits a non-null required array, lists all steps in phases.enum, and passes schema normalization unchanged.
func TestProjectSchemaHoldsNoNull(t *testing.T) {
	def := (&registrant{}).project()
	raw, err := json.Marshal(def.Schema)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Parameters struct {
			Required   json.RawMessage `json:"required"`
			Properties struct {
				Phases struct {
					Items struct {
						Enum json.RawMessage `json:"enum"`
					} `json:"items"`
				} `json:"phases"`
			} `json:"properties"`
		} `json:"parameters"`
	}
	if err := json.Unmarshal(raw, &sent); err != nil {
		t.Fatal(err)
	}
	if got := string(sent.Parameters.Required); got != "[]" {
		t.Errorf("parameters.required = %s, want []", got)
	}
	steps, err := json.Marshal(Steps())
	if err != nil {
		t.Fatal(err)
	}
	if got := string(sent.Parameters.Properties.Phases.Items.Enum); got != string(steps) || len(Steps()) != len(recipes.Phases)+1 {
		t.Errorf("phases.items.enum = %s, want %s", got, steps)
	}
	definitions := tools.Definitions([]tools.Def{def}, &tools.Env{})
	function, _ := definitions[0]["function"].(map[string]any)
	if reflect.ValueOf(function["parameters"]).Pointer() != reflect.ValueOf(def.Schema["parameters"]).Pointer() {
		t.Error("schema parameters were modified during tool definition conversion")
	}
}

// TestRunRefusesAnUnsavableRecipeBeforeAsking runs a verify that saves its recipe where it cannot be written, and checks that the run
// is refused before any command is put to the user and before it starts.
func TestRunRefusesAnUnsavableRecipeBeforeAsking(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/project\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	asked, started := 0, 0
	_, err := Run(t.Context(), Env{}, root, Options{Save: true, Unwritable: func(string) string { return "The folder is read-only." },
		Allow: func(string) error { asked++; return nil }, Start: func() { started++ }})
	if err == nil || !strings.Contains(err.Error(), "Could not save the recipe") {
		t.Fatalf("Run err = %v, want the recipe refused", err)
	}
	if asked != 0 || started != 0 {
		t.Fatalf("asked %d times and started %d times, want neither", asked, started)
	}
}

// TestRunThatOnlyReadsTheRecipeNeverStarts runs a verify that only detects the recipe and checks that it never reports a start, since
// it changes nothing, while one that saves the recipe starts once.
func TestRunThatOnlyReadsTheRecipeNeverStarts(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/project\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	started := 0
	if _, err := Run(t.Context(), Env{}, root, Options{DetectOnly: true, Start: func() { started++ }}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if started != 0 {
		t.Fatalf("a run that only reads the recipe started %d times, want none", started)
	}
	if _, err := Run(t.Context(), Env{}, root, Options{DetectOnly: true, Save: true, Start: func() { started++ }}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if started != 1 {
		t.Fatalf("a run that saves the recipe started %d times, want once", started)
	}
}

// TestVerifyReportsTheFolderItRunsIn checks that verify_project describes itself as running programs in the folder its path names, so
// checkpoints snapshot that folder and attribute what its recipe changes to the call.
func TestVerifyReportsTheFolderItRunsIn(t *testing.T) {
	def := (&registrant{}).project()
	if def.Shell == nil {
		t.Fatal("verify_project reports no program it runs")
	}
	if _, folder, runs := def.Shell(&tools.Call{Args: map[string]any{"path": "sub/app"}}); !runs || folder != "sub/app" {
		t.Fatalf("Shell = %q, %v, want sub/app and true", folder, runs)
	}
}

func filesGuardedTools(t *testing.T) (*config.Config, *tools.Registry) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	points := hooks.New(cfg)
	tm := terminal.New(cfg, points)
	toolsconfig.Register(cfg, nil, nil, nil)
	filesconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		cfg.Close()
	})
	reg := &tools.Registry{}
	filestools.Register(reg, &profile.Registry{}, tm, nil, nil, nil, nil, nil)
	return cfg, reg
}

func TestRunSaveAndApprovalOrder(t *testing.T) {
	t.Run("RPC Unwritable allows saving manifest under default files guard", func(t *testing.T) {
		cfg, reg := filesGuardedTools(t)
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/project\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		report, err := Run(t.Context(), Env{}, root, Options{
			Save:       true,
			DetectOnly: true,
			Unwritable: func(path string) string { return reg.Unwritable(cfg, path) },
		})
		if err != nil {
			t.Fatalf("Run() error = %v", err)
		}
		if report.Saved == "" || !fsx.IsFile(recipes.ManifestPath(fsx.Resolved(root))) {
			t.Fatalf("manifest not saved: saved=%q", report.Saved)
		}
	})

	t.Run("Approve failure stops before Start and runs after Unwritable and before Allow", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/project\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		boom := errors.New("denied by approver")
		var order []string
		started := false
		_, err := Run(t.Context(), Env{}, root, Options{
			Save:       true,
			Unwritable: func(string) string { order = append(order, "unwritable"); return "" },
			Approve:    func(string) error { order = append(order, "approve"); return boom },
			Allow:      func(string) error { order = append(order, "allow"); return nil },
			Start:      func() { started = true },
		})
		if !errors.Is(err, boom) {
			t.Fatalf("Run() error = %v, want %v", err, boom)
		}
		if started {
			t.Fatal("Start was called after Approve failed")
		}
		if !slices.Equal(order, []string{"unwritable", "approve"}) {
			t.Fatalf("call order = %v, want [unwritable approve]", order)
		}
		if fsx.IsFile(recipes.ManifestPath(fsx.Resolved(root))) {
			t.Fatal("manifest was written after Approve failed")
		}

		// When Approve succeeds, Allow runs next.
		order = nil
		stopAtAllow := errors.New("stop at allow")
		_, err = Run(t.Context(), Env{}, root, Options{
			Save:       true,
			Unwritable: func(string) string { order = append(order, "unwritable"); return "" },
			Approve:    func(string) error { order = append(order, "approve"); return nil },
			Allow:      func(string) error { order = append(order, "allow"); return stopAtAllow },
		})
		if !errors.Is(err, stopAtAllow) {
			t.Fatalf("Run() error = %v, want %v", err, stopAtAllow)
		}
		if !slices.Equal(order, []string{"unwritable", "approve", "allow"}) {
			t.Fatalf("call order = %v, want [unwritable approve allow]", order)
		}
	})
}

func TestVerifyToolGatesManifestSaveThroughApproval(t *testing.T) {
	cfg, reg := filesGuardedTools(t)
	r := &registrant{tools: reg}
	riskKey, _ := reg.Approval(cfg, recipes.ManifestPath(t.TempDir()))
	if riskKey == "" {
		t.Fatal("expected files guard to require approval for .icebath/environment.json")
	}

	makeProject := func(t *testing.T) string {
		t.Helper()
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/project\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return root
	}

	t.Run("approved gate saves manifest", func(t *testing.T) {
		root := makeProject(t)
		manifest := recipes.ManifestPath(fsx.Resolved(root))
		var seen []tools.Gate
		call := &tools.Call{
			Name: Project,
			Args: map[string]any{"path": root, "save": true, "detect_only": true},
			Env: &tools.Env{
				Config: cfg,
				Gate: func(_ context.Context, g tools.Gate) error {
					seen = append(seen, g)
					return nil
				},
			},
		}
		raw := r.verify(t.Context(), call)
		if len(seen) != 1 {
			t.Fatalf("Gate called %d times, want 1", len(seen))
		}
		wantTarget := "Write to " + manifest
		if seen[0].Key != riskKey || !seen[0].Strict || seen[0].Target != wantTarget {
			t.Fatalf("Gate = %+v, want Key=%q Strict=true Target=%q", seen[0], riskKey, wantTarget)
		}
		if !fsx.IsFile(manifest) {
			t.Fatalf("manifest not saved; result = %s", raw)
		}
	})

	t.Run("denied gate returns refusal error and user_summary without saving", func(t *testing.T) {
		root := makeProject(t)
		manifest := recipes.ManifestPath(fsx.Resolved(root))
		call := &tools.Call{
			Name: Project,
			Args: map[string]any{"path": root, "save": true, "detect_only": true},
			Env: &tools.Env{
				Config: cfg,
				Gate: func(context.Context, tools.Gate) error {
					return &tools.Refusal{Outcome: "denied", Message: "m"}
				},
			},
		}
		raw := r.verify(t.Context(), call)
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("unmarshal result %q: %v", raw, err)
		}
		if out["error"] != "m" {
			t.Fatalf("error = %v, want %q", out["error"], "m")
		}
		summary, _ := out["user_summary"].(string)
		if !strings.HasPrefix(summary, "Nothing was saved or run") {
			t.Fatalf("user_summary = %q, want prefix %q", summary, "Nothing was saved or run")
		}
		if fsx.IsFile(manifest) {
			t.Fatal("manifest was written after gate refusal")
		}
	})

	t.Run("nil gate returns error naming approval without saving", func(t *testing.T) {
		root := makeProject(t)
		manifest := recipes.ManifestPath(fsx.Resolved(root))
		call := &tools.Call{
			Name: Project,
			Args: map[string]any{"path": root, "save": true, "detect_only": true},
			Env:  &tools.Env{Config: cfg},
		}
		raw := r.verify(t.Context(), call)
		var out map[string]any
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatalf("unmarshal result %q: %v", raw, err)
		}
		errMsg, _ := out["error"].(string)
		if !strings.Contains(errMsg, "approval") {
			t.Fatalf("error = %q, want message mentioning approval", errMsg)
		}
		if fsx.IsFile(manifest) {
			t.Fatal("manifest was written with nil gate")
		}
	})
}

// TestVerifyToolRefusesAServiceStopScript verifies that the verify tool refuses a recipe whose script stops the service of an icebath
// server.
func TestVerifyToolRefusesAServiceStopScript(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX script check requires Unix shell")
	}
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
	ap := approvals.New(cfg, &auxiliary.Auxiliary{}, nil)
	ap.Serve()
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(recipes.ManifestPath(root)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "stop.sh"), []byte("#!/bin/sh\nsystemctl --user stop icebath\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `{"name":"proj","kind":"custom","test":["./stop.sh"]}`
	if err := os.WriteFile(recipes.ManifestPath(root), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}

	env := &tools.Env{Config: cfg}
	ap.Bind(env, approvals.Context{Config: cfg, Source: "client", Viewer: true})
	r := &registrant{tools: &tools.Registry{}}
	raw := r.verify(t.Context(), &tools.Call{
		Name: Project,
		Args: map[string]any{"path": root, "skip_start": true},
		Env:  env,
	})
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("unmarshal result %q: %v", raw, err)
	}
	errMsg, _ := out["error"].(string)
	if !strings.Contains(errMsg, "service of an icebath server") {
		t.Fatalf("error = %q, want lifecycle guard message", errMsg)
	}
	if out["result"] != nil {
		t.Fatalf("unexpected phase result = %v", out["result"])
	}
}

// TestStepsListThePhasesThenStartAndLabelTheirProgress verifies the step list, which names are steps, that changing a returned list leaves
// later calls untouched, and the label shown while each step runs.
func TestStepsListThePhasesThenStartAndLabelTheirProgress(t *testing.T) {
	listed := Steps()
	if want := []string{"bootstrap", "build", "test", "start"}; !slices.Equal(listed, want) {
		t.Fatalf("Steps() = %q, want %q", listed, want)
	}
	listed[0] = "changed"
	if Steps()[0] != "bootstrap" || !IsStep("start") || IsStep("lint") || IsStep("changed") {
		t.Errorf("a changed step list reached a later call, or IsStep misread the steps")
	}
	for step, want := range map[string]string{"bootstrap": "Setting up", "build": "Building", "test": "Testing", "start": "Starting the app",
		"lint": "lint"} {
		if got := progress(step); got != want {
			t.Errorf("progress(%q) = %q, want %q", step, got, want)
		}
	}
}
