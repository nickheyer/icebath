package profile

import (
	"bytes"
	"slices"
	"strconv"

	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// listIdentities lists mapping keys used to match sequence records across reordered YAML lists.
var listIdentities = []string{"name", "id", "key"}

// Unkeyed strips credential keys from config.yaml data while preserving formatting, or returns data unchanged if invalid YAML.
func Unkeyed(cfg *config.Config, data []byte) []byte {
	stripped, err := config.Without(bytes.TrimPrefix(data, bom), func(settings *yaml.Node) { stripSecrets(cfg, settings, nil) })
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
	secret, declaredSecret := cfg.SecretAt(), cfg.DeclaredSecretAt()
	merged, err := config.Without(bytes.TrimPrefix(data, bom), func(settings *yaml.Node) {
		putBack(secret, declaredSecret, settings, doc.Content[0], nil)
	})
	if err != nil {
		return data
	}
	return merged
}

// holdsCredentials reports whether node or any descendant under path holds a literal credential.
func holdsCredentials(secret func([]string) bool, path []string, node *yaml.Node) bool {
	node = derefNode(node)
	if node == nil {
		return false
	}
	switch node.Kind {
	case yaml.ScalarNode:
		return scalarCredential(secret, path, node)
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			if holdsCredentials(secret, append(slices.Clip(path), node.Content[i].Value), node.Content[i+1]) {
				return true
			}
		}
	case yaml.SequenceNode:
		for idx, item := range node.Content {
			if holdsCredentials(secret, append(slices.Clip(path), strconv.Itoa(idx)), item) {
				return true
			}
		}
	}
	return false
}

// mapIdentity returns a stable field=value marker for a YAML mapping item when it has a scalar name, id, or key field.
func mapIdentity(node *yaml.Node) string {
	node = derefNode(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return ""
	}
	for _, field := range listIdentities {
		for i := 0; i+1 < len(node.Content); i += 2 {
			val := derefNode(node.Content[i+1])
			if node.Content[i].Value == field && val != nil && val.Kind == yaml.ScalarNode && val.Tag != "!!null" && val.Value != "" {
				return field + "=" + val.Value
			}
		}
	}
	return ""
}

// putBack copies missing credential keys and secret sequence elements recursively from from into into.
func putBack(secret, declaredSecret func([]string) bool, into, from *yaml.Node, path []string) {
	into, from = derefNode(into), derefNode(from)
	if into == nil || from == nil || into.Kind != yaml.MappingNode || from.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(from.Content); i += 2 {
		name, value := from.Content[i], from.Content[i+1]
		atPath := append(slices.Clip(path), name.Value)
		at := -1
		for j := 0; j+1 < len(into.Content); j += 2 {
			if into.Content[j].Value == name.Value {
				at = j
				break
			}
		}
		fromTarget := derefNode(value)
		if fromTarget == nil {
			continue
		}
		var intoTarget *yaml.Node
		if at >= 0 {
			intoTarget = derefNode(into.Content[at+1])
		}
		switch {
		case scalarCredential(secret, atPath, fromTarget) && at < 0:
			into.Content = append(into.Content, name, value)
		case scalarCredential(secret, atPath, fromTarget) && intoTarget != nil &&
			(intoTarget.Tag == "!!null" || intoTarget.Value == "" && intoTarget.Kind == yaml.ScalarNode):
			into.Content[at+1] = value
		case (fromTarget.Kind == yaml.MappingNode || fromTarget.Kind == yaml.SequenceNode) && at < 0 &&
			declaredSecret(atPath) && holdsCredentials(secret, atPath, fromTarget):
			into.Content = append(into.Content, name, value)
		case fromTarget.Kind == yaml.MappingNode && intoTarget != nil && intoTarget.Kind == yaml.MappingNode:
			putBack(secret, declaredSecret, intoTarget, fromTarget, atPath)
		case fromTarget.Kind == yaml.SequenceNode && intoTarget != nil && intoTarget.Kind == yaml.SequenceNode:
			putBackSeq(secret, declaredSecret, intoTarget, fromTarget, atPath)
		}
	}
}

// putBackSeq restores missing credential scalars and nested record credentials inside a YAML sequence.
func putBackSeq(secret, declaredSecret func([]string) bool, into, from *yaml.Node, path []string) {
	usedFrom := make([]bool, len(from.Content))
	for k, intoItem := range into.Content {
		intoTarget := derefNode(intoItem)
		if intoTarget == nil {
			continue
		}
		elemPath := append(slices.Clip(path), strconv.Itoa(k))
		switch intoTarget.Kind {
		case yaml.MappingNode:
			match := -1
			if id := mapIdentity(intoTarget); id != "" {
				for idx, fromItem := range from.Content {
					if !usedFrom[idx] && mapIdentity(fromItem) == id {
						match = idx
						break
					}
				}
			} else if k < len(from.Content) && !usedFrom[k] {
				if fromTarget := derefNode(from.Content[k]); fromTarget != nil && fromTarget.Kind == yaml.MappingNode && mapIdentity(fromTarget) == "" {
					match = k
				}
			}
			if match >= 0 {
				usedFrom[match] = true
				putBack(secret, declaredSecret, intoTarget, from.Content[match], elemPath)
			}
		case yaml.SequenceNode:
			if k < len(from.Content) {
				if fromTarget := derefNode(from.Content[k]); fromTarget != nil && fromTarget.Kind == yaml.SequenceNode {
					usedFrom[k] = true
					putBackSeq(secret, declaredSecret, intoTarget, fromTarget, elemPath)
				}
			}
		}
	}
	for idx, fromItem := range from.Content {
		elemPath := append(slices.Clip(path), strconv.Itoa(idx))
		fromTarget := derefNode(fromItem)
		if fromTarget == nil || !scalarCredential(secret, elemPath, fromTarget) {
			continue
		}
		exists := slices.ContainsFunc(into.Content, func(existing *yaml.Node) bool {
			t := derefNode(existing)
			return t != nil && t.Kind == yaml.ScalarNode && t.Value == fromTarget.Value
		})
		if !exists {
			into.Content = append(into.Content, fromItem)
		}
	}
}
