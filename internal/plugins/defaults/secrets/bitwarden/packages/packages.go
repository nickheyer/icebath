package packages

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Bws is the package name of bws, the program of Bitwarden Secrets Manager.
const Bws = "bws"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{bws(packages.Pins(lock)[Bws])}})
}

// bws defines the bws package using Linux static musl and macOS universal builds. Android is unsupported.
func bws(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: Bws, About: "Reads API keys from Bitwarden", Feature: "Secret stores", Section: bitwardenconfig.Key, Ecosystem: "crates.io", Pin: pin, Optional: true,
		Gaps:   map[string]string{packages.Android: "Bitwarden does not publish a bws build for Android."},
		Binary: map[string]string{"posix": "bws", "win32": "bws.exe"},
		URLs: func(version, target string) ([]string, error) {
			triple, ok := packages.RustTriple()[target]
			if !ok {
				return nil, fmt.Errorf("no bws download is available for %s", target)
			}
			platform := strings.ReplaceAll(triple, "linux-gnu", "linux-musl")
			if strings.HasPrefix(target, "darwin") {
				platform = "macos-universal"
			}
			return []string{fmt.Sprintf("https://github.com/bitwarden/sdk-sm/releases/download/bws-v%s/bws-%s-%s.zip", version, platform, version)}, nil
		},
		// Zip archives omit POSIX executable mode bits.
		Stage: func(b *packages.Build) error {
			if err := packages.Flatten(b.Dir); err != nil {
				return err
			}
			bin := filepath.Join(b.Dir, "bws")
			if strings.HasPrefix(b.Target, "win32") {
				bin += ".exe"
			}
			if fsx.IsFile(bin) {
				return os.Chmod(bin, 0o755)
			}
			return nil
		},
	}
}
