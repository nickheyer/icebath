package web

import (
	"errors"
	"strings"

	"golang.org/x/net/html"
)

// test is a predicate matching an HTML node.
type test = func(n *html.Node) bool

// parse parses HTML text and returns an error if the document has no visible content.
func parse(text string) (*html.Node, error) {
	doc, err := html.Parse(strings.NewReader(text))
	if err != nil {
		return nil, err
	}
	for n := range doc.Descendants() {
		switch n.Type {
		case html.TextNode:
			if strings.Trim(n.Data, " \t\n\f\r") != "" {
				return doc, nil
			}
		case html.ElementNode:
			// html.Parse synthesizes html, head, and body elements even for empty input.
			if len(n.Attr) > 0 || n.Data != "html" && n.Data != "head" && n.Data != "body" {
				return doc, nil
			}
		}
	}
	return nil, errors.New("empty page")
}

// elements returns descendant element nodes under n that match keep in document order.
func elements(n *html.Node, keep test) []*html.Node {
	var out []*html.Node
	for d := range n.Descendants() {
		if d.Type == html.ElementNode && keep(d) {
			out = append(out, d)
		}
	}
	return out
}

// texts concatenates descendant text nodes matching keep with collapsed whitespace.
func texts(n *html.Node, keep test) string {
	var b strings.Builder
	for d := range n.Descendants() {
		if d.Type == html.TextNode && keep(d) {
			b.WriteString(d.Data)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// values concatenates attribute name values across matching elements with collapsed whitespace.
func values(n *html.Node, name string, keep test) string {
	var b strings.Builder
	for _, element := range elements(n, keep) {
		if value, ok := attr(element, name); ok {
			b.WriteString(value)
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

func attr(n *html.Node, name string) (string, bool) {
	for _, a := range n.Attr {
		if a.Namespace == "" && a.Key == name {
			return a.Val, true
		}
	}
	return "", false
}

// el matches element nodes with the given tag name.
func el(tag string) test {
	return func(n *html.Node) bool { return n.Type == html.ElementNode && n.Data == tag }
}

func and(tests ...test) test {
	return func(n *html.Node) bool {
		for _, t := range tests {
			if !t(n) {
				return false
			}
		}
		return true
	}
}

// classed matches elements with a class attribute containing any of parts.
func classed(parts ...string) test {
	return func(n *html.Node) bool {
		class, _ := attr(n, "class")
		for _, part := range parts {
			if strings.Contains(class, part) {
				return true
			}
		}
		return false
	}
}

// valued matches elements with attribute name equal to value.
func valued(name, value string) test {
	return func(n *html.Node) bool {
		v, ok := attr(n, name)
		return ok && v == value
	}
}

// childOf matches direct children of top.
func childOf(top *html.Node) test {
	return func(n *html.Node) bool { return n.Parent == top }
}

// parent matches nodes with a non-nil parent satisfying t.
func parent(t test) test {
	return func(n *html.Node) bool { return n.Parent != nil && t(n.Parent) }
}

// holding matches nodes that have at least one direct child satisfying t.
func holding(t test) test {
	return func(n *html.Node) bool {
		for c := range n.ChildNodes() {
			if t(c) {
				return true
			}
		}
		return false
	}
}

// within matches nodes that have an ancestor below top satisfying t.
func within(top *html.Node, t test) test {
	return func(n *html.Node) bool {
		for p := n.Parent; p != nil && p != top; p = p.Parent {
			if t(p) {
				return true
			}
		}
		return false
	}
}

// child matches nodes where the k-th (1-indexed) child element with tag satisfies t.
func child(tag string, k int, t test) test {
	return func(n *html.Node) bool {
		i := 0
		for c := range n.ChildNodes() {
			if c.Type == html.ElementNode && c.Data == tag {
				if i++; i == k {
					return t(c)
				}
			}
		}
		return false
	}
}

// at matches the k-th (1-indexed) sibling element with the same tag under its parent.
func at(k int) test {
	return func(n *html.Node) bool {
		i, _ := place(n)
		return i == k
	}
}

// last matches the last sibling element with the same tag under its parent.
func last(n *html.Node) bool {
	i, count := place(n)
	return i == count
}

// place returns the 1-based index and total count of sibling elements with n's tag.
func place(n *html.Node) (int, int) {
	i, count := 0, 0
	for c := range n.Parent.ChildNodes() {
		if c.Type == html.ElementNode && c.Data == n.Data {
			count++
			if c == n {
				i = count
			}
		}
	}
	return i, count
}
