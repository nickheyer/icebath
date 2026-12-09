package config

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// A config.yaml as YAML nodes, changed in place so that what a user wrote around a change stays: the comments, the order of the names, the
// spelling of the names a user gave and the indentation

// Value at the top of the document, nil when it holds nothing
func content(doc *yaml.Node) *yaml.Node {
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil
	}
	if node := doc.Content[0]; node.Kind != yaml.ScalarNode || node.ShortTag() != "!!null" {
		return node
	}
	return nil
}

// Names of every mapping of the document in the order it writes them, by the names on the way to it joined with a zero byte, an item of a
// list on the way by its number. A mapping an alias stands for is not walked again where the alias is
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

// Mapping at the top of the document, made when the document holds none, taking the comments of the null it held in its place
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

// Whether the name is the << that takes the names of other mappings into this one
func merging(name *yaml.Node) bool {
	return name.Kind == yaml.ScalarNode && name.ShortTag() == "!!merge"
}

// Place in the mapping of the name the part answers to, -1 when none does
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

// Names of the mapping, its own in order and then those it takes from others through <<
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

// Place in the mapping of the name that the parts of the path from i on answer to, and how many parts it takes: a run of parts the
// mapping holds as one name with dots, otherwise the part alone. A name the mapping takes through << is written into it first, so that a
// change of it stays here. -1 when none answers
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

// Whether a node is a mapping or a list that a path can go on into, an alias read as what it stands for
func container(node *yaml.Node) bool {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	return node.Kind == yaml.MappingNode || node.Kind == yaml.SequenceNode
}

// Copy of a node and everything in it, without the anchors that name them, an alias in it still standing for what it stands for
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

// Value at i in the mapping that a change can be made in: an alias is replaced by a copy of what it stands for, so that the change stays here
func own(mapping *yaml.Node, i int) *yaml.Node {
	if value := mapping.Content[i]; value.Kind == yaml.AliasNode {
		mapping.Content[i] = cloneNode(value.Alias)
	}
	return mapping.Content[i]
}

// Mappings a << takes names from: one mapping, or a list of them, each perhaps an alias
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

// Writes the names the mapping takes from others through << into it, those of its own and of the first source winning as they do when the
// file is read, so that a change of one of them stays in this mapping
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

// Makes the document one that reads again after a change took away what an alias stood for: an alias whose anchor the document no longer
// holds becomes a copy of what it stood for, and a << loses the sources that are mappings no more, and goes with the last of them
func settle(doc *yaml.Node) {
	unalias(doc, true)
}

// Deals with every alias whose anchor the document no longer holds: with copies it becomes a copy of what it stood for, without it goes
// too, with the name it was the value of, as an alias of something taken out on purpose must. A << loses the sources that are gone or are
// mappings no more, and goes with the last of them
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

// Text of a config file once things are taken out of the mapping of its settings, everything else as the user wrote it: the comments, the
// order and spelling of the names and the indentation. An alias of something taken out goes with it, so nothing taken out comes back
// under another name. The text as it is when it holds no mapping of settings or does not parse
func Without(data []byte, take func(settings *yaml.Node)) ([]byte, error) {
	var doc yaml.Node
	if yaml.Unmarshal(data, &doc) != nil {
		return data, nil
	}
	settings := content(&doc)
	if settings == nil || settings.Kind != yaml.MappingNode {
		return data, nil
	}
	take(settings)
	unalias(&doc, false)
	return render(&doc, data, false)
}

// Whether a << still takes names from a mapping, the sources of a list of them that are mappings no more dropped from it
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

// Writes every << the text wrote plainly as plainly again, since the encoder spells out the tag that reading gave it
func plainMerges(node *yaml.Node) {
	for i, child := range node.Content {
		if node.Kind == yaml.MappingNode && i%2 == 0 && merging(child) && child.Style&yaml.TaggedStyle == 0 {
			child.Tag = ""
		}
		plainMerges(child)
	}
}

// Name of a mapping as a new node
func name(text string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: text}
}

// Makes an empty mapping or list written inline, such as {}, written in lines once it holds something
func opened(node *yaml.Node) {
	if len(node.Content) == 0 {
		node.Style &^= yaml.FlowStyle
	}
}

// Puts the value under the path into what is there, as assign keeps it. On the way, a run of parts the document holds as one name with
// dots is that name, a list is kept and a part of it is the number of one of its items from 0, and a value that is neither a mapping nor a
// list is replaced by a mapping, as is a name not there yet. Refused, with nothing changed, for a part that goes into a list without the
// number of an item it holds, or into an item that holds one value, and with a *PhantomError for a new mapping that would sit beside a
// name that holds it with a dot, which no read of the key would find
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
				return fmt.Errorf("%s holds a single value, so %s can't be written into it.", joinKey(path.parts[:i+1]), path.String())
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

// Removes what the path names, followed as put follows it: a name of a mapping with its value, or an item of a list. Each mapping the
// removal empties goes too, up to the first that keeps a name, that the user wrote a comment or an anchor on, or that reads otherwise
// than nothing there does (an entry of a table, a table whose default holds entries), so no section is left holding nothing, no note is
// lost and nothing else changes what it reads as; a list stays, empty or not. Whether there was anything to remove
func remove(mapping *yaml.Node, path keyPath) bool {
	// Each node the path went through, the part of the path that named it (-1 for the top), and the place in it the path went on from: the
	// place of a name in a mapping, of an item in a list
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

// Takes out what is at the place in the node: a name of a mapping with its value, an item of a list
func cut(node *yaml.Node, at int) {
	if node.Kind == yaml.MappingNode {
		node.Content = slices.Delete(node.Content, at, at+2)
		return
	}
	node.Content = slices.Delete(node.Content, at, at+1)
}

// Whether the user wrote something on a value of their own besides what it holds, so that it stays when it holds nothing: an anchor,
// which aliases stand for, or a comment before, beside or after it, or on its name in the mapping above it
func noted(above *yaml.Node, at int, value *yaml.Node) bool {
	commented := func(node *yaml.Node) bool {
		return node.HeadComment != "" || node.LineComment != "" || node.FootComment != ""
	}
	if value.Anchor != "" || commented(value) {
		return true
	}
	return above.Kind == yaml.MappingNode && commented(above.Content[at])
}

// Refusal of a write of a value under the path into a tree of settings that would make a mapping beside a name the tree holds with a dot,
// as put refuses one in a config.yaml: for a store of names alone, such as Remote Config, which makes the mappings on the way itself. nil
// when the write makes no such mapping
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

// A list a path goes into before its last part, in a document of its own: how a store of names alone, such as Remote Config, which writes
// no item of a list on its own, takes a write inside an item of one, as a write of the whole list under the list's key
type inList struct {
	// Key of the list as the tree holds it
	key keyPath
	// Document of the mappings on the way to the list as the tree holds them, the list at their end, so that put, remove and rename change
	// it as they change a config.yaml and say a refusal with the whole key
	doc, list *yaml.Node
	// Path in that document
	path keyPath
}

// The list the path goes into before its last part, the first the tree holds on its way. false when the path goes into none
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

// The whole list with one change made in it where the path goes, as a config.yaml has it made: the value put there, nil taking out what the
// path names, or with to the name at the end of the path given that name. Whether anything changed: not for a removal or a rename of
// what the list does not hold. Refused as put and rename refuse the change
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

// Gives the name at the end of the path another name in place, the mappings and lists on the way followed as remove follows them: the
// entry keeps its place among the names beside it, the comments on its name and inside it, its anchor and everything it holds as written,
// references to variables among them. Where the place takes names in any case, to may spell the same name otherwise. Whether there was a
// name to rename, none for an item of a list; an error when the mapping holds another name that to answers to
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
		// Every name of the mapping, those it takes through << among them, is one the new name must not answer to
		unmerged(mapping)
		at = slices.Index(mapping.Content, key)
		for j := 0; j+1 < len(mapping.Content); j += 2 {
			other := mapping.Content[j]
			if j != at && !merging(other) && (other.Value == to || caseless && strings.EqualFold(other.Value, to)) {
				return false, &takenError{name: to}
			}
		}
		key.Value = to
		// The new name is text, whatever it looks like, so it reads back as the name it is
		if key.Tag == "" || key.ShortTag() != "!!str" {
			key.Tag = "!!str"
		}
		return true, nil
	}
	return false, nil
}

// A rename refused because the place holds an entry of the new name already
type takenError struct{ name string }

func (e *takenError) Error() string {
	return "There is something named " + e.name + " there already, so nothing was renamed."
}

// Makes the node hold what the new one holds, keeping what a user wrote around it: its comments and its anchor, so an alias of it goes on
// standing for it. In a mapping the order of the names that stay, their comments, and their spelling except where the place takes names in
// any case and the new one spells one another way. In a list the comments of each item that stays, as items pairs them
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

// Items of a list made those of the new one, each item that stays keeping its node, so its comments go with it wherever it now stands: the
// items the two lists hold alike in the same order are paired, the longest run of them. Between two paired items, those of each list left
// over are paired one to one in order, an item changed where it stands keeping its comments. What the new list holds beyond them is new,
// and what the old one holds beyond them goes. An alias in the list is no item of its own and is replaced by the new item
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
	// Lengths of the longest runs of items held alike from each place on in both lists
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
	// Pairs the items of each list left over before a paired item, one to one in order, the new beyond them kept and the old beyond them dropped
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

// Names of the mapping made those of the new one, each name that stays in its place with its comments and its value kept as assign keeps
// it, the new ones after them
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

// Spells the names icebath declares in the node as declared, all the way down, merging two that then share a spelling: the one spelled so
// already wins, otherwise the first in order. Names of entries and names inside groups of values stay as written. Whether it changed
// anything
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

// Merges the names of the mapping that share a spelling into the place of the first: the one that was written so wins, otherwise the one
// written first in order. Whether it merged any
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

// Adds to the winner the names only the other holds, mappings merged all the way down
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

// Whether text holds comments and nothing else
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

// Spaces a file indents with: the fewest that a line of a setting starts with, two for a file that indents nothing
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

// Text of the document indented as the text it was read from, after the comments that text held when it held nothing else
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
