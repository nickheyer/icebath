package server

// A tool that makes a file for the person, such as a spoken clip or a generated picture, says so on its call (tools.Call.Made). The
// file reaches a chat only when the reply names it, and a model often answers "here it is" without doing so, so a chat that follows
// the session is told with the finished call which files it made and sends the ones the reply left out (gateway.Call.Made). The
// tool message has no field for them, so the run keeps them from the call's end until the follower reads the published result.

// madeKept is the most finished calls a run keeps the made files of. A session no chat follows never has them taken, so the record
// starts over when it is full.
const madeKept = 32

// madeFiles are the files one tool call made for the person, and whether their audio goes out as a voice message.
type madeFiles struct {
	paths []string
	voice bool
}

// made records the files the tool call id made for the person. A call that made none records nothing.
func (r *run) made(id string, paths []string, voice bool) {
	if id == "" || len(paths) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.produced) >= madeKept {
		r.produced = nil
	}
	if r.produced == nil {
		r.produced = map[string]madeFiles{}
	}
	r.produced[id] = madeFiles{paths: paths, voice: voice}
}

// madeBy returns the files the tool call id made for the person and whether their audio is a voice message, and forgets them.
func (r *run) madeBy(id string) ([]string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	files, ok := r.produced[id]
	if !ok {
		return nil, false
	}
	delete(r.produced, id)
	return files.paths, files.voice
}
