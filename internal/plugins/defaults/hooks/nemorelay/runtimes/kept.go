package runtimes

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/nemorelay/bridge"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Copied returns the plugins file path for profile, writing a filtered copy beside it when plugins are disabled.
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
			return "", fmt.Errorf("The plugins file %s is not valid TOML: %v", file, err)
		}
	}
	// Collect both IDs and manifest names for disabled dynamic plugins.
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
		return "", fmt.Errorf("Failed to write filtered plugins file at %s: %v", copied, err)
	}
	return copied, nil
}

// CopyOf returns the hidden per-profile filtered plugins file path beside file.
func CopyOf(file, profile string) string {
	base := strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	return filepath.Join(filepath.Dir(file), "."+base+".icebath-"+profile+".toml")
}

// prune recursively removes disabled components and dynamic plugins from the parsed TOML document.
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

// names reports whether any string value in record matches named.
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
