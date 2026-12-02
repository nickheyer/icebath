// Programs the ByteRover service runs: brv, the ByteRover command line, an npm package installed on the Node the package manager keeps
package packages

import (
	_ "embed"
	"fmt"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
)

// Name of the brv package, and of its program
const Brv = "brv"

// Package of the npm registry brv comes from
const npmName = "byterover-cli"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{brv(packages.Pins(lock)[Brv])}})
}

// brv installed by the managed npm from its checked tarball, the packages it needs fetched from the npm registry
func brv(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: Brv, About: "Keeps the ByteRover knowledge tree", Feature: "Memory", Pin: pin, Optional: true, Deps: []string{packages.NPM}, Nested: true,
		NoProbe: true,
		Binary:  map[string]string{"posix": "bin/brv", "win32": "brv.cmd"},
		URLs: func(version, _ string) ([]string, error) {
			return []string{fmt.Sprintf("https://registry.npmjs.org/%s/-/%s-%s.tgz", npmName, npmName, version)}, nil
		},
		Latest: func(cfg *config.Config, _, _ string) ([]string, error) {
			latest, err := packages.NpmLatest(cfg, npmName)
			if err != nil {
				return nil, err
			}
			return []string{latest}, nil
		},
		Unpack: func(b *packages.Build, archive string) error { return b.NpmInstall(Brv, archive) },
	}
}
