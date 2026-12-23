// Package packages registers external binaries used by file tools, such as ripgrep.
package packages

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Ripgrep is the package name for ripgrep.
const Ripgrep = "ripgrep"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{ripgrep(packages.Pins(lock)[Ripgrep])}})
}

// ripgrep defines the BurntSushi static musl build (or Termux package on Android) with VC runtime support on Windows ARM64.
func ripgrep(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: Ripgrep, About: "Searches files fast", Feature: "Files", Ecosystem: "crates.io", Pin: pin, Linked: []string{"rg"},
		TargetDeps: map[string][]string{"win32-arm64": {packages.Python}},
		Binary:     map[string]string{"win32": "rg.exe", "posix": "rg"},
		Termux:     &packages.Termux{Package: "ripgrep", Main: "bin/rg"},
		URLs: func(version, target string) ([]string, error) {
			triple, ok := packages.RustTriple()[target]
			if !ok {
				return nil, fmt.Errorf("no ripgrep download available for %s", target)
			}
			triple = strings.ReplaceAll(triple, "-unknown-linux-gnu", "-unknown-linux-musl")
			ext := "tar.gz"
			if strings.HasPrefix(target, "win32") {
				ext = "zip"
			}
			return []string{fmt.Sprintf("https://github.com/BurntSushi/ripgrep/releases/download/%s/ripgrep-%s-%s.%s", version, version, triple, ext)}, nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) {
			return packages.GitHubTags(cfg, "BurntSushi/ripgrep", "")
		},
		Stage: func(b *packages.Build) error {
			if err := packages.Flatten(b.Dir); err != nil {
				return err
			}
			if b.Target != "win32-arm64" {
				return nil
			}
			python, err := b.Entry(packages.Python)
			if err != nil {
				return packages.Failure(Ripgrep, "Windows on Arm requires vcruntime140.dll from Python, which is not installed.", "")
			}
			runtime := filepath.Join(python, "vcruntime140.dll")
			if !fsx.IsFile(runtime) {
				return packages.Failure(Ripgrep, "Installed Python package is missing vcruntime140.dll.", "")
			}
			return fsx.Copy(runtime, filepath.Join(b.Dir, "vcruntime140.dll"))
		},
	}
}
