package tools

// Stopper is implemented by registrants that manage background session work (such as subagents) stopped by /stop.
// Stop cancels work for session and returns the number of stopped items.
type Stopper interface {
	Stop(session string) int
}

// Stop terminates background work for session across all Stopper registrants and returns the total stopped count.
func (r *Registry) Stop(session string) int {
	stopped := 0
	for _, registrant := range r.registrants {
		if stopper, ok := registrant.(Stopper); ok {
			stopped += stopper.Stop(session)
		}
	}
	return stopped
}
