package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Helpers for updating config.yaml YAML nodes in place while preserving user comments, key order, key spelling, and indentation.

// content returns the top-level document value, or nil if the document is empty or null.
func content(doc *yaml.Node) *yaml.Node {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil
	}
	if node := doc.Content[0]; node.Kind != yaml.ScalarNode || node.ShortTag() != "!!null" {
		return node
	}
	return nil
}

// keysIn traverses every mapping in doc in document order, returning null-byte-joined key paths (with 0-based indices for list items).
// Mappings referenced only via YAML aliases are not traversed again at the alias site.
func orderOf(doc *yaml.Node) map[string][]string {
	out := map[string][]string{}
	var walk func(node *yaml.Node, at []string)
	walk = func(node *yaml.Node, at []string) {
		switch node.Kind {
		case yaml.SequenceNode:
			for i, item := range node.Content {
				walk(item, append(slices.Clip(at), strconv.Itoa(i)))
			}
		case yaml.MappingNode:
			joined := strings.Join(at, "\x00")
			for i := 0; i+1 < len(node.Content); i += 2 {
				if key := node.Content[i]; !merging(key) {
					out[joined] = append(out[joined], key.Value)
					walk(node.Content[i+1], append(slices.Clip(at), key.Value))
				}
			}
		}
	}
	if node := content(doc); node != nil {
		walk(node, nil)
	}
	return out
}

// rootMapping returns the document's top-level mapping, creating one if empty and preserving any comments attached to a null root.
func top(doc *yaml.Node) *yaml.Node {
	if doc.Kind != yaml.DocumentNode {
		*doc = yaml.Node{Kind: yaml.DocumentNode}
	}
	if node := content(doc); node != nil {
		return node
	}
	mapping := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if len(doc.Content) > 0 {
		held := doc.Content[0]
		mapping.HeadComment, mapping.LineComment, mapping.FootComment = held.HeadComment, held.LineComment, held.FootComment
	}
	doc.Content = []*yaml.Node{mapping}
	return mapping
}

// Merging reports whether name is a YAML merge key (<<).
func Merging(name *yaml.Node) bool {
	return name != nil && merging(name)
}

// merging reports whether key is a YAML merge key (<<).
func merging(name *yaml.Node) bool {
	return name.Kind == yaml.ScalarNode && name.ShortTag() == "!!merge"
}

// keyAt returns the index of the key matching part in mapping, or -1 if absent.
func keyAt(mapping *yaml.Node, part string, how match) int {
	var names []string
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if !merging(mapping.Content[i]) {
			names = append(names, mapping.Content[i].Value)
		}
	}
	name, ok := pick(names, part, how)
	if !ok {
		return -1
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if key := mapping.Content[i]; !merging(key) && key.Value == name {
			return i
		}
	}
	return -1
}

// heldNames returns all keys directly in mapping followed by keys inherited via << merges.
func heldNames(mapping *yaml.Node) []string {
	var written, taken []string
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if key := mapping.Content[i]; !merging(key) {
			written = append(written, key.Value)
			continue
		}
		for _, source := range sources(mapping.Content[i+1]) {
			if source.Kind == yaml.MappingNode {
				taken = append(taken, heldNames(source)...)
			}
		}
	}
	return append(written, taken...)
}

// keyIn locates the key matching path starting at index i (joining dotted segments if stored as a single key) and returns its index and segment count.
// Inherited keys from << merges are materialized into mapping first so edits stay local; returns (-1, 1) if not found.
func (p keyPath) keyIn(mapping *yaml.Node, i int) (int, int) {
	held := heldNames(mapping)
	name, n, ok := p.answer(i, func(text string, how match) (string, bool) { return pick(held, text, how) })
	if !ok {
		return -1, 1
	}
	at := keyAt(mapping, name, exact)
	if at < 0 {
		unmerged(mapping)
		at = keyAt(mapping, name, exact)
	}
	return at, n
}

// container reports whether node (dereferencing aliases) is a mapping or sequence.
func container(node *yaml.Node) bool {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node.Kind == yaml.MappingNode || node.Kind == yaml.SequenceNode
}

// cloneNode deep-copies node with anchors stripped while preserving alias references.
func cloneNode(node *yaml.Node) *yaml.Node {
	out := *node
	out.Anchor = ""
	if node.Kind == yaml.AliasNode {
		return &out
	}
	out.Content = make([]*yaml.Node, len(node.Content))
	for i, child := range node.Content {
		out.Content[i] = cloneNode(child)
	}
	return &out
}

// PlainKeys expands any mapping key under node that is an alias to a scalar into a concrete scalar copy,
// preserving comments attached to the alias. Without this, alias nodes would expose their anchor name
// instead of the scalar key value when matching keys or building setting paths.
func PlainKeys(node *yaml.Node) {
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.AliasNode || key.Alias == nil || key.Alias.Kind != yaml.ScalarNode {
				continue
			}
			named := *key.Alias
			named.Anchor = ""
			named.HeadComment, named.LineComment, named.FootComment = key.HeadComment, key.LineComment, key.FootComment
			node.Content[i] = &named
		}
	}
	for _, child := range node.Content {
		PlainKeys(child)
	}
}

// own dereferences an alias at mapping.Content[i] into a cloned copy so edits do not mutate the anchor target.
func own(mapping *yaml.Node, i int) *yaml.Node {
	if value := mapping.Content[i]; value.Kind == yaml.AliasNode {
		mapping.Content[i] = cloneNode(value.Alias)
	}
	return mapping.Content[i]
}

// sources flattens the target of a << merge key (a single mapping, sequence, or alias) into its constituent nodes.
func sources(value *yaml.Node) []*yaml.Node {
	if value.Kind == yaml.AliasNode {
		value = value.Alias
	}
	if value.Kind != yaml.SequenceNode {
		return []*yaml.Node{value}
	}
	var out []*yaml.Node
	for _, item := range value.Content {
		out = append(out, sources(item)...)
	}
	return out
}

// unmerged expands << merge keys into mapping in precedence order (local keys first, then merge sources) so edits stay local.
func unmerged(mapping *yaml.Node) {
	for i := 0; i+1 < len(mapping.Content); {
		if !merging(mapping.Content[i]) {
			i += 2
			continue
		}
		taken := &yaml.Node{Kind: yaml.MappingNode}
		for _, source := range sources(mapping.Content[i+1]) {
			if source.Kind != yaml.MappingNode {
				continue
			}
			source = cloneNode(source)
			unmerged(source)
			for j := 0; j+1 < len(source.Content); j += 2 {
				if name := source.Content[j].Value; keyAt(taken, name, exact) < 0 && keyAt(mapping, name, exact) < 0 {
					taken.Content = append(taken.Content, source.Content[j], source.Content[j+1])
				}
			}
		}
		mapping.Content = slices.Concat(mapping.Content[:i], taken.Content, mapping.Content[i+2:])
		i += len(taken.Content)
	}
}

// settle restores document validity after edits by cloning dangling aliases in place and pruning empty << merges.
func settle(doc *yaml.Node) {
	unalias(doc, true)
}

// unalias resolves aliases with removed anchors (cloning them when copies is true, deleting them otherwise) and prunes invalid << merges.
func unalias(doc *yaml.Node, copies bool) {
	anchored := map[*yaml.Node]bool{}
	var mark func(node *yaml.Node)
	mark = func(node *yaml.Node) {
		if node.Anchor != "" {
			anchored[node] = true
		}
		for _, child := range node.Content {
			mark(child)
		}
	}
	mark(doc)
	gone := func(node *yaml.Node) bool { return node.Kind == yaml.AliasNode && !anchored[node.Alias] }
	var walk func(node *yaml.Node)
	walk = func(node *yaml.Node) {
		switch {
		case copies:
			for i, child := range node.Content {
				if gone(child) {
					node.Content[i] = cloneNode(child.Alias)
				}
			}
		case node.Kind == yaml.MappingNode:
			for i := 0; i+1 < len(node.Content); {
				if gone(node.Content[i]) || gone(node.Content[i+1]) {
					node.Content = slices.Delete(node.Content, i, i+2)
					continue
				}
				i += 2
			}
		default:
			node.Content = slices.DeleteFunc(node.Content, gone)
		}
		for _, child := range node.Content {
			walk(child)
		}
		if node.Kind != yaml.MappingNode {
			return
		}
		for i := 0; i+1 < len(node.Content); {
			if merging(node.Content[i]) && !merges(node.Content[i+1]) {
				node.Content = slices.Delete(node.Content, i, i+2)
				continue
			}
			i += 2
		}
	}
	walk(doc)
}

// UnparsedError reports settings text that cannot be parsed as a YAML mapping, preventing secret stripping
// and leaving the original content intact.
type UnparsedError struct {
	// Err is the YAML parse error or the unexpected root node type found instead of a mapping.
	Err error
}

func (e *UnparsedError) Error() string {
	fault, parsing := e.fault()
	if parsing {
		fault += ": " + details(e.Err)
	}
	return "The settings text " + fault + ". Fix it under Settings files in /settings and try again."
}

func (e *UnparsedError) Unwrap() error { return e.Err }

// fault describes what is wrong with the settings text and reports whether the YAML parser itself failed.
func (e *UnparsedError) fault() (string, bool) {
	if shape, ok := errors.AsType[*shapeError](e.Err); ok {
		return "contains " + shape.kind + " instead of named settings", false
	}
	if errors.Is(e.Err, errDocuments) {
		return "contains more than one YAML document", false
	}
	if where := location(e.Err); where != "" {
		return "is not valid YAML at " + where, true
	}
	return "is not valid YAML", true
}

// Refusal formats a user-facing refusal message for an invalid settings file: file identifies the file
// ("config.yaml in profile work"), refused states the blocked operation ("it cannot be exported without its keys"),
// and again states the action to retry after fixing ("export again").
func (e *UnparsedError) Refusal(file, refused, again string) string {
	fault, _ := e.fault()
	return fmt.Sprintf("%s %s, so %s. Fix it under Settings files in /settings and %s.", file, fault, refused, again)
}

// errDocuments is returned when settings text contains trailing content after an empty first YAML document.
var errDocuments = errors.New("the file contains more than one YAML document")

// trails reports whether data contains another YAML document or unparseable trailing content after the first document.
func trails(data []byte) bool {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var first, second yaml.Node
	if decoder.Decode(&first) != nil {
		return false
	}
	return !errors.Is(decoder.Decode(&second), io.EOF)
}

// Without removes nodes from the top-level settings mapping via take and prunes dangling aliases while preserving comments,
// key formatting, and indentation. PlainKeys expands alias mapping keys beforehand so take always sees concrete key names.
// Empty, comment-only, or null documents are returned unchanged. Invalid YAML or non-mapping roots return *UnparsedError
// rather than returning raw content that could still contain secrets.
func Without(data []byte, take func(settings *yaml.Node)) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, &UnparsedError{Err: err}
	}
	settings := content(&doc)
	if settings == nil {
		// Only the first document is read and written back, so text after an empty first document would come back unread.
		if trails(data) {
			return nil, &UnparsedError{Err: errDocuments}
		}
		return data, nil
	}
	if settings.Kind != yaml.MappingNode {
		var root any
		if settings.Decode(&root) != nil {
			root = nil
		}
		return nil, &UnparsedError{Err: &shapeError{kindOf(root)}}
	}
	PlainKeys(settings)
	take(settings)
	unalias(&doc, false)
	return render(&doc, data, false)
}

// merges reports whether value (or at least one element of a sequence) dereferences to a mapping node, pruning non-mapping elements.
func merges(value *yaml.Node) bool {
	mapping := func(node *yaml.Node) bool {
		if node.Kind == yaml.AliasNode {
			node = node.Alias
		}
		return node.Kind == yaml.MappingNode
	}
	if value.Kind != yaml.SequenceNode {
		return mapping(value)
	}
	value.Content = slices.DeleteFunc(value.Content, func(item *yaml.Node) bool { return !mapping(item) })
	return len(value.Content) > 0
}

// plainMerges clears inferred tags on unquoted << merge keys so the YAML encoder omits explicit !!merge tags.
func plainMerges(node *yaml.Node) {
	for i, child := range node.Content {
		if node.Kind == yaml.MappingNode && i%2 == 0 && merging(child) && child.Style&yaml.TaggedStyle == 0 {
			child.Tag = ""
		}
		plainMerges(child)
	}
}

// name constructs a scalar string key node.
func name(text string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: text}
}

// opened switches an empty flow-style collection (such as {}) to block style before elements are inserted.
func opened(node *yaml.Node) {
	if len(node.Content) == 0 {
		node.Style &^= yaml.FlowStyle
	}
}

// exactNode returns the value node at path when every hop already exists with exact key spelling and no alias indirection.
func exactNode(mapping *yaml.Node, path keyPath) *yaml.Node {
	node := mapping
	for i, part := range path.parts {
		if node == nil || node.Kind == yaml.AliasNode {
			return nil
		}
		switch node.Kind {
		case yaml.SequenceNode:
			at, err := path.item(len(node.Content), i)
			if err != nil {
				return nil
			}
			node = node.Content[at]
		case yaml.MappingNode:
			at, n := path.keyIn(node, i)
			if at < 0 || n != 1 || node.Content[at].Value != part {
				return nil
			}
			node = node.Content[at+1]
		default:
			return nil
		}
	}
	if node == nil || node.Kind == yaml.AliasNode {
		return nil
	}
	return node
}

// plainNode reports whether node and its descendants are free of aliases and YAML merge keys.
func plainNode(node *yaml.Node) bool {
	if node == nil || node.Kind == yaml.AliasNode {
		return false
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if merging(node.Content[i]) || !plainNode(node.Content[i+1]) {
				return false
			}
		}
		return true
	}
	for _, child := range node.Content {
		if !plainNode(child) {
			return false
		}
	}
	return true
}

// put sets path to value inside mapping using assign.
// It reuses dotted keys, indexes sequences, and replaces non-containers along the path.
// Fails if indexing a scalar or if a new nested mapping would be shadowed by an existing dotted key (*PhantomError).
func put(mapping *yaml.Node, path keyPath, value *yaml.Node, place *declared) error {
	node := mapping
	for i := 0; i < len(path.parts); i++ {
		var next *yaml.Node
		if node.Kind == yaml.SequenceNode {
			at, err := path.item(len(node.Content), i)
			if err != nil {
				return err
			}
			if i < len(path.parts)-1 && !container(node.Content[at]) {
				return fmt.Errorf("%s is a single value, so %s cannot be written under it.", joinKey(path.parts[:i+1]), path.String())
			}
			next = own(node, at)
		} else {
			at, n := path.keyIn(node, i)
			if n > 1 {
				path = path.merged(i, n)
			}
			switch part := path.parts[i]; {
			case at < 0:
				if i < len(path.parts)-1 && path.joinable(i) {
					if held := shadowed(heldNames(node), part, path.match[i]); held != "" {
						return &PhantomError{Key: path.String(), Part: part, Held: held}
					}
				}
				opened(node)
				node.Content = append(node.Content, name(part), &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"})
				at = len(node.Content) - 2
			case path.match[i] == spelled:
				node.Content[at].Value = part
			}
			next = own(node, at+1)
		}
		if i == len(path.parts)-1 {
			assign(next, value, place)
			return nil
		}
		if next.Kind != yaml.MappingNode && next.Kind != yaml.SequenceNode {
			*next = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map", Anchor: next.Anchor, HeadComment: next.HeadComment,
				LineComment: next.LineComment, FootComment: next.FootComment}
		}
		node = next
	}
	return nil
}

// remove deletes the key or sequence item at path and prunes empty ancestor mappings unless marked stays or annotated with comments or anchors.
// Empty sequences are preserved. Returns true if anything was removed.
func remove(mapping *yaml.Node, path keyPath) bool {
	// Each hop records the traversed container, its path segment index (-1 at root), and the child key or item index.
	type hop struct {
		node   *yaml.Node
		by, at int
	}
	var hops []hop
	node, by := mapping, -1
	for i := 0; i < len(path.parts); i++ {
		var at, value int
		switch node.Kind {
		case yaml.SequenceNode:
			item, ok := numbered(path.parts[i])
			if !ok || item >= len(node.Content) {
				return false
			}
			at, value = item, item
		case yaml.MappingNode:
			var n int
			if at, n = path.keyIn(node, i); at < 0 {
				return false
			}
			if n > 1 {
				path = path.merged(i, n)
			}
			value = at + 1
		default:
			return false
		}
		hops = append(hops, hop{node: node, by: by, at: at})
		if i == len(path.parts)-1 {
			break
		}
		if !container(node.Content[value]) {
			return false
		}
		node, by = own(node, value), i
	}
	if len(hops) == 0 {
		return false
	}
	last := hops[len(hops)-1]
	cut(last.node, last.at)
	for k := len(hops) - 1; k > 0; k-- {
		emptied, above := hops[k], hops[k-1]
		if emptied.node.Kind != yaml.MappingNode || len(emptied.node.Content) > 0 || path.marked(emptied.by)&stays != 0 ||
			noted(above.node, above.at, emptied.node) {
			break
		}
		cut(above.node, above.at)
	}
	return true
}

// cut removes a key/value pair from a mapping or an element from a sequence at index at.
func cut(node *yaml.Node, at int) {
	if node.Kind == yaml.MappingNode {
		node.Content = slices.Delete(node.Content, at, at+2)
		return
	}
	node.Content = slices.Delete(node.Content, at, at+1)
}

// noted reports whether value or its key node has an anchor or any YAML comments, so empty mappings with user annotations are preserved.
func noted(above *yaml.Node, at int, value *yaml.Node) bool {
	commented := func(node *yaml.Node) bool {
		return node.HeadComment != "" || node.LineComment != "" || node.FootComment != ""
	}
	if value.Anchor != "" || commented(value) {
		return true
	}
	return above.Kind == yaml.MappingNode && commented(above.Content[at])
}

// phantom checks whether writing path into a flat key/value tree would create a nested mapping shadowed by an existing dotted key.
func phantom(tree map[string]any, path keyPath) error {
	r := walked(tree, path)
	if r.found {
		return nil
	}
	at := len(r.names)
	m, mapping := r.node.(map[string]any)
	if !mapping || at >= len(r.path.parts)-1 || !r.path.joinable(at) {
		return nil
	}
	if held := shadowed(slices.Sorted(maps.Keys(m)), r.path.parts[at], r.path.match[at]); held != "" {
		return &PhantomError{Key: r.path.String(), Part: r.path.parts[at], Held: held}
	}
	return nil
}

// listEdit captures the enclosing list key and document for editing a list element in key-only stores (such as Remote Config).
type inList struct {
	// List key in the settings tree.
	key keyPath
	// Synthetic mapping document wrapping the list so put, remove, and rename preserve validation and full-key error context.
	doc, list *yaml.Node
	// Key path within doc.
	path keyPath
}

// listOf locates the first sequence along path in tree for editing as a full-list replacement; returns false if none is traversed.
func throughList(tree map[string]any, path keyPath) (inList, bool, error) {
	var node any = tree
	for i := 0; i < len(path.parts); i++ {
		if m, ok := node.(map[string]any); ok {
			name, n, found := path.answer(i, func(text string, how match) (string, bool) { return pickIn(m, text, how) })
			if !found {
				return inList{}, false, nil
			}
			if n > 1 {
				path = path.merged(i, n)
			}
			node = m[name]
			continue
		}
		items, list := itemsOf(node)
		if !list {
			return inList{}, false, nil
		}
		held := resolve(tree, path)
		in := inList{key: keyPath{parts: slices.Clone(held.parts[:i]), match: slices.Clone(held.match[:i])}, list: &yaml.Node{},
			doc: &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}}
		if err := in.list.Encode(items); err != nil {
			return inList{}, false, err
		}
		at := in.doc
		for k, part := range in.key.parts {
			in.path.add(part, exact)
			child := in.list
			if k < len(in.key.parts)-1 {
				child = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			}
			at.Content = append(at.Content, name(part), child)
			at = child
		}
		for k := i; k < len(path.parts); k++ {
			in.path.push(path.parts[k], path.match[k], path.marked(k))
		}
		return in, true, nil
	}
	return inList{}, false, nil
}

// listWith applies a set, remove, or rename inside the wrapped list and returns the updated list and whether anything changed.
func (l inList) changed(value any, to string) (any, bool, error) {
	switch {
	case to != "":
		renamed, err := rename(l.doc, l.path, to, false)
		if err != nil || !renamed {
			return nil, false, err
		}
	case value == nil:
		if !remove(l.doc, l.path) {
			return nil, false, nil
		}
	default:
		var fresh yaml.Node
		if err := fresh.Encode(value); err != nil {
			return nil, false, err
		}
		if err := put(l.doc, l.path, &fresh, nil); err != nil {
			return nil, false, err
		}
	}
	var out any
	if err := l.list.Decode(&out); err != nil {
		return nil, false, err
	}
	return plain(out), true, nil
}

// rename renames a mapping key in place, preserving position, comments, anchors, and existing values.
// Returns false for list items or missing keys, and *takenError if the target key already exists.
func rename(mapping *yaml.Node, path keyPath, to string, caseless bool) (bool, error) {
	for i := 0; i < len(path.parts); i++ {
		if mapping.Kind == yaml.SequenceNode {
			item, ok := numbered(path.parts[i])
			if i == len(path.parts)-1 || !ok || item >= len(mapping.Content) || !container(mapping.Content[item]) {
				return false, nil
			}
			mapping = own(mapping, item)
			continue
		}
		if mapping.Kind != yaml.MappingNode {
			return false, nil
		}
		at, n := path.keyIn(mapping, i)
		if at < 0 {
			return false, nil
		}
		if n > 1 {
			path = path.merged(i, n)
		}
		if i < len(path.parts)-1 {
			if !container(mapping.Content[at+1]) {
				return false, nil
			}
			mapping = own(mapping, at+1)
			continue
		}
		key := mapping.Content[at]
		if key.Value == to {
			return true, nil
		}
		// Ensure the target name does not collide with any own or << merged key.
		unmerged(mapping)
		at = slices.Index(mapping.Content, key)
		for j := 0; j+1 < len(mapping.Content); j += 2 {
			other := mapping.Content[j]
			if j != at && !merging(other) && (other.Value == to || caseless && strings.EqualFold(other.Value, to)) {
				return false, &takenError{name: to}
			}
		}
		key.Value = to
		// Force string tag so numeric or boolean-looking keys round-trip as strings.
		if key.Tag == "" || key.ShortTag() != "!!str" {
			key.Tag = "!!str"
		}
		return true, nil
	}
	return false, nil
}

// takenError indicates a rename target key already exists in the mapping.
type takenError struct{ name string }

func (e *takenError) Error() string {
	return "An entry named " + e.name + " already exists there, so nothing was renamed."
}

// assign updates node to match value while preserving user comments, anchors, key order, and list item positions.
func assign(node, fresh *yaml.Node, place *declared) {
	switch {
	case node.Kind == yaml.MappingNode && fresh.Kind == yaml.MappingNode:
		unmerged(node)
		opened(node)
		keepMapping(node, fresh, place)
	case node.Kind == yaml.SequenceNode && fresh.Kind == yaml.SequenceNode:
		opened(node)
		node.Content = items(node.Content, fresh.Content, place.record())
	case node.Kind == yaml.ScalarNode && fresh.Kind == yaml.ScalarNode && node.Value == fresh.Value && node.ShortTag() == fresh.ShortTag():
	default:
		anchor, head, line, foot := node.Anchor, node.HeadComment, node.LineComment, node.FootComment
		*node = *fresh
		node.Anchor, node.HeadComment, node.LineComment, node.FootComment = anchor, head, line, foot
	}
}

// assignSeq updates a sequence node to match next using LCS matching on identical items and in-place positional pairing for modified gaps.
// New trailing items are appended, unmatched items are dropped, and alias elements are replaced in place.
func items(held, fresh []*yaml.Node, record *declared) []*yaml.Node {
	value := func(node *yaml.Node) (any, bool) {
		if node.Kind == yaml.AliasNode {
			return nil, false
		}
		var out any
		if node.Decode(&out) != nil {
			return nil, false
		}
		return plain(out), true
	}
	old := make([]any, len(held))
	usable := make([]bool, len(held))
	for i, node := range held {
		old[i], usable[i] = value(node)
	}
	next := make([]any, len(fresh))
	for j, node := range fresh {
		next[j], _ = value(node)
	}
	same := func(i, j int) bool {
		if !usable[i] {
			return false
		}
		if held[i].Kind == yaml.ScalarNode && fresh[j].Kind == yaml.ScalarNode {
			return held[i].Value == fresh[j].Value && held[i].ShortTag() == fresh[j].ShortTag()
		}
		return equal(old[i], next[j])
	}
	// Compute longest-common-subsequence suffix lengths across equal elements.
	runs := make([][]int, len(held)+1)
	for i := range runs {
		runs[i] = make([]int, len(fresh)+1)
	}
	for i := len(held) - 1; i >= 0; i-- {
		for j := len(fresh) - 1; j >= 0; j-- {
			if same(i, j) {
				runs[i][j] = runs[i+1][j+1] + 1
			} else {
				runs[i][j] = max(runs[i+1][j], runs[i][j+1])
			}
		}
	}
	out := make([]*yaml.Node, 0, len(fresh))
	// Pair leftover items 1:1 in order before each matched anchor, inserting additions and dropping excess elements.
	gap := func(olds []*yaml.Node, news []*yaml.Node) {
		for k, item := range news {
			switch {
			case k >= len(olds), olds[k].Kind == yaml.AliasNode:
				out = append(out, item)
			default:
				assign(olds[k], item, record)
				out = append(out, olds[k])
			}
		}
	}
	i, j, fromOld, fromNew := 0, 0, 0, 0
	for i < len(held) && j < len(fresh) {
		switch {
		case same(i, j) && runs[i][j] == runs[i+1][j+1]+1:
			gap(held[fromOld:i], fresh[fromNew:j])
			assign(held[i], fresh[j], record)
			out = append(out, held[i])
			i, j = i+1, j+1
			fromOld, fromNew = i, j
		case runs[i+1][j] >= runs[i][j+1]:
			i++
		default:
			j++
		}
	}
	gap(held[fromOld:], fresh[fromNew:])
	return out
}

// assignMap updates a mapping node in place, preserving existing key positions and comments while appending new keys.
func keepMapping(node, fresh *yaml.Node, place *declared) {
	caseless := place.caseless()
	used := make([]bool, len(fresh.Content)/2)
	at := func(text string) int {
		var names []string
		for j := 0; j+1 < len(fresh.Content); j += 2 {
			if !used[j/2] {
				names = append(names, fresh.Content[j].Value)
			}
		}
		how := exact
		if caseless {
			how = spelled
		}
		found, ok := pick(names, text, how)
		if !ok {
			return -1
		}
		for j := 0; j+1 < len(fresh.Content); j += 2 {
			if !used[j/2] && fresh.Content[j].Value == found {
				return j
			}
		}
		return -1
	}
	var kept []*yaml.Node
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		j := at(key.Value)
		if j < 0 {
			continue
		}
		used[j/2] = true
		key.Value = fresh.Content[j].Value
		value := own(node, i+1)
		assign(value, fresh.Content[j+1], place.step(key.Value))
		kept = append(kept, key, value)
	}
	for j := 0; j+1 < len(fresh.Content); j += 2 {
		if !used[j/2] {
			kept = append(kept, fresh.Content[j], fresh.Content[j+1])
		}
	}
	node.Content = kept
}

// spell recursively normalizes declared key spellings to canonical form and merges duplicates, leaving table entry and group keys as written.
// Reports whether any key changed.
func (d *declared) respell(node *yaml.Node) bool {
	if d == nil {
		return false
	}
	changed := false
	switch {
	case node.Kind == yaml.SequenceNode:
		if record := d.record(); record != nil {
			for _, item := range node.Content {
				changed = record.respell(item) || changed
			}
		}
		return changed
	case node.Kind != yaml.MappingNode:
		return false
	case d.setting != nil:
		if d.setting.Kind() == Table {
			for i := 0; i+1 < len(node.Content); i += 2 {
				if !merging(node.Content[i]) {
					changed = d.entry(node.Content[i].Value).respell(node.Content[i+1]) || changed
				}
			}
		}
		return changed
	}
	written := make([]string, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i]
		written[i/2] = key.Value
		if merging(key) {
			continue
		}
		spelling, next := d.child(key.Value)
		if spelling != key.Value {
			key.Value, changed = spelling, true
		}
		changed = next.respell(node.Content[i+1]) || changed
	}
	return dedupe(node, written) || changed
}

// dedup merges duplicate keys matching canon in mapping into the canonical entry (or the first occurrence) and reports whether any merged.
func dedupe(node *yaml.Node, written []string) bool {
	changed := false
	for i := 0; i+1 < len(node.Content); i += 2 {
		for j := i + 2; j+1 < len(node.Content); {
			a, b := node.Content[i], node.Content[j]
			if merging(a) || merging(b) || a.Value != b.Value {
				j += 2
				continue
			}
			wa, wb := written[i/2], written[j/2]
			if wa != a.Value && (wb == b.Value || wb < wa) {
				node.Content[i+1], node.Content[j+1] = node.Content[j+1], node.Content[i+1]
				written[i/2] = wb
			}
			mergeNodes(node.Content[i+1], node.Content[j+1])
			node.Content = slices.Delete(node.Content, j, j+2)
			written = slices.Delete(written, j/2, j/2+1)
			changed = true
		}
	}
	return changed
}

// combineMap recursively merges missing keys from loser into winner.
func mergeNodes(winner, other *yaml.Node) {
	if winner.Kind != yaml.MappingNode || other.Kind != yaml.MappingNode {
		return
	}
	for j := 0; j+1 < len(other.Content); j += 2 {
		if merging(other.Content[j]) {
			continue
		}
		if at := keyAt(winner, other.Content[j].Value, exact); at >= 0 {
			mergeNodes(winner.Content[at+1], other.Content[j+1])
		} else {
			winner.Content = append(winner.Content, other.Content[j], other.Content[j+1])
		}
	}
}

// commentOnly reports whether text contains only comments and blank lines.
func commentsOnly(text []byte) bool {
	found := false
	for line := range strings.SplitSeq(string(text), "\n") {
		switch trimmed := strings.TrimSpace(line); {
		case trimmed == "":
		case strings.HasPrefix(trimmed, "#"):
			found = true
		default:
			return false
		}
	}
	return found
}

// indentOf detects the minimum leading-space indentation across non-empty, non-comment lines (defaulting to 2).
func indentOf(text []byte) int {
	least := 0
	for line := range strings.SplitSeq(string(text), "\n") {
		trimmed := strings.TrimLeft(line, " ")
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || trimmed == line {
			continue
		}
		if n := len(line) - len(trimmed); least == 0 || n < least {
			least = n
		}
	}
	return min(max(least, 2), 8)
}

// render serializes doc with detected indentation, preserving pure-comment files verbatim.
func render(doc *yaml.Node, before []byte, empty bool) ([]byte, error) {
	plainMerges(doc)
	var b bytes.Buffer
	if empty && commentsOnly(before) {
		b.Write(bytes.TrimRight(before, "\n"))
		b.WriteString("\n\n")
		doc.HeadComment, doc.FootComment = "", ""
	}
	encoder := yaml.NewEncoder(&b)
	encoder.SetIndent(indentOf(before))
	if err := encoder.Encode(doc); err != nil {
		return nil, err
	}
	if err := encoder.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
