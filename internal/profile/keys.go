package profile

import (
	"bytes"
	"errors"
	"slices"
	"strconv"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// listIdentities lists mapping keys used to match sequence records across reordered YAML lists.
var listIdentities = []string{"name", "id", "key"}

// Unkeyed strips credential keys from config.yaml data while preserving formatting. Data that cannot be read as a YAML mapping of
// settings is refused with *config.UnparsedError and never returned, because it would carry every credential written in it.
func Unkeyed(cfg *config.Config, data []byte) ([]byte, error) {
	budget := copyLimit
	spent := false
	stripped, err := config.Without(bytes.TrimPrefix(data, bom), func(settings *yaml.Node) {
		spent = !stripSecrets(cfg, settings, nil, &budget)
	})
	if err != nil {
		return nil, err
	}
	if spent {
		return nil, &ValueError{"config.yaml uses too many YAML aliases to strip credentials safely. Expand the aliases and try again."}
	}
	return stripped, nil
}

// unkeyable formats *config.UnparsedError for the user when profile name's config.yaml fails YAML parsing.
// refused describes the blocked operation and again describes what to retry after fixing. Other errors pass through unchanged.
func unkeyable(err error, name, refused, again string) error {
	if unparsed, ok := errors.AsType[*config.UnparsedError](err); ok {
		return &ValueError{unparsed.Refusal("config.yaml in profile "+name, refused, again)}
	}
	return err
}

// copyLimit caps how many YAML nodes a single Rekeyed pass will copy, guarding against exponential alias expansion.
const copyLimit = 1 << 16

// Rekeyed merges missing credential keys from live config.yaml into stripped config data. Each credential is put back as a copy with
// its aliases resolved and its anchors dropped, so the result reads the same whatever the two files share by anchor. It returns data
// unchanged if either file fails to parse or the copies would pass copyLimit.
func Rekeyed(cfg *config.Config, data, live []byte) []byte {
	var doc yaml.Node
	if yaml.Unmarshal(bytes.TrimPrefix(live, bom), &doc) != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 ||
		doc.Content[0].Kind != yaml.MappingNode {
		return data
	}
	config.PlainKeys(doc.Content[0])
	omitRecursiveAliases(doc.Content[0])
	pass := rekeying{secret: cfg.SecretAt(), declaredSecret: cfg.DeclaredSecretAt(), left: copyLimit, visits: copyLimit,
		displaced: map[*yaml.Node]bool{}}
	merged, err := config.Without(bytes.TrimPrefix(data, bom), func(settings *yaml.Node) {
		omitRecursiveAliases(settings)
		pass.putBack(settings, doc.Content[0], nil)
		pass.detach(settings)
	})
	if err != nil {
		return data
	}
	if pass.spent {
		log.Warn().Msg("config.yaml has too many YAML aliases to restore credentials safely, so credentials were not restored. " +
			"Expand the shared values inline and restore again.")
		return data
	}
	return merged
}

// rekeying tracks state for a single pass that restores live credentials into a scrubbed YAML document.
type rekeying struct {
	// secret reports whether a credential belongs at a path, declaredSecret whether the schema marks the path or a group above it Secret
	secret, declaredSecret func([]string) bool
	// left counts the nodes the pass may still copy
	left int
	// visits counts the nodes the pass may still inspect across alias expansions
	visits int
	// spent reports that the pass ran out of copy or visit budget
	spent bool
	// puts counts what the pass has put into the restored document
	puts int
	// displaced tracks anchored nodes in the restored document replaced by restored credentials
	displaced map[*yaml.Node]bool
}

// resolvedCopy returns a self-contained copy of node with all aliases expanded inline under the alias's
// comments and all anchors removed. Returns nil once the copy budget is exhausted. Recursive aliases
// are stripped beforehand so traversal always terminates.
func (r *rekeying) resolvedCopy(node *yaml.Node) *yaml.Node {
	if r.left <= 0 {
		r.spent = true
		return nil
	}
	r.left--
	target := derefNode(node)
	out := *target
	out.Anchor, out.Content = "", nil
	if node != target {
		out.HeadComment, out.LineComment, out.FootComment = node.HeadComment, node.LineComment, node.FootComment
	}
	for _, child := range target.Content {
		copied := r.resolvedCopy(child)
		if copied == nil {
			return nil
		}
		out.Content = append(out.Content, copied)
	}
	return &out
}

// add puts copies of live nodes at the end of into, all of them or none when the pass runs out of copies.
func (r *rekeying) add(into *yaml.Node, live ...*yaml.Node) {
	copies := make([]*yaml.Node, 0, len(live))
	for _, node := range live {
		copied := r.resolvedCopy(node)
		if copied == nil {
			return
		}
		copies = append(copies, copied)
	}
	into.Content = append(into.Content, copies...)
	r.puts++
}

// within runs put on the collection at parent.Content[i] in the restored document. When an alias is present,
// put operates on an expanded copy and replaces the alias only if put inserted credentials, preventing
// credentials restored at one path from leaking to other paths sharing the anchor.
func (r *rekeying) within(parent *yaml.Node, i int, put func(target *yaml.Node)) {
	site := parent.Content[i]
	if site.Kind != yaml.AliasNode {
		put(site)
		return
	}
	own := r.resolvedCopy(site)
	if own == nil {
		return
	}
	before := r.puts
	put(own)
	if r.puts != before {
		parent.Content[i] = own
	}
}

// visit consumes one node visit from the pass budget and reports whether the walk may continue.
func (r *rekeying) visit() bool {
	if r.spent {
		return false
	}
	if r.visits <= 0 {
		r.spent = true
		return false
	}
	r.visits--
	return true
}

// detach replaces any alias pointing to a displaced empty anchor under node with its own copy of that
// empty value so the alias neither dangles nor inherits the credential that replaced its anchor.
func (r *rekeying) detach(node *yaml.Node) {
	if len(r.displaced) == 0 || r.spent {
		return
	}
	for i, child := range node.Content {
		if child.Kind != yaml.AliasNode || !r.displaced[child.Alias] {
			r.detach(child)
			continue
		}
		own := *child.Alias
		own.Anchor = ""
		own.HeadComment, own.LineComment, own.FootComment = child.HeadComment, child.LineComment, child.FootComment
		node.Content[i] = &own
	}
}

// holdsCredentials reports whether node or any descendant under path holds a literal credential.
func (r *rekeying) holdsCredentials(path []string, node *yaml.Node) bool {
	if !r.visit() {
		return false
	}
	node = derefNode(node)
	if node == nil {
		return false
	}
	switch node.Kind {
	case yaml.ScalarNode:
		return scalarCredential(r.secret, path, node)
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			keyNode, valNode := node.Content[i], node.Content[i+1]
			if config.Merging(keyNode) {
				if r.mergeHoldsCredentials(path, valNode) {
					return true
				}
			} else if r.holdsCredentials(append(slices.Clip(path), keyNode.Value), valNode) {
				return true
			}
			if r.spent {
				return false
			}
		}
	case yaml.SequenceNode:
		for idx, item := range node.Content {
			if r.holdsCredentials(append(slices.Clip(path), strconv.Itoa(idx)), item) {
				return true
			}
			if r.spent {
				return false
			}
		}
	}
	return false
}

// mergeHoldsCredentials reports whether a << merge target (mapping or sequence of mappings) holds a literal credential at path.
func (r *rekeying) mergeHoldsCredentials(path []string, value *yaml.Node) bool {
	if !r.visit() {
		return false
	}
	target := derefNode(value)
	if target == nil {
		return false
	}
	switch target.Kind {
	case yaml.MappingNode:
		return r.holdsCredentials(path, target)
	case yaml.SequenceNode:
		for _, item := range target.Content {
			if r.mergeHoldsCredentials(path, item) {
				return true
			}
			if r.spent {
				return false
			}
		}
	}
	return false
}

// mapIdentity returns a stable field=value marker for a YAML mapping item when it has a non-credential scalar name, id, or key field.
func mapIdentity(secret func([]string) bool, path []string, node *yaml.Node) string {
	node = derefNode(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return ""
	}
	for _, field := range listIdentities {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if config.Merging(node.Content[i]) || node.Content[i].Value != field {
				continue
			}
			val := derefNode(node.Content[i+1])
			if val == nil || val.Kind != yaml.ScalarNode || val.Tag == "!!null" || val.Value == "" {
				continue
			}
			if scalarCredential(secret, append(slices.Clip(path), field), val) {
				continue
			}
			return field + "=" + val.Value
		}
	}
	return ""
}

// putBack recursively copies missing credential keys and secret sequence elements from the live mapping
// into the restored mapping (which is always a concrete mapping node, never an alias).
func (r *rekeying) putBack(into, from *yaml.Node, path []string) {
	if !r.visit() {
		return
	}
	from = derefNode(from)
	if into == nil || from == nil || into.Kind != yaml.MappingNode || from.Kind != yaml.MappingNode {
		return
	}
	secret, declaredSecret := r.secret, r.declaredSecret
	// Process direct keys before << merge keys so explicit entries take precedence over merged defaults.
	var merges []*yaml.Node
	for i := 0; i+1 < len(from.Content); i += 2 {
		if !r.visit() {
			return
		}
		name, value := from.Content[i], from.Content[i+1]
		if config.Merging(name) {
			merges = append(merges, value)
			continue
		}
		atPath := append(slices.Clip(path), name.Value)
		at := -1
		for j := 0; j+1 < len(into.Content); j += 2 {
			if !config.Merging(into.Content[j]) && into.Content[j].Value == name.Value {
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
			r.add(into, name, value)
		case scalarCredential(secret, atPath, fromTarget) && intoTarget != nil &&
			(intoTarget.Tag == "!!null" || intoTarget.Value == "" && intoTarget.Kind == yaml.ScalarNode):
			copied := r.resolvedCopy(value)
			if copied == nil {
				return
			}
			if held := into.Content[at+1]; held.Anchor != "" {
				r.displaced[held] = true
			}
			into.Content[at+1] = copied
			r.puts++
		case (fromTarget.Kind == yaml.MappingNode || fromTarget.Kind == yaml.SequenceNode) && at < 0 &&
			declaredSecret(atPath) && r.holdsCredentials(atPath, fromTarget):
			r.add(into, name, value)
		case fromTarget.Kind == yaml.MappingNode && intoTarget != nil && intoTarget.Kind == yaml.MappingNode:
			r.within(into, at+1, func(target *yaml.Node) { r.putBack(target, fromTarget, atPath) })
		case fromTarget.Kind == yaml.SequenceNode && intoTarget != nil && intoTarget.Kind == yaml.SequenceNode:
			r.within(into, at+1, func(target *yaml.Node) { r.putBackSeq(target, fromTarget, atPath) })
		}
	}
	for _, value := range merges {
		r.putBackMerge(into, value, path)
		if r.spent {
			return
		}
	}
}

// putBackMerge restores missing credentials from the mapping or sequence of mappings targeted by a << merge key at path.
func (r *rekeying) putBackMerge(into, value *yaml.Node, path []string) {
	if !r.visit() {
		return
	}
	target := derefNode(value)
	if target == nil {
		return
	}
	switch target.Kind {
	case yaml.MappingNode:
		r.putBack(into, target, path)
	case yaml.SequenceNode:
		for _, item := range target.Content {
			r.putBackMerge(into, item, path)
			if r.spent {
				return
			}
		}
	}
}

// putBackSeq restores missing credential scalars and nested record credentials from the live sequence
// into the restored sequence (which is always a concrete sequence node, never an alias).
func (r *rekeying) putBackSeq(into, from *yaml.Node, path []string) {
	if !r.visit() {
		return
	}
	secret := r.secret
	usedFrom := make([]bool, len(from.Content))
	for k, intoItem := range into.Content {
		if !r.visit() {
			return
		}
		intoTarget := derefNode(intoItem)
		if intoTarget == nil {
			continue
		}
		elemPath := append(slices.Clip(path), strconv.Itoa(k))
		switch intoTarget.Kind {
		case yaml.MappingNode:
			match := -1
			if id := mapIdentity(secret, elemPath, intoTarget); id != "" {
				for idx, fromItem := range from.Content {
					fromPath := append(slices.Clip(path), strconv.Itoa(idx))
					if !usedFrom[idx] && mapIdentity(secret, fromPath, fromItem) == id {
						match = idx
						break
					}
				}
			} else if k < len(from.Content) && !usedFrom[k] {
				if fromTarget := derefNode(from.Content[k]); fromTarget != nil && fromTarget.Kind == yaml.MappingNode &&
					mapIdentity(secret, elemPath, fromTarget) == "" {
					match = k
				}
			}
			if match >= 0 {
				usedFrom[match] = true
				r.within(into, k, func(target *yaml.Node) { r.putBack(target, from.Content[match], elemPath) })
			}
		case yaml.SequenceNode:
			if k < len(from.Content) {
				if fromTarget := derefNode(from.Content[k]); fromTarget != nil && fromTarget.Kind == yaml.SequenceNode {
					usedFrom[k] = true
					r.within(into, k, func(target *yaml.Node) { r.putBackSeq(target, fromTarget, elemPath) })
				}
			}
		}
	}
	for idx, fromItem := range from.Content {
		if !r.visit() {
			return
		}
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
			r.add(into, fromItem)
		}
	}
}
