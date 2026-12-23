// Package packages declares the Go toolchain dependency required to build source extensions.
package packages

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
)

// Go is the Go toolchain package name.
const Go = "go"

//go:embed lock.json
var lock []byte

// Official Go release index URL including SHA-256 digests.
const releases = "https://go.dev/dl/?mode=json&include=all"

// Register declares the Go toolchain package for extension source builds.
func Register(host *packages.Packages) {
	host.Register(packages.Declared{Tools: []packages.Package{toolchain(packages.Pins(lock)[Go])}})
}

// Builds static Go toolchain archives (including musl systems) and uses Termux's patched Go package on Android.
func toolchain(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: Go, About: "Builds extensions from Go source", Ecosystem: "Go", Project: "stdlib", Pin: pin, Optional: true, Internal: true,
		Style:  "minor",
		Binary: map[string]string{"posix": "bin/go", "win32": "bin/go.exe"},
		Termux: &packages.Termux{Package: "golang", Main: "bin/go"},
		Probe:  []string{"version"},
		URLs: func(version, target string) ([]string, error) {
			file, ok := archive(version, target)
			if !ok {
				return nil, fmt.Errorf("no Go download available for %s", target)
			}
			return []string{"https://dl.google.com/go/" + file}, nil
		},
		Latest: func(cfg *config.Config, target, _ string) ([]string, error) {
			index, err := read(cfg)
			if err != nil {
				return nil, err
			}
			var out []string
			for _, release := range index {
				version := strings.TrimPrefix(release.Version, "go")
				if file, ok := archive(version, target); release.Stable && ok && release.has(file) {
					out = append(out, version)
				}
			}
			return out, nil
		},
		Digest: func(cfg *config.Config, version, url string) (string, error) {
			index, err := read(cfg)
			if err != nil {
				return "", err
			}
			for _, release := range index {
				for _, file := range release.Files {
					if file.Filename == path.Base(url) {
						return file.SHA256, nil
					}
				}
			}
			return "", fmt.Errorf("no Go checksum published for %s", path.Base(url))
		},
	}
}

// release represents one Go release entry in the JSON index.
type release struct {
	Version string `json:"version"`
	Stable  bool   `json:"stable"`
	Files   []struct {
		Filename string `json:"filename"`
		SHA256   string `json:"sha256"`
	} `json:"files"`
}

func (r release) has(name string) bool {
	for _, file := range r.Files {
		if file.Filename == name {
			return true
		}
	}
	return false
}

// read fetches and parses the Go release index, preserving upstream newest-first order.
func read(cfg *config.Config) ([]release, error) {
	data, err := packages.Fetch(cfg, releases)
	if err != nil {
		return nil, err
	}
	var index []release
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("failed to parse Go release index: %w", err)
	}
	return index, nil
}

// archive returns the archive filename for version and target, or false if unsupported.
func archive(version, target string) (string, bool) {
	system, ok := map[string]string{"win32-x64": "windows-amd64", "win32-arm64": "windows-arm64", "linux-x64": "linux-amd64",
		"linux-arm64": "linux-arm64", "linux-x64-musl": "linux-amd64", "linux-arm64-musl": "linux-arm64", "darwin-x64": "darwin-amd64",
		"darwin-arm64": "darwin-arm64"}[target]
	if !ok {
		return "", false
	}
	if strings.HasPrefix(target, "win32") {
		return "go" + version + "." + system + ".zip", true
	}
	return "go" + version + "." + system + ".tar.gz", true
}
