package tools

// Observer is implemented by registrants that track session tool usage for calls executed externally by a provider
// (e.g., Codex app commands) without running or gating them.
type Observer interface {
	Ran(call *Call)
}

// Ran notifies all Observer registrants that a provider-executed tool call completed and was stored.
func (r *Registry) Ran(call *Call) {
	for _, registrant := range r.registrants {
		if observer, ok := registrant.(Observer); ok {
			observer.Ran(call)
		}
	}
}
