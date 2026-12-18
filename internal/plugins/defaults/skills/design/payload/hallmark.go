package payload

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Embedded paths for Hallmark skill, Hallmark manifest, and EGM manifest.
const (
	HallmarkSkill    = "hallmark/skills/hallmark"
	hallmarkManifest = "hallmark/.claude-plugin/plugin.json"
	egmManifest      = EGM + "/plugin.json"
)

// HallmarkScripts lists Node script names shipped with Hallmark.
var HallmarkScripts = []string{"capture", "imagegen", "install", "install-hook", "lint-hook", "picture", "refcheck", "sloplint",
	"sloplint-render", "theme"}

// HallmarkScript returns the embedded path for a named Hallmark script.
func HallmarkScript(name string) (string, error) {
	if !slices.Contains(HallmarkScripts, name) {
		return "", fmt.Errorf("Hallmark has no script named %s.", name)
	}
	return HallmarkSkill + "/scripts/" + name + ".mjs", nil
}

// HallmarkThemes returns sorted theme brief paths checked by /hallmark-install.
func HallmarkThemes() []string {
	var out []string
	for _, rel := range Under(HallmarkSkill + "/references/themes") {
		if strings.HasSuffix(rel, ".md") {
			out = append(out, rel)
		}
	}
	return out
}

// manifest loads and decodes the plugin manifest file rel through read.
func manifest(read func(rel string) ([]byte, error), rel string) (Manifest, error) {
	var m Manifest
	data, err := read(rel)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("failed to parse manifest %s: %w", rel, err)
	}
	return m, nil
}

// Hallmark returns the Hallmark plugin manifest, read through read.
func Hallmark(read func(rel string) ([]byte, error)) (Manifest, error) {
	return manifest(read, hallmarkManifest)
}

// Goldfish returns the EGM plugin manifest, read through read.
func Goldfish(read func(rel string) ([]byte, error)) (Manifest, error) {
	return manifest(read, egmManifest)
}
