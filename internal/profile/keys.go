package profile

import (
	"bytes"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// A config.yaml of the profile of the settings without the credentials it holds, the rest kept as written, as an export writes it; the
// data as it is when it does not parse
func Unkeyed(cfg *config.Config, data []byte) []byte {
	stripped, err := config.Without(bytes.TrimPrefix(data, bom), func(settings *yaml.Node) { stripSecrets(cfg, settings, "") })
	if err != nil {
		return data
	}
	return stripped
}

// A config.yaml that holds no credentials, such as one a backup without keys holds, with each credential of live put back where it holds
// none, so writing it over live keeps the keys live has. The data as it is when either does not parse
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

// Puts each credential of the mapping from into the mapping into where it holds none of that key, the mappings below them gone through
// alike where both hold one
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
