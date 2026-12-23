// Package packages registers the downloadable Codex CLI binary package and verifies release digests.
package packages

import (
	_ "embed"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	codexappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
)

// GitHub repository and tag prefix for official Codex releases.
const (
	repository = "openai/codex"
	Releases   = "https://github.com/" + repository + "/releases"
	tagged     = "rust-v"
)

// release matches semantic version tags stripped of the release tag prefix, compiled on first use.
var release = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*(?:-[0-9A-Za-z.]+)?(?:\+[0-9A-Za-z.]+)?$`)
})

// archives maps target triples to Codex release archive suffixes (musl builds run on both glibc and musl Linux), built on first use.
var archives = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"darwin-arm64":     "aarch64-apple-darwin.tar.gz",
		"darwin-x64":       "x86_64-apple-darwin.tar.gz",
		"linux-arm64":      "aarch64-unknown-linux-musl.tar.gz",
		"linux-arm64-musl": "aarch64-unknown-linux-musl.tar.gz",
		"linux-x64":        "x86_64-unknown-linux-musl.tar.gz",
		"linux-x64-musl":   "x86_64-unknown-linux-musl.tar.gz",
		"win32-arm64":      "aarch64-pc-windows-msvc.exe.zip",
		"win32-x64":        "x86_64-pc-windows-msvc.exe.zip",
	}
})

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{codex(packages.Pins(lock)[codexappconfig.Name])}})
}

func codex(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: codexappconfig.Name, About: "Runs agent sessions through the Codex CLI", Feature: "Codex app", Section: codexappconfig.Key, Pin: pin, Optional: true,
		Ecosystem: "npm", Project: "@openai/codex",
		Gaps:   map[string]string{packages.Android: "Codex does not publish an Android build"},
		Binary: map[string]string{"posix": "codex", "win32": "codex.exe"},
		URLs: func(version, target string) ([]string, error) {
			archive, ok := archives()[target]
			if !ok {
				return nil, fmt.Errorf("Codex does not publish a build for %s.", target)
			}
			if !release().MatchString(version) {
				return nil, fmt.Errorf("%q is not a valid Codex release version.", version)
			}
			return []string{fmt.Sprintf("%s/download/%s%s/codex-%s", Releases, tagged, version, archive)}, nil
		},
		Latest: func(cfg *config.Config, _, _ string) ([]string, error) {
			tags, err := packages.GitHubTags(cfg, repository, tagged)
			valid := release()
			return slices.DeleteFunc(tags, func(tag string) bool { return !valid.MatchString(tag) }), err
		},
		Digest: func(cfg *config.Config, version, url string) (string, error) {
			if !release().MatchString(version) {
				return "", fmt.Errorf("%q is not a valid Codex release version.", version)
			}
			digests, err := packages.GitHubDigests(cfg, repository, tagged+version)
			if err != nil {
				return "", err
			}
			return digests[path.Base(url)], nil
		},
		Stage: stage,
	}
}

// stage renames the target-suffixed binary extracted from the archive to codex or codex.exe.
func stage(b *packages.Build) error {
	if len(b.Archives) == 0 {
		return fmt.Errorf("lock file does not pin a %s archive for %s", codexappconfig.Name, b.Target)
	}
	name := path.Base(b.Archives[0].URL)
	for _, suffix := range []string{".tar.gz", ".zip"} {
		name = strings.TrimSuffix(name, suffix)
	}
	program := "codex"
	if strings.HasSuffix(name, ".exe") {
		program = "codex.exe"
	}
	from := filepath.Join(b.Dir, name)
	if info, err := os.Lstat(from); err != nil || !info.Mode().IsRegular() {
		return packages.Failure(codexappconfig.Name, "Archive is missing binary "+name+".", "")
	}
	to := filepath.Join(b.Dir, program)
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return os.Chmod(to, 0o755)
}
