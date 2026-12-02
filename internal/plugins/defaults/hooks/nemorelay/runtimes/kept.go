package runtimes

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The plugins file the runtime of the profile reads in place of the person's: the person's own while nothing is kept off and it is there,
// else a copy of it written beside it, so what it names relative to its folder reads the same, with every plugin kept off taken out. Relay
// reads an explicit file in place of discovering the user's, so a plugin kept off never reaches it from either. The report is a reading of
// the person's file, which names the id and manifest of each dynamic plugin; empty for no copy
func Copied(file, profile string, off []string, report bridge.Report) (string, error) {
	if len(off) == 0 && fsx.IsFile(file) {
		return file, nil
	}
	document := map[string]any{}
	data, err := os.ReadFile(file)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return "", err
	default:
		if err := toml.Unmarshal(data, &document); err != nil {
			return "", fmt.Errorf("The plugins file %s does not read as TOML: %v", file, err)
		}
	}
	// What names a dynamic plugin kept off in its record: its id and its manifest as the reading gave them
	named := slices.Clone(off)
	for _, plugin := range report.Dynamic {
		if slices.Contains(off, plugin.ID) || slices.Contains(off, plugin.Manifest) {
			named = append(named, plugin.ID, plugin.Manifest)
		}
	}
	prune(document, off, named)
	out, err := toml.Marshal(document)
	if err != nil {
		return "", err
	}
	copied := CopyOf(file, profile)
	if err := fsx.Write(copied, out, 0o600); err != nil {
		return "", fmt.Errorf("A copy of the plugins file without the plugins kept off could not be written beside it, at %s: %v", copied, err)
	}
	return copied, nil
}

// Where the copy of a plugins file without the plugins kept off for the profile is written: beside it, hidden, named for the profile
func CopyOf(file, profile string) string {
	base := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	return filepath.Join(filepath.Dir(file), "."+base+".icebath-"+profile+".toml")
}

// Takes out of a plugins document, at any depth, every component whose kind is kept off, and every dynamic plugin record that names a plugin
// kept off by any of its values: its id, its manifest or a name it was kept off by
func prune(value any, off, named []string) {
	table, ok := value.(map[string]any)
	if !ok {
		return
	}
	for key, inner := range table {
		list, isList := inner.([]any)
		if !isList {
			prune(inner, off, named)
			continue
		}
		kept := list[:0:0]
		for _, item := range list {
			record, isRecord := item.(map[string]any)
			switch {
			case isRecord && key == "components" && slices.Contains(off, text(record["kind"])):
				continue
			case isRecord && key == "dynamic" && names(record, named):
				continue
			}
			prune(item, off, named)
			kept = append(kept, item)
		}
		table[key] = kept
	}
}

// Whether a record names one of the names by a value of its own
func names(record map[string]any, named []string) bool {
	for _, value := range record {
		if s := text(value); s != "" && slices.Contains(named, s) {
			return true
		}
	}
	return false
}

func text(value any) string {
	s, _ := value.(string)
	return s
}
