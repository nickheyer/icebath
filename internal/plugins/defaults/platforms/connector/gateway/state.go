package gateway

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Bounds on what the link remembers on disk.
const (
	attestedKept = 8192
	labelsKept   = 2048
)

// labels are the chat name and topic the text lane last carried for a Discord chat. A forwarded interaction carries neither, so it
// borrows them and renders the chat the way the text lane does.
type labels struct {
	Name  string `json:"name,omitempty"`
	Topic string `json:"topic,omitempty"`
}

// record is the on-disk form of memory.
type record struct {
	Attested []string           `json:"attested"`
	Labels   map[string]labels  `json:"labels"`
	Routes   map[string]learned `json:"routes"`
	Manifest []wire.Command     `json:"manifest,omitempty"`
}

// memory is what the link keeps between restarts in its profile folder: the destinations it can show a provenance for, the Discord
// chat labels the text lane observed, the egress routing each chat taught it (so a reply resumed after a restart still names its
// tenant), and the last command manifest it declared.
type memory struct {
	path string
	log  *zerolog.Logger

	mu       sync.Mutex
	attested *fifo[string, struct{}]
	labels   *fifo[string, labels]
	routes   *fifo[string, learned]
	manifest []wire.Command
}

// recall loads the memory kept in folder, starting empty when there is none or it is unreadable.
func recall(folder string, log *zerolog.Logger) *memory {
	m := &memory{path: filepath.Join(folder, "state.json"), log: log, attested: newFifo[string, struct{}](attestedKept),
		labels: newFifo[string, labels](labelsKept), routes: newFifo[string, learned](routesKept)}
	data, err := os.ReadFile(m.path)
	if err != nil {
		return m
	}
	var kept record
	if json.Unmarshal(data, &kept) != nil {
		log.Warn().Str("file", m.path).Msg("Connector state file is unreadable; starting with an empty record")
		return m
	}
	for _, key := range kept.Attested {
		m.attested.put(key, struct{}{})
	}
	for key, value := range kept.Labels {
		m.labels.put(key, value)
	}
	for key, value := range kept.Routes {
		m.routes.put(key, value)
	}
	m.manifest = kept.Manifest
	return m
}

// save writes the memory atomically. Callers hold the lock.
func (m *memory) save() {
	kept := record{Attested: m.attested.keys(), Labels: map[string]labels{}, Routes: map[string]learned{}, Manifest: m.manifest}
	for _, key := range m.labels.keys() {
		kept.Labels[key], _ = m.labels.get(key)
	}
	for _, key := range m.routes.keys() {
		kept.Routes[key], _ = m.routes.get(key)
	}
	data, err := json.Marshal(kept)
	if err == nil {
		err = fsx.Write(m.path, data, 0o600)
	}
	if err != nil {
		m.log.Warn().Err(err).Str("file", m.path).Msg("Could not save connector state")
	}
}

// attest records keys as destinations the link can show a provenance for.
func (m *memory) attest(keys ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fresh := false
	for _, key := range keys {
		if key != "" && !m.attested.has(key) {
			m.attested.put(key, struct{}{})
			fresh = true
		}
	}
	if fresh {
		m.save()
	}
}

// attests reports whether key was recorded.
func (m *memory) attests(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attested.has(key)
}

// label records the labels the text lane carried for a Discord chat. A message with no labels is an observation too: a removed
// topic must not come back on the interaction lane.
func (m *memory) label(key string, seen labels) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if held, ok := m.labels.get(key); ok && held == seen {
		return
	}
	m.labels.put(key, seen)
	m.save()
}

// labeled returns the labels last recorded for a Discord chat.
func (m *memory) labeled(key string) labels {
	m.mu.Lock()
	defer m.mu.Unlock()
	held, _ := m.labels.get(key)
	return held
}

// declared returns the last command manifest declared.
func (m *memory) declared() []wire.Command {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.manifest)
}

// declare records the command manifest, writing only when it changed.
func (m *memory) declare(manifest []wire.Command) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if slices.EqualFunc(m.manifest, manifest, func(a, b wire.Command) bool {
		return a.Name == b.Name && a.Description == b.Description && slices.Equal(a.Options, b.Options)
	}) {
		return
	}
	m.manifest = manifest
	m.save()
}

// learn records the routing a chat taught the link, writing only when it changed. A group's latest author changes with every
// message, so only a direct chat's author is kept, where it is the sole discriminator.
func (m *memory) learn(chat string, route learned) {
	route.Last = ""
	if route.Kind != "dm" {
		route.User = ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if held, ok := m.routes.get(chat); ok && held == route {
		return
	}
	m.routes.put(chat, route)
	m.save()
}

// routing returns the chats with recorded routing, oldest first.
func (m *memory) routing() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.routes.keys()
}

// route returns the routing recorded for a chat.
func (m *memory) route(chat string) (learned, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.routes.get(chat)
}
