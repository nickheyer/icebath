// Package packages registers the programs that the file tools run: ripgrep, which search_files prefers.
package packages

import (
	_ "embed"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Name of the ripgrep package
const Ripgrep = "ripgrep"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{ripgrep(packages.Pins(lock)[Ripgrep])}})
}

// ripgrep returns BurntSushi's static build, with the musl build serving glibc too, and with the VC runtime from Python's entry on ARM64
// Windows. On Android it returns Termux's build with its closure.
func ripgrep(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: Ripgrep, About: "Searches files fast", Feature: "Files", Ecosystem: "crates.io", Pin: pin, Linked: []string{"rg"},
		TargetDeps: map[string][]string{"win32-arm64": {packages.Python}},
		Binary:     map[string]string{"win32": "rg.exe", "posix": "rg"},
		Termux:     &packages.Termux{Package: "ripgrep", Main: "bin/rg"},
		URLs: func(version, target string) ([]string, error) {
			triple, ok := packages.RustTriple[target]
			if !ok {
				return nil, fmt.Errorf("ripgrep has no download for %s", target)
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
				return packages.Failure(Ripgrep, "On Windows on Arm it needs vcruntime140.dll from Python, and Python is not installed.", "")
			}
			runtime := filepath.Join(python, "vcruntime140.dll")
			if !fsx.IsFile(runtime) {
				return packages.Failure(Ripgrep, "The installed Python has no vcruntime140.dll.", "")
			}
			return fsx.Copy(runtime, filepath.Join(b.Dir, "vcruntime140.dll"))
		},
	}
}
