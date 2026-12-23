package cua

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// unit describes a systemd user unit or XDG autostart entry that launches cua-driver.
type unit struct {
	kind, unit, exec, path string
	// True if the unit runs `cua-driver serve`, with any configured --socket path.
	serve  bool
	socket string
}

// units scans systemd user units and XDG autostart entries under dir (or XDG_CONFIG_HOME) for cua-driver commands.
func units(dir string) []unit {
	home, _ := os.UserHomeDir()
	base := cmp.Or(dir, os.Getenv("XDG_CONFIG_HOME"), filepath.Join(home, ".config"))
	var out []unit
	for _, src := range []struct{ kind, dir, suffix, key string }{
		{"systemd user unit", filepath.Join(base, "systemd", "user"), ".service", "ExecStart"},
		{"XDG autostart entry", filepath.Join(base, "autostart"), ".desktop", "Exec"},
	} {
		entries, err := os.ReadDir(src.dir)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), src.suffix) && fsx.IsFile(filepath.Join(src.dir, e.Name())) {
				names = append(names, e.Name())
			}
		}
		slices.Sort(names)
		for _, name := range names {
			raw, err := os.ReadFile(filepath.Join(src.dir, name))
			if err != nil {
				continue
			}
			for _, line := range strings.Split(strings.TrimPrefix(textOf(raw), "\ufeff"), "\n") {
				rest, ok := strings.CutPrefix(strings.TrimSpace(line), src.key+"=")
				if !ok {
					continue
				}
				tokens := strings.FieldsFunc(rest, unicode.IsSpace)
				if len(tokens) == 0 || !strings.Contains(tokens[0], "cua-driver") {
					continue
				}
				u := unit{kind: src.kind, unit: name, exec: strings.TrimLeft(tokens[0], "-+:!"), path: filepath.Join(src.dir, name)}
				for i, t := range tokens {
					if t == "--socket" && i+1 < len(tokens) && u.socket == "" {
						u.socket = fsx.ExpandHome(strings.ReplaceAll(tokens[i+1], "%h", home))
					}
					u.serve = u.serve || i > 0 && t == "serve"
				}
				out = append(out, u)
			}
		}
	}
	return out
}

// staleUnits returns units with cua-driver executables pointing to a pruned versioned release directory.
func staleUnits(dir string) []unit {
	var out []unit
	home, _ := os.UserHomeDir()
	for _, u := range units(dir) {
		resolved := fsx.ExpandHome(strings.ReplaceAll(u.exec, "%h", home))
		if strings.Contains(resolved, "/packages/releases/") && !fsx.Exists(resolved) {
			out = append(out, u)
		}
	}
	return out
}
