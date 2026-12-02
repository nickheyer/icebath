package references

import (
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/references"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/tools/document"
	"github.com/nickheyer/icebath/v2/internal/web"
)

// What brings the built-in prefixes, as a person reads it
const from = "icebath"

// The prefixes icebath brings itself: the changes of the session's git checkout, its files and folders, its last commits and web pages
type builtin struct {
	// Guards of the tools, whose refusals of a read hold for what a message attaches too
	guards *tools.Registry
	// Chat apps, which say what a person of a chat may be sent
	chats *gateway.Registry
	// What reads web pages as the agent's tool does
	pages *web.Registry
	// Where the agent's commands run, which may see a file at a path of its own
	terminal *terminal.Terminal
	// What reads documents as the read_file tool reads them, a PDF's pages among them (documents.go)
	documents *document.Reader

	mu sync.Mutex
	// Files of each folder as completion last listed them, and when
	listed map[string]listing
}

// Files of a folder as one look listed them
type listing struct {
	files []string
	at    time.Time
}

func Register(registry *references.Registry, guards *tools.Registry, chats *gateway.Registry, pages *web.Registry, host *terminal.Terminal) {
	registry.Register(&builtin{guards: guards, chats: chats, pages: pages, terminal: host, documents: document.New(), listed: map[string]listing{}})
}

func (b *builtin) Prefixes(*config.Config) []references.Prefix {
	return []references.Prefix{
		{Name: "diff", About: "Changes of the working tree not staged yet", From: from, Bare: true, Expand: b.diff, Lacks: gitLacks},
		{Name: "staged", About: "Changes staged for the next commit", From: from, Bare: true, Expand: b.staged, Lacks: gitLacks},
		{Name: "file", About: "A file, or lines of it such as :10-20", From: from, Lines: true, Expand: b.file, Complete: b.files,
			Matches: b.matches},
		{Name: "folder", About: "The files a folder holds", From: from, Expand: b.folder, Complete: b.folders},
		{Name: "git", About: "The last commits with their changes, up to 10", Example: "@git:5", From: from, Expand: b.log,
			Complete: b.commits, Lacks: gitLacks},
		{Name: "url", About: "The text of a web page", From: from, Expand: b.page, Lacks: b.reading},
	}
}
