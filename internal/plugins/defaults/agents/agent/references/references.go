package references

import (
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/references"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/document"
	"github.com/lotekrelay/icebath/v2/internal/web"
)

// Attribution label for built-in reference prefixes.
const from = "icebath"

// Built-in reference prefixes for git diffs, files, directories, commits, and web pages.
type builtin struct {
	// Tool registry providing read guards for attached files.
	guards *tools.Registry
	// Gateway registry checking whether files may be sent to chat users.
	chats *gateway.Registry
	// Web registry used by @url:.
	pages *web.Registry
	// Terminal host translating host paths to command-visible paths.
	terminal *terminal.Terminal
	// Document text extractor matching read_file (documents.go).
	documents *document.Reader

	mu sync.Mutex
	// Cached file listings keyed by directory.
	listed map[string]listing
}

// Cached directory listing with fetch timestamp.
type listing struct {
	files []string
	at    time.Time
}

func Register(registry *references.Registry, guards *tools.Registry, chats *gateway.Registry, pages *web.Registry, host *terminal.Terminal) {
	registry.Register(&builtin{guards: guards, chats: chats, pages: pages, terminal: host, documents: document.New(), listed: map[string]listing{}})
}

func (b *builtin) Prefixes(*config.Config) []references.Prefix {
	return []references.Prefix{
		{Name: "diff", About: "Unstaged working tree changes", From: from, Bare: true, Expand: b.diff, Lacks: b.gitLacks, Host: true,
			Redacts: true},
		{Name: "staged", About: "Changes staged for the next commit", From: from, Bare: true, Expand: b.staged, Lacks: b.gitLacks, Host: true,
			Redacts: true},
		{Name: "file", About: "A file, or lines of it such as :10-20", From: from, Lines: true, Expand: b.file, Complete: b.files,
			Matches: b.matches, Host: true, Redacts: true, Secret: b.holdsSecrets},
		{Name: "folder", About: "A folder's file list", From: from, Expand: b.folder, Complete: b.folders, Host: true},
		{Name: "git", About: "The last commits with their changes, up to 10", Example: "@git:5", From: from, Expand: b.log,
			Complete: b.commits, Lacks: b.gitLacks, Host: true, Redacts: true},
		{Name: "url", About: "A web page's text", From: from, Expand: b.page, Lacks: b.reading},
	}
}
