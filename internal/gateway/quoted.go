package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// scheduledKept bounds the scheduled delivery messages a link remembers, and scheduledFile is the file in the link folder that keeps
// them across restarts.
const (
	scheduledKept = 4096
	scheduledFile = "scheduled.json"
)

// posts is the set of messages scheduled deliveries posted through a connection, as chat and message ID keys, with their order so the
// oldest go first once the set is full.
type posts struct {
	// save serializes saving the set, so a later save never lands before an earlier one. It is taken before mu.
	save sync.Mutex
	mu   sync.Mutex
	// loaded reports whether the file was read. order holds the keys oldest first and kept the same keys for lookups.
	loaded bool
	order  []string
	kept   map[string]struct{}
}

// postKey returns the key of message id in chat.
func postKey(chat Chat, id string) string {
	return chat.ID + "\x00" + id
}

// add records keys not yet present, dropping the oldest beyond scheduledKept, and returns the set as saved. Caller must hold p.mu.
func (p *posts) add(keys ...string) []string {
	if p.kept == nil {
		p.kept = make(map[string]struct{}, len(p.order)+len(keys))
	}
	for _, key := range keys {
		if _, ok := p.kept[key]; ok {
			continue
		}
		p.kept[key] = struct{}{}
		p.order = append(p.order, key)
	}
	if extra := len(p.order) - scheduledKept; extra > 0 {
		for _, key := range p.order[:extra] {
			delete(p.kept, key)
		}
		p.order = append([]string(nil), p.order[extra:]...)
	}
	return p.order
}

// noteScheduled remembers the messages a scheduled delivery posted in chat, every part of a split one included, so a reply to any of
// them reads as a reference to a past report rather than a new instruction (wording).
func (l *Link) noteScheduled(chat Chat, ids []string) {
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			keys = append(keys, postKey(chat, id))
		}
	}
	if len(keys) == 0 {
		return
	}
	l = l.root()
	p := &l.scheduled
	l.loadScheduled()
	p.save.Lock()
	defer p.save.Unlock()
	p.mu.Lock()
	data, err := json.Marshal(p.add(keys...))
	p.mu.Unlock()
	if err == nil {
		err = fsx.Write(filepath.Join(l.Folder(), scheduledFile), data, 0o600)
	}
	if err != nil {
		l.Log().Debug().Err(err).Msg("Failed to save the messages scheduled deliveries posted")
	}
}

// scheduledPost reports whether message id in chat was posted by a scheduled delivery.
func (l *Link) scheduledPost(chat Chat, id string) bool {
	if id == "" {
		return false
	}
	l = l.root()
	l.loadScheduled()
	p := &l.scheduled
	p.mu.Lock()
	defer p.mu.Unlock()
	_, ok := p.kept[postKey(chat, id)]
	return ok
}

// root returns the link that owns the connection: the parent of a link lent to another profile, else the link itself. Its folder keeps
// what was posted through the connection, whichever profile posted it.
func (l *Link) root() *Link {
	if l.parent != nil {
		return l.parent
	}
	return l
}

// loadScheduled reads the remembered scheduled delivery messages from the link folder once, outside the set's lock.
func (l *Link) loadScheduled() {
	p := &l.scheduled
	p.mu.Lock()
	loaded := p.loaded
	p.mu.Unlock()
	if loaded {
		return
	}
	var kept []string
	if data, err := os.ReadFile(filepath.Join(l.Folder(), scheduledFile)); err == nil {
		if err := json.Unmarshal(data, &kept); err != nil {
			kept = nil
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.loaded {
		// Keys noted before the file was read are newer than the file's, so they go last.
		newer := p.order
		p.order, p.kept, p.loaded = nil, nil, true
		p.add(append(kept, newer...)...)
	}
}

// quoted marks the message's reply as a quote of a scheduled delivery when this bot posted the quoted message as one.
func (g *Gateway) quoted(link *Link, message Message) Message {
	if reply := message.Reply; reply != nil && reply.Own && !reply.Scheduled && link.scheduledPost(message.Chat, reply.ID) {
		marked := *reply
		marked.Scheduled = true
		message.Reply = &marked
	}
	return message
}
