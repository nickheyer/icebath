// Programs the Codex app runs: codex, from the archives OpenAI publishes with each release, each checked by its digest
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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	codexappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/config"
)

// Where Codex is made and released, the one place every download of it comes from, and the start of the tag of each release
const (
	repository = "openai/codex"
	Releases   = "https://github.com/" + repository + "/releases"
	tagged     = "rust-v"
)

// What a release of Codex is named, after the start of its tag: a version, which the address of its archives and the folder it is kept in
// are made of, so a tag of any other shape is none
var release = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)*(?:-[0-9A-Za-z.]+)?(?:\+[0-9A-Za-z.]+)?$`)

// Archive each target installs, after codex- in its name: the static Linux builds serve glibc and musl alike
var archives = map[string]string{
	"darwin-arm64":     "aarch64-apple-darwin.tar.gz",
	"darwin-x64":       "x86_64-apple-darwin.tar.gz",
	"linux-arm64":      "aarch64-unknown-linux-musl.tar.gz",
	"linux-arm64-musl": "aarch64-unknown-linux-musl.tar.gz",
	"linux-x64":        "x86_64-unknown-linux-musl.tar.gz",
	"linux-x64-musl":   "x86_64-unknown-linux-musl.tar.gz",
	"win32-arm64":      "aarch64-pc-windows-msvc.exe.zip",
	"win32-x64":        "x86_64-pc-windows-msvc.exe.zip",
}

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{codex(packages.Pins(lock)[codexappconfig.Name])}})
}

func codex(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: codexappconfig.Name, About: "Does the agent's work as the Codex app", Feature: "Codex app", Pin: pin, Optional: true,
		Ecosystem: "npm", Project: "@openai/codex",
		Gaps:   map[string]string{packages.Android: "Codex does not publish an Android build"},
		Binary: map[string]string{"posix": "codex", "win32": "codex.exe"},
		URLs: func(version, target string) ([]string, error) {
			archive, ok := archives[target]
			if !ok {
				return nil, fmt.Errorf("Codex does not publish a build for %s.", target)
			}
			if !release.MatchString(version) {
				return nil, fmt.Errorf("%q is no release of Codex.", version)
			}
			return []string{fmt.Sprintf("%s/download/%s%s/codex-%s", Releases, tagged, version, archive)}, nil
		},
		Latest: func(cfg *config.Config, _, _ string) ([]string, error) {
			tags, err := packages.GitHubTags(cfg, repository, tagged)
			return slices.DeleteFunc(tags, func(tag string) bool { return !release.MatchString(tag) }), err
		},
		Digest: func(cfg *config.Config, version, url string) (string, error) {
			if !release.MatchString(version) {
				return "", fmt.Errorf("%q is no release of Codex.", version)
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

// Names the one program an archive holds codex, as the archives carry the build's target in its name
func stage(b *packages.Build) error {
	if len(b.Archives) == 0 {
		return fmt.Errorf("The lock file does not pin a %s archive for %s.", codexappconfig.Name, b.Target)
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
		return packages.Failure(codexappconfig.Name, "Its archive does not hold the program "+name+".", "")
	}
	to := filepath.Join(b.Dir, program)
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return os.Chmod(to, 0o755)
}
