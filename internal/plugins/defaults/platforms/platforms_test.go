package platforms

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tokenizers"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/uninstall"
)

// registered creates a clean profile config with all chat platform plugins registered.
func registered(t *testing.T) (*config.Config, *plugins.Registries) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: gatewayconfig.Key, Title: "Chat apps"}})
	registries := &plugins.Registries{Config: cfg, Gateway: &gateway.Registry{}, Tools: &tools.Registry{}, Hooks: &hooks.Registry{},
		Terminal: &terminal.Registry{}, Packages: &packages.Registry{}, Speech: &speech.Registry{},
		Security: &security.Registry{}, Tokenizers: &tokenizers.Registry{}, Uninstall: &uninstall.Registry{},
		Server: &server.Registry{}, Slash: &slash.Registry{}, Doctor: &doctor.Registry{}}
	Register(registries)
	// Clear host environment variables so the test runs against an unconfigured profile.
	for _, section := range cfg.Sections() {
		for _, setting := range section.Settings {
			for _, variable := range setting.Env {
				t.Setenv(variable, "")
			}
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg, registries
}

// TestNoAppConnectsBeforeItIsSetUp verifies that an unconfigured profile does not connect any chat platform.
// Platforms requiring settings remain idle until configured; others stay disabled until explicitly enabled.
func TestNoAppConnectsBeforeItIsSetUp(t *testing.T) {
	cfg, registries := registered(t)
	apps := registries.Gateway.Platforms(cfg)
	if len(apps) < 28 {
		t.Fatalf("%d chat apps are registered", len(apps))
	}
	for _, app := range apps {
		on := cfg.GetBool(gatewayconfig.Enabled(app.Name))
		if on && (app.Ready == nil || app.Ready(cfg)) {
			t.Errorf("%s connects in an unconfigured profile", app.Title)
		}
		// A platform waiting for required settings is enabled by default so configuring it suffices.
		if !on && app.Ready != nil && !app.Ready(cfg) {
			t.Errorf("%s is disabled and also requires configuration", app.Title)
		}
	}
}

// TestToolSchemasHoldNoNull verifies that every platform tool schema marshals without null or wrong-typed array/object keywords.
func TestToolSchemasHoldNoNull(t *testing.T) {
	_, registries := registered(t)
	var defs []tools.Def
	for _, def := range registries.Tools.Tools() {
		if def.Schema != nil {
			defs = append(defs, def)
		}
	}
	if len(defs) == 0 {
		t.Fatal("chat platforms registered zero tools")
	}
	for _, def := range defs {
		if parameters, ok := def.Schema["parameters"]; ok {
			for _, fault := range faults("parameters", decoded(t, parameters)) {
				t.Errorf("%s declares null or wrong type at %s", def.Name, fault)
			}
		}
	}
	for _, definition := range tools.Definitions(defs, &tools.Env{}) {
		function, _ := decoded(t, definition["function"]).(map[string]any)
		if parameters, ok := function["parameters"]; ok {
			for _, fault := range faults("parameters", parameters) {
				t.Errorf("%s sends null or wrong type at %s", function["name"], fault)
			}
		}
	}
}

// decoded round-trips value through JSON.
func decoded(t *testing.T, value any) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// faults returns JSON paths in schema where list/object keywords have null or mismatched types, or where enums/unions are empty.
func faults(path string, schema any) []string {
	node, ok := schema.(map[string]any)
	if !ok {
		if _, flag := schema.(bool); flag {
			return nil
		}
		return []string{path}
	}
	var out []string
	for key, value := range node {
		at := path + "/" + key
		switch key {
		case "required", "enum", "examples":
			if list, ok := value.([]any); !ok || key == "enum" && len(list) == 0 {
				out = append(out, at)
			}
		case "anyOf", "oneOf", "allOf", "prefixItems":
			list, ok := value.([]any)
			if !ok || len(list) == 0 {
				out = append(out, at)
			}
			for i, item := range list {
				out = append(out, faults(fmt.Sprintf("%s/%d", at, i), item)...)
			}
		case "properties", "patternProperties", "$defs", "definitions", "dependentSchemas":
			children, ok := value.(map[string]any)
			if !ok {
				out = append(out, at)
			}
			for name, child := range children {
				out = append(out, faults(at+"/"+name, child)...)
			}
		case "items":
			if list, ok := value.([]any); ok {
				for i, item := range list {
					out = append(out, faults(fmt.Sprintf("%s/%d", at, i), item)...)
				}
				continue
			}
			out = append(out, faults(at, value)...)
		case "additionalProperties", "unevaluatedProperties", "propertyNames", "additionalItems", "unevaluatedItems", "contains", "not", "if",
			"then", "else":
			out = append(out, faults(at, value)...)
		case "type":
			switch kind := value.(type) {
			case string:
			case []any:
				if len(kind) == 0 {
					out = append(out, at)
				}
			default:
				out = append(out, at)
			}
		}
	}
	return out
}
