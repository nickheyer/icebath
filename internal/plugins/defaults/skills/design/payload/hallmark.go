package payload

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// Folder of Nutlope's Hallmark skill among the projects, and of the project's manifest for Claude Code
const (
	HallmarkSkill    = "hallmark/skills/hallmark"
	hallmarkManifest = "hallmark/.claude-plugin/plugin.json"
	egmManifest      = EGM + "/plugin.json"
)

// Node scripts Hallmark ships beside its skill that icebath runs, each the name of its file without .mjs
var HallmarkScripts = []string{"capture", "imagegen", "install", "install-hook", "lint-hook", "picture", "refcheck", "sloplint",
	"sloplint-render", "theme"}

// Path below the projects of one of Hallmark's scripts. An error for a script it does not ship
func HallmarkScript(name string) (string, error) {
	if !slices.Contains(HallmarkScripts, name) {
		return "", fmt.Errorf("Hallmark does not ship a script named %s.", name)
	}
	return HallmarkSkill + "/scripts/" + name + ".mjs", nil
}

// Theme briefs of Hallmark, below the projects, which /hallmark-install checks
func HallmarkThemes() []string {
	var out []string
	for _, rel := range Under(HallmarkSkill + "/references/themes") {
		if strings.HasSuffix(rel, ".md") {
			out = append(out, rel)
		}
	}
	return out
}

// Manifest of a project read from its file
func manifest(rel string) (Manifest, error) {
	var m Manifest
	data, err := File(rel)
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, fmt.Errorf("The manifest %s does not read: %w", rel, err)
	}
	return m, nil
}

// Hallmark's name, version, licence and home, as its manifest for Claude Code gives them
func Hallmark() (Manifest, error) {
	return manifest(hallmarkManifest)
}

// The Elephant-Goldfish Model's name, version, licence and home, as its manifest gives them
func Goldfish() (Manifest, error) {
	return manifest(egmManifest)
}
