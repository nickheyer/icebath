package server

// A background delegation outlives the reply that dispatched it, so its children's approval prompts are leased to the parent session
// (approvals.Lease, taken at dispatch in delegate_async.go): a prompt raised after the reply ended still reaches the clients of that
// session, and one that no client can show fails at once instead of waiting where nobody looks. A chat app shows a session's prompts
// only while it follows that session, so the chat a delegation came from is told to follow it for as long as the children may ask.

// attendChat makes the chat linked to r's session follow it, so prompts raised there outside a reply reach that chat. A session no
// chat names, such as a local one, needs nothing: its prompts ride its own watch stream.
func (a *Agent) attendChat(r *run) {
	if a.chats == nil {
		return
	}
	if host := a.chats.Host(); host != nil {
		host.Attend(r.profileName(), r.sessionID())
	}
}
