package connections

// State is where one target of an operation stands.
type State string

// Target states. NotConnected is stamped on every unresolved target when an operation settles and is never a move's destination.
const (
	Pending      State = "pending"
	Initiated    State = "initiated"
	Connected    State = "connected"
	Skipped      State = "skipped"
	Failed       State = "failed"
	NotConnected State = "not_connected"
)

// Actor is who caused a move.
type Actor string

// Actors. Every connected move is witnessed by the backend, and the user can only skip a target or ask for a failed one to run again.
const (
	User    Actor = "user"
	Watcher Actor = "backend_watcher"
)

// Settle is why an operation finished.
type Settle string

// Settle reasons.
const (
	AllResolved Settle = "all_resolved"
	Continue    Settle = "continue"
	Deadline    Settle = "deadline"
	Interrupt   Settle = "interrupt"
)

// Kind is the sort of thing a target connects.
type Kind string

// Target kinds. An MCP target is a server in the profile's MCP settings or catalog, and plugin and skill rows are catalog installs that
// follow the MCP edges.
const (
	MCP    Kind = "mcp"
	Plugin Kind = "plugin"
	Skill  Kind = "skill"
)

// Resolves reports whether a target of kind in state needs nothing more from the user. A failed catalog row counts as done because the
// host already ran its install and the row carries the reason.
func Resolves(kind Kind, state State) bool {
	switch state {
	case Connected, Skipped:
		return true
	case Failed:
		return kind == Plugin || kind == Skill
	}
	return false
}

// Allowed returns the only actor that may move a target of kind from one state to another, or "" when the move is not allowed.
func Allowed(kind Kind, from, to State) Actor {
	if kind != MCP && kind != Plugin && kind != Skill {
		return ""
	}
	switch from {
	case Pending:
		switch to {
		case Initiated, Failed:
			return Watcher
		case Skipped:
			return User
		}
	case Initiated:
		switch to {
		case Connected, Failed:
			return Watcher
		case Skipped:
			return User
		}
	case Failed:
		if to == Initiated || to == Skipped {
			return User
		}
	}
	return ""
}
