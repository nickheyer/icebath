// Package surface names the places a person or a program reaches icebath from and answers every question icebath asks about them. A
// surface is the word a session or a request carries: a client of some kind, a code editor, an automated source, or the name of a chat
// platform. A package that has to tell surfaces apart calls a function here and keeps no list of surface names itself.
package surface

import (
	"slices"
	"strings"
)

// Client surfaces: an icebath client program with a person at it. A client names itself with one of these in the surface field of the
// requests it sends, or declares one of Kinds when it says hello.
const (
	// TUI is a terminal client program.
	TUI = "tui"
	// Web and Webapp both name a client that runs in a browser.
	Web    = "web"
	Webapp = "webapp"
	// Desktop and GUI both name a desktop app.
	Desktop = "desktop"
	GUI     = "gui"
	// Mobile is a phone or tablet app.
	Mobile = "mobile"
	// Local is a client that names no kind of program, such as a program that embeds the server or a client generated from the protos.
	Local = "local"
)

// Command-line client surfaces: a session of a command-line client, and a single answer a client asks for and nobody follows once it is
// sent.
const (
	CLI     = "cli"
	Oneshot = "oneshot"
)

// Surfaces that are neither a client nor a chat platform.
const (
	// ACP is a code editor that follows a session over the Agent Client Protocol.
	ACP = "acp"
	// Subagent is a session another session delegated work to.
	Subagent       = "subagent"
	APIServer      = "api_server"
	Gateway        = "gateway"
	Cron           = "cron"
	Webhook        = "webhook"
	MSGraphWebhook = "msgraph_webhook"
	Codex          = "codex"
	Kanban         = "kanban"
	Tool           = "tool"
	MCP            = "mcp"
)

// Sources of work icebath or a program starts with nobody at a client.
const (
	API            = "api"
	A2A            = "a2a"
	Background     = "background"
	Batch          = "batch"
	Bots           = "bots"
	Curator        = "curator"
	Heartbeat      = "heartbeat"
	Loop           = "loop"
	MemoryReview   = "memory_review"
	GatewayHygiene = "gateway_hygiene"
)

// Unstated is the surface a session is recorded under when whoever made it named none and declared no client kind: a client of no
// stated kind, never a terminal.
const Unstated = Local

// Kinds returns the client kinds a client declares itself as, in declaration order. Each is also the name of a surface.
func Kinds() []string {
	return []string{Desktop, Webapp, TUI, Mobile, CLI}
}

// IsKind reports whether kind is one of Kinds.
func IsKind(kind string) bool {
	return slices.Contains(Kinds(), kind)
}

// Normalize returns surface trimmed and lowercased.
func Normalize(surface string) string {
	return strings.ToLower(strings.TrimSpace(surface))
}

// Kind returns the client kind a surface stands for, or "" when the surface is not a client of a known kind. Two names for the same
// client, such as web and webapp, give the same kind.
func Kind(surface string) string {
	switch Normalize(surface) {
	case TUI:
		return TUI
	case Web, Webapp:
		return Webapp
	case Desktop, GUI:
		return Desktop
	case Mobile:
		return Mobile
	case CLI, Oneshot:
		return CLI
	}
	return ""
}

// Same reports whether a and b name the same surface: the same word in any letter case, or two names of one client kind.
func Same(a, b string) bool {
	a, b = Normalize(a), Normalize(b)
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	kind := Kind(a)
	return kind != "" && kind == Kind(b)
}

// Among reports whether surface is the same surface as one of listed.
func Among(listed []string, surface string) bool {
	return slices.ContainsFunc(listed, func(each string) bool { return Same(each, surface) })
}

// Interactive returns every client program surface, for a query that has to list them.
func Interactive() []string {
	return []string{TUI, Web, Webapp, Desktop, GUI, Mobile, Local}
}

// IsInteractive reports whether surface is a client program, where a person watches a window that stays open.
func IsInteractive(surface string) bool {
	return slices.Contains(Interactive(), Normalize(surface))
}

// Names returns every surface name of a client kind, the usual one first, or nil when kind is no client kind.
func Names(kind string) []string {
	switch kind {
	case TUI:
		return []string{TUI}
	case Webapp:
		return []string{Web, Webapp}
	case Desktop:
		return []string{Desktop, GUI}
	case Mobile:
		return []string{Mobile}
	case CLI:
		return []string{CLI, Oneshot}
	}
	return nil
}

// IsOwn reports whether surface is one of icebath's own named surfaces, a client program or a command-line client, where the answer
// appears in the person's own client.
func IsOwn(surface string) bool {
	switch Normalize(surface) {
	case CLI, Oneshot:
		return true
	}
	return IsInteractive(surface)
}

// IsLocal reports whether surface is icebath's own rather than a chat platform or another source: one of the surfaces IsOwn names,
// or no surface at all, which only a caller inside icebath leaves out.
func IsLocal(surface string) bool {
	return Normalize(surface) == "" || IsOwn(surface)
}

// IsDirect reports whether the person using icebath reaches it directly on surface and types there themselves: a local surface or a
// code editor.
func IsDirect(surface string) bool {
	return IsLocal(surface) || Normalize(surface) == ACP
}

// Direct returns every named surface IsDirect accepts, for a query that has to list them.
func Direct() []string {
	return []string{TUI, Web, Webapp, Desktop, GUI, Mobile, Local, CLI, Oneshot, ACP}
}

// IsNative reports whether a session on surface runs inside icebath with no outside chat to name: a direct surface or a subagent.
func IsNative(surface string) bool {
	return IsDirect(surface) || Normalize(surface) == Subagent
}

// IsTyped reports whether a session on surface has a person at a keyboard who can stop what they started: a client program, a session
// of a command-line client, a code editor, or no surface at all. A single answer has nobody there once it is sent.
func IsTyped(surface string) bool {
	s := Normalize(surface)
	return s != Oneshot && IsDirect(s)
}

// IsAttended reports whether a person or a supervising caller follows a session on surface as it runs, so a warning reaches someone
// who can act on it.
func IsAttended(surface string) bool {
	switch Normalize(surface) {
	case CLI, ACP, Subagent, APIServer:
		return true
	}
	return IsInteractive(surface)
}

// IsNonMessaging reports whether surface has no chat thread on a chat platform.
func IsNonMessaging(surface string) bool {
	switch Normalize(surface) {
	case ACP, APIServer, Codex, Gateway, Kanban, MSGraphWebhook, Tool, Webhook, Subagent:
		return true
	}
	return IsLocal(surface)
}

// IsReclaimable reports whether a client that connects can take over a session last used on surface: a client program, a session of a
// command-line client, or no surface at all.
func IsReclaimable(surface string) bool {
	s := Normalize(surface)
	return s == "" || s == CLI || IsInteractive(s)
}

// IsScheduled reports whether surface is a scheduled job, which runs with nobody there and in no workspace a person chose.
func IsScheduled(surface string) bool {
	return Normalize(surface) == Cron
}

// IsUnattended reports whether a prompt on surface has nobody to answer it: a webhook, the API server, or a task board worker.
func IsUnattended(surface string) bool {
	switch Normalize(surface) {
	case Webhook, MSGraphWebhook, APIServer, Kanban:
		return true
	}
	return false
}

// IsBlind reports whether surface can show nobody a prompt even while a client watches the session: a webhook.
func IsBlind(surface string) bool {
	switch Normalize(surface) {
	case Webhook, MSGraphWebhook:
		return true
	}
	return false
}

// IsAnswerless reports whether nobody reads the replies on surface as they come and nobody answers: scheduled and background work, the
// API, webhooks, a single answer, other bots and agents.
func IsAnswerless(surface string) bool {
	switch Normalize(surface) {
	case Cron, APIServer, Background, Batch, Bots, Curator, Heartbeat, Kanban, Loop, MCP, MemoryReview, Oneshot, Webhook:
		return true
	}
	return false
}

// IsMachinePaced reports whether requests on surface follow one another at the pace of a program, not of a person reading and typing.
func IsMachinePaced(surface string) bool {
	switch Normalize(surface) {
	case Subagent, Cron, Oneshot, Webhook, Kanban, API, APIServer, Tool, Batch, Curator, A2A, MSGraphWebhook, GatewayHygiene:
		return true
	}
	return false
}

// Reserved reports whether name is a surface this package names for something other than a chat platform: a client, a command-line
// client, a code editor, a subagent, a request or a source of work, or no surface at all. No chat platform may take such a name: the
// name of a chat platform is the surface of every session and command that comes from it, so a chat platform named "tui" would be
// answered here as a person at a client of their own and given what only such a person gets. A2A is the one source that is a chat
// platform itself.
func Reserved(name string) bool {
	switch Normalize(name) {
	case "", TUI, Web, Webapp, Desktop, GUI, Mobile, Local, CLI, Oneshot, ACP, Subagent, APIServer, Gateway, Cron, Webhook,
		MSGraphWebhook, Codex, Kanban, Tool, MCP, API, Background, Batch, Bots, Curator, Heartbeat, Loop, MemoryReview, GatewayHygiene:
		return true
	}
	return false
}

// Inner returns the sources of the sessions icebath runs as part of other work, which a search of a person's sessions leaves out.
func Inner() []string {
	return []string{Kanban, Subagent, Tool}
}

// Unsearched returns the sources whose sessions the substring search index leaves out: scheduled jobs and subagents.
func Unsearched() []string {
	return []string{Cron, Subagent}
}

// Undelivered returns the surfaces whose sessions end with their turn, so a result that arrives later has nowhere to go.
func Undelivered() []string {
	return []string{Oneshot, Cron}
}

// IsRequest reports whether a program that waits on one request holds a session on surface, so cancelling the request is how it stops
// the work.
func IsRequest(surface string) bool {
	switch Normalize(surface) {
	case APIServer, MCP:
		return true
	}
	return false
}

// Client is what a caller told icebath about itself: the surface its request names, and the kind and features its window declared.
// Nothing here is guessed. A fact the caller did not give is empty.
type Client struct {
	// Surface is the surface the request names, or "" when it names none.
	Surface string
	// Kind is the client kind the caller's window declared, one of Kinds, or "" when it declared none.
	Kind string
	// Features are the client features the caller's window declared.
	Features []string
}

// Of returns the client kind of c: the kind its window declared, and else the kind its surface stands for. It is "" for a caller
// that is no client of a known kind, such as a chat platform.
func (c Client) Of() string {
	if IsKind(c.Kind) {
		return c.Kind
	}
	return Kind(c.Surface)
}

// Has reports whether c declared the client feature.
func (c Client) Has(feature string) bool {
	return slices.Contains(c.Features, feature)
}

// Stamp returns the surface to record on a session c makes or takes over: the surface it names, else the client kind its window
// declared, else Unstated.
func (c Client) Stamp() string {
	if named := Normalize(c.Surface); named != "" {
		return named
	}
	if IsKind(c.Kind) {
		return c.Kind
	}
	return Unstated
}

// Unnamed reports whether c names no surface. Such a caller asks about no client in particular and is told about every one.
func (c Client) Unnamed() bool {
	return Normalize(c.Surface) == ""
}

// Said returns how to name the client kind in a sentence, such as "a terminal client".
func Said(kind string) string {
	switch kind {
	case TUI:
		return "a terminal client"
	case Webapp:
		return "a web client"
	case Desktop:
		return "a desktop app"
	case Mobile:
		return "a mobile app"
	case CLI:
		return "a command-line client"
	}
	return kind
}
