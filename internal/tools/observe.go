package tools

// Registrant that keeps something of the calls a session makes, told of each call a provider that runs its own tools ran in the session,
// after it ran, such as a command the Codex app ran: it counts or forgets as it does for a call the agent dispatched, and never acts as
// though the call were about to run
type Observer interface {
	Ran(call *Call)
}

// Tells the registrants that keep something of a session's calls, nested registries in their place, of a call a provider ran itself. The
// agent calls it for each tool call of a step the provider took on its own, once the step is stored, and never runs the call or tells the
// watchers of calls about to run of it
func (r *Registry) Ran(call *Call) {
	for _, registrant := range r.registrants {
		if observer, ok := registrant.(Observer); ok {
			observer.Ran(call)
		}
	}
}
