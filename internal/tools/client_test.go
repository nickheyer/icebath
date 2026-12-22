package tools

import (
	"maps"
	"runtime"
	"testing"
)

// TestWindowsNamesMatchInAnyLetterCase verifies, with the name rules of Windows on any system, that the rules keep a client variable
// in any letter case under the rules' spelling, keep one of two spellings of a variable, find a held variable in any spelling, and that
// a command environment holds one PATH, the client's, when the server's own environment spells it Path.
func TestWindowsNamesMatchInAnyLetterCase(t *testing.T) {
	windows, exact := names{fold: true}, names{}
	if system.fold != (runtime.GOOS == "windows") {
		t.Fatalf("system folds names: %v, want %v on %s", system.fold, runtime.GOOS == "windows", runtime.GOOS)
	}
	rules := clientRules(true, []string{"Path", "MY_TOOL"}, windows)
	for _, name := range rules.Names {
		if name == "Path" {
			t.Errorf("rules list Path beside PATH: %q", rules.Names)
		}
	}
	sent := map[string]string{"Path": `C:\tools`, "Icebath_Inference_Provider": "acme", "icebath_home": `C:\icebath`,
		"Conda_Prefix": `C:\conda`, "my_tool": "on", "Api_Token": "secret"}
	want := map[string]string{"PATH": `C:\tools`, "ICEBATH_INFERENCE_PROVIDER": "acme", "Conda_Prefix": `C:\conda`, "MY_TOOL": "on"}
	if got := rules.keptOf(sent, windows); !maps.Equal(got, want) {
		t.Errorf("kept with Windows names = %q, want %q", got, want)
	}
	if got := rules.keptOf(sent, exact); len(got) != 0 {
		t.Errorf("kept with exact names = %q, want nothing", got)
	}
	if got := rules.keptOf(map[string]string{"PATH": "a", "Path": "b"}, windows); !maps.Equal(got, map[string]string{"PATH": "a"}) {
		t.Errorf("the rules' spelling did not win: %q", got)
	}
	if got := rules.keptOf(map[string]string{"path": "c", "Path": "b"}, windows); !maps.Equal(got, map[string]string{"PATH": "b"}) {
		t.Errorf("the first spelling in byte order did not win: %q", got)
	}
	if got := rules.keptOf(map[string]string{"Conda_Prefix": "a", "CONDA_PREFIX": "b"}, windows); !maps.Equal(got,
		map[string]string{"CONDA_PREFIX": "b"}) {
		t.Errorf("two spellings of a prefix-matched variable were both kept: %q", got)
	}
	if got := rules.keptOf(map[string]string{"Conda_Prefix": "a", "CONDA_PREFIX": "b"}, exact); !maps.Equal(got,
		map[string]string{"CONDA_PREFIX": "b"}) {
		t.Errorf("with exact names a spelling the prefix does not take was kept: %q", got)
	}

	client := clientRules(true, nil, windows)
	client.Env = client.keptOf(map[string]string{"Path": `C:\tools`, "GoPath": `C:\go`}, windows)
	if value, ok := client.held("path", windows); !ok || value != `C:\tools` {
		t.Errorf("held(path) = %q, %v, want the client's PATH", value, ok)
	}
	if _, ok := client.held("path", exact); ok {
		t.Error("held(path) found PATH with exact names")
	}
	base := map[string]string{"Path": `C:\Windows`, "GOPATH": `D:\go`, "icebath_inference_provider": "server", "SystemRoot": `C:\Windows`}
	env := client.toolchain(base, windows)
	want = map[string]string{"PATH": `C:\tools`, "GOPATH": `C:\go`, "SystemRoot": `C:\Windows`}
	if !maps.Equal(env, want) {
		t.Errorf("toolchain with Windows names = %q, want %q", env, want)
	}
	bare := clientRules(true, nil, windows)
	bare.Env = map[string]string{}
	want = map[string]string{"Path": `C:\Windows`, "SystemRoot": `C:\Windows`}
	if env := bare.toolchain(base, windows); !maps.Equal(env, want) {
		t.Errorf("toolchain without a client PATH = %q, want %q, the server's Path kept", env, want)
	}
}
