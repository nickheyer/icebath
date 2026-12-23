package extensions

import (
	"cmp"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Built-in host registration kinds for widgets and inter-extension event subscriptions.
var own = []Kind{
	{Noun: "widget", Spec: &protocolv1.Widget{}, Slash: true},
	{Noun: "subscription", Spec: &protocolv1.Subscription{}},
}

// Item pairs a registration key with its decoded protobuf spec.
type Item[M proto.Message] struct {
	Key  string
	Spec M
}

// Specs returns all valid registrations of message type M from guest in registration order.
func Specs[T any, M interface {
	*T
	proto.Message
}](g *Guest) []Item[M] {
	name := KindOf(M(new(T)))
	var out []Item[M]
	for _, registration := range g.Registrations() {
		if string(registration.GetSpec().MessageName()) != name {
			continue
		}
		spec := M(new(T))
		if registration.GetSpec().UnmarshalTo(spec) != nil {
			continue
		}
		out = append(out, Item[M]{Key: registration.GetKey(), Spec: spec})
	}
	return out
}

// ChatAppName returns the name of the chat app a ChatApp registration under key makes, which is also the place its chats are: the name it
// gives, or else the key, in lower case with only letters, digits and underscores kept.
func ChatAppName(key string, spec *protocolv1.ChatApp) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			return r
		}
		return -1
	}, strings.ToLower(strings.TrimSpace(cmp.Or(spec.GetName(), key))))
}

// accepted filters registrations against registered kinds, manifest grants, vetting requirements, deduplication, and spec decoding.
func (h *Extensions) accepted(e *Extension, registrations []*protocolv1.Registration) []*protocolv1.Registration {
	h.offer(e, registrations)
	kinds := map[string]Kind{}
	for _, kind := range h.Kinds() {
		kinds[kind.Name()] = kind
	}
	seen := map[[2]string]bool{}
	var out []*protocolv1.Registration
	for _, registration := range registrations {
		spec := registration.GetSpec()
		if spec == nil {
			continue
		}
		name := string(spec.MessageName())
		kind, ok := kinds[name]
		if !ok || registration.GetKey() == "" || seen[[2]string{name, registration.GetKey()}] || !e.Brings(kind) {
			continue
		}
		if spec.UnmarshalTo(kind.Spec.ProtoReflect().New().Interface()) != nil {
			continue
		}
		seen[[2]string{name, registration.GetKey()}] = true
		out = append(out, registration)
	}
	return out
}

// Brings reports whether e is permitted to register capabilities of kind.
func (e *Extension) Brings(kind Kind) bool {
	if kind.Grant != "" && (e.Manifest == nil || !slices.Contains(e.Manifest.Grants.Kinds, kind.Grant)) {
		return false
	}
	// Project-local extensions may only register project-scoped kinds.
	if e.Place != "" && !kind.Project {
		return false
	}
	return !kind.Vetted || e.Vetted()
}

// Vetted reports whether e was installed from an official or verified catalog entry.
func (e *Extension) Vetted() bool {
	return e.Record.Source == FromCatalog && e.Record.Entry != "" && slices.Contains(defaultTiers, e.Record.Tier)
}

// Trusted returns all granted capability kinds declared in m in registration order.
func (h *Extensions) Trusted(m *Manifest) []Kind {
	var out []Kind
	for _, kind := range h.Kinds() {
		if kind.Grant != "" && m != nil && slices.Contains(m.Grants.Kinds, kind.Grant) {
			out = append(out, kind)
		}
	}
	return out
}

// Allows formats human-readable permission lines for m, including file/host/env grants, trusted kinds, and host request grants.
func (h *Extensions) Allows(m *Manifest) []string {
	out := m.Lines()
	known := map[string]bool{}
	for _, kind := range h.Trusted(m) {
		known[kind.Grant] = true
		trust := strs.Full(kind.Trust)
		if kind.Vetted {
			trust += " Allowed only for official or verified catalog extensions."
		}
		out = append(out, trust)
	}
	for _, granted := range m.Grants.Kinds {
		if !known[granted] {
			out = append(out, "Declares capability kind "+granted+", which this icebath build does not support.")
		}
	}
	answered := map[string]bool{}
	for _, answer := range h.Granted(m) {
		answered[answer.Grant] = true
		trust := strs.Full(answer.Trust)
		if answer.Strong {
			trust += " High-privilege grant: actions performed under it count as your own."
		}
		out = append(out, trust)
	}
	for _, granted := range m.Grants.Requests {
		if !answered[granted] {
			out = append(out, "Requests "+granted+", which this icebath build does not support.")
		}
	}
	return out
}

// Profiles returns the sorted names of profiles that have created extension guests since startup.
func (h *Extensions) Profiles() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := map[string]bool{}
	for key := range h.guests {
		seen[key.profile] = true
	}
	return slices.Sorted(maps.Keys(seen))
}
