// What extensions need on this machine: the Go toolchain, which builds an extension of Go source as it installs
package packages

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
)

// Name of the Go toolchain package
const Go = "go"

//go:embed lock.json
var lock []byte

// Index of Go releases with the digest of each archive
const releases = "https://go.dev/dl/?mode=json&include=all"

// Declares the Go toolchain, its release index read with the settings of the profile whose update looks for a newer one
func Register(host *packages.Packages) {
	host.Register(packages.Declared{Tools: []packages.Package{toolchain(packages.Pins(lock)[Go])}})
}

// Go's own archives for each target, its static toolchain serving musl systems too. Termux's build of Go, with Android's patches, and its
// closure on Android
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
				return nil, fmt.Errorf("There is no Go download for %s.", target)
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
			return "", fmt.Errorf("Go does not publish a digest for %s.", path.Base(url))
		},
	}
}

// One release of the index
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

// Releases of the index, newest first as Go lists them
func read(cfg *config.Config) ([]release, error) {
	data, err := packages.Fetch(cfg, releases)
	if err != nil {
		return nil, err
	}
	var index []release
	if err := json.Unmarshal(data, &index); err != nil {
		return nil, fmt.Errorf("The index of Go releases is not one icebath can read: %w", err)
	}
	return index, nil
}

// Archive of the version for the target, false for a target Go makes none for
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
