package packages

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// A package of an ecosystem OSV tracks that is installed on this machine for a feature: a program of the store, a Python distribution of a
// Python set or of a side environment of the profile, or a Node package of a folder whose dependencies a feature of the profile installed
type Dependency struct {
	// PyPI, npm, crates.io or Go, and the name and version as that ecosystem writes them
	Ecosystem, Name, Version string
	// What has it, as a user reads it: the program, the Python set or environment, or the folder of the Node packages
	Of string
	// Name the package manager updates it by, the program or the Python set. Empty for what only an update of everything reaches
	Update string
	// The same for every profile, as the store and the Python sets are
	Shared bool
}

// Every package of an ecosystem OSV tracks that is installed for the features of the profile, read from the files of the store, of the
// environments and of the Node folders without running anything: the programs that say where OSV tracks them, the distributions of every
// Python set installed and of the profile's side environments, and the Node packages of the folders its features installed
func (h *Packages) Dependencies(cfg *config.Config) ([]Dependency, error) {
	var out []Dependency
	var errs []error
	byName, extras := h.index()
	f, err := readFacts(h.store().root, false)
	if err != nil {
		errs = append(errs, err)
	} else {
		for _, name := range slices.Sorted(maps.Keys(byName)) {
			p := byName[name]
			got, ok := f.get(name)
			if p.Ecosystem == "" || !ok || got.Version == "" {
				continue
			}
			version := got.Version
			// Termux's build names the release of upstream it is by the upstream part of its Debian version
			if p.termux(got.Target) {
				version = termuxUpstream(version)
			}
			out = append(out, Dependency{Ecosystem: p.Ecosystem, Name: cmp.Or(p.Project, p.Name), Version: version,
				Of: "the program " + p.Name, Update: p.Name, Shared: true})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(extras)) {
		e := extras[name]
		found, err := distributions(filepath.Join(h.extrasRoot(), e.Name))
		errs = append(errs, err)
		for _, d := range found {
			out = append(out, Dependency{Ecosystem: "PyPI", Name: d[0], Version: d[1], Of: "the Python set " + cmp.Or(e.Title, e.Name),
				Update: e.Name, Shared: true})
		}
	}
	if entries, err := os.ReadDir(environmentsDir(cfg)); err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			found, err := distributions(filepath.Join(environmentsDir(cfg), entry.Name()))
			errs = append(errs, err)
			for _, d := range found {
				out = append(out, Dependency{Ecosystem: "PyPI", Name: d[0], Version: d[1], Of: "the Python environment " + entry.Name()})
			}
		}
	}
	for _, tree := range h.trees(cfg) {
		for _, d := range NodeModules(tree) {
			out = append(out, Dependency{Ecosystem: "npm", Name: d[0], Version: d[1], Of: "the Node packages of " + tree})
		}
	}
	return out, errors.Join(errs...)
}

// Name and version of every distribution of the environment in use under the root of a Python set or a side environment, as the metadata
// of each says. None when no environment is in use there
func distributions(root string) ([][2]string, error) {
	record, err := selected(root)
	if err != nil || len(record) == 0 {
		return nil, err
	}
	generation, _ := record["generation"].(string)
	venv := filepath.Join(root, generation, "venv")
	var infos []string
	for _, pattern := range []string{filepath.Join(venv, "lib", "python*", "site-packages", "*.dist-info"),
		filepath.Join(venv, "Lib", "site-packages", "*.dist-info")} {
		found, _ := filepath.Glob(pattern)
		infos = append(infos, found...)
	}
	var out [][2]string
	for _, info := range infos {
		if name, version := described(filepath.Join(info, "METADATA")); name != "" && version != "" {
			out = append(out, [2]string{name, version})
		}
	}
	return out, nil
}

// Name and version the header of a distribution's metadata gives, empty when the file does not read
func described(path string) (string, string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ""
	}
	var name, version string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			break
		}
		if value, ok := strings.CutPrefix(line, "Name:"); ok && name == "" {
			name = strings.TrimSpace(value)
		}
		if value, ok := strings.CutPrefix(line, "Version:"); ok && version == "" {
			version = strings.TrimSpace(value)
		}
	}
	return name, version
}

// Name and version of every Node package installed in the folder, as the lock npm keeps of node_modules says, otherwise the lock beside the
// package.json. None when neither reads
func NodeModules(tree string) [][2]string {
	var lock struct {
		Packages map[string]struct {
			Version string `json:"version"`
			Link    bool   `json:"link"`
		} `json:"packages"`
	}
	for _, path := range []string{filepath.Join(tree, "node_modules", ".package-lock.json"), filepath.Join(tree, "package-lock.json")} {
		data, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(data, &lock) != nil || len(lock.Packages) == 0 {
			continue
		}
		var out [][2]string
		for _, key := range slices.Sorted(maps.Keys(lock.Packages)) {
			entry := lock.Packages[key]
			at := strings.LastIndex(key, "node_modules/")
			if at < 0 || entry.Link || entry.Version == "" {
				continue
			}
			out = append(out, [2]string{key[at+len("node_modules/"):], entry.Version})
		}
		return out
	}
	return nil
}
