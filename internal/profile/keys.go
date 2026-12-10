package profile

import (
	"bytes"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// Unkeyed strips credential keys from config.yaml data while preserving formatting, or returns data unchanged if invalid YAML.
func Unkeyed(cfg *config.Config, data []byte) []byte {
	stripped, err := config.Without(bytes.TrimPrefix(data, bom), func(settings *yaml.Node) { stripSecrets(cfg, settings, "") })
	if err != nil {
		return data
	}
	return stripped
}

// Rekeyed merges missing credential keys from live config.yaml into stripped config data, or returns data unchanged if either fails to parse.
func Rekeyed(cfg *config.Config, data, live []byte) []byte {
	var doc yaml.Node
	if yaml.Unmarshal(bytes.TrimPrefix(live, bom), &doc) != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 ||
		doc.Content[0].Kind != yaml.MappingNode {
		return data
	}
	merged, err := config.Without(bytes.TrimPrefix(data, bom), func(settings *yaml.Node) { putBack(cfg, settings, doc.Content[0], "") })
	if err != nil {
		return data
	}
	return merged
}

// putBack copies missing credential keys recursively from from into into.
func putBack(cfg *config.Config, into, from *yaml.Node, prefix string) {
	for i := 0; i+1 < len(from.Content); i += 2 {
		name, value := from.Content[i], from.Content[i+1]
		key := name.Value
		if prefix != "" {
			key = prefix + "." + key
		}
		at := -1
		for j := 0; j+1 < len(into.Content); j += 2 {
			if into.Content[j].Value == name.Value {
				at = j
				break
			}
		}
		switch {
		case credential(cfg, key, value) && at < 0:
			into.Content = append(into.Content, name, value)
		case credential(cfg, key, value) && (into.Content[at+1].Tag == "!!null" || into.Content[at+1].Value == "" &&
			into.Content[at+1].Kind == yaml.ScalarNode):
			into.Content[at+1] = value
		case value.Kind == yaml.MappingNode && at >= 0 && into.Content[at+1].Kind == yaml.MappingNode:
			putBack(cfg, into.Content[at+1], value, key)
		}
	}
}
