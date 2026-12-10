package tools

import "container/list"

// Maximum open documents tracked per client before evicting the least recently used.
const maxDocuments = 64

// document tracks synced content and cached push/pull diagnostics for an open file.
type document struct {
	version int
	text    string
	push    []diagnostic
	pull    []diagnostic
	// Document versions associated with the stored push and pull diagnostics.
	pushed, pulled int
	// True once a seeding server has sent its initial diagnostics push.
	seeded bool
}

func newDocument(version int, text string) *document {
	return &document{version: version, text: text, pushed: -1, pulled: -1}
}

func (d *document) freshPush(version int) bool { return d.pushed >= version }
func (d *document) freshPull(version int) bool { return d.pulled >= version }
func (d *document) fresh(version int) bool     { return d.freshPush(version) || d.freshPull(version) }

// documents is an LRU cache of open documents keyed by file path.
type documents struct {
	order *list.List
	index map[string]*list.Element
}

type slot struct {
	path string
	doc  *document
}

func newDocuments() *documents {
	return &documents{order: list.New(), index: map[string]*list.Element{}}
}

func (m *documents) get(path string) *document {
	if e, ok := m.index[path]; ok {
		return e.Value.(*slot).doc
	}
	return nil
}

// ensure returns the document for path, creating an unversioned entry if missing.
func (m *documents) ensure(path string) *document {
	if d := m.get(path); d != nil {
		return d
	}
	d := newDocument(-1, "")
	m.index[path] = m.order.PushBack(&slot{path, d})
	return d
}

// touch marks the document for path as most recently used.
func (m *documents) touch(path string, d *document) {
	if e, ok := m.index[path]; ok {
		m.order.Remove(e)
	}
	m.index[path] = m.order.PushBack(&slot{path, d})
}

func (m *documents) len() int { return m.order.Len() }

// oldest removes and returns the least recently used document.
func (m *documents) oldest() (string, *document) {
	front := m.order.Front()
	e := front.Value.(*slot)
	m.order.Remove(front)
	delete(m.index, e.path)
	return e.path, e.doc
}
