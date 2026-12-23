// Package packages declares the npm package of brv, the ByteRover program.
package packages

import (
	_ "embed"
	"fmt"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
)

// Brv is the package and binary name of the ByteRover program.
const Brv = "brv"

// npm package name in the registry.
const npmName = "byterover-cli"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{brv(packages.Pins(lock)[Brv])}})
}

// brv defines the managed npm package specification for brv, the ByteRover program.
func brv(pin packages.Pin) packages.Package {
	return packages.Package{
		Name: Brv, About: "Manages the ByteRover knowledge tree", Feature: "Memory", Pin: pin, Optional: true, Deps: []string{packages.NPM}, Nested: true,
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
