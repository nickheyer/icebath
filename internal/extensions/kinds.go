package extensions

import (
	"maps"
	"slices"

	"google.golang.org/protobuf/proto"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds the host takes for itself: the widgets its screens show, and the events extensions hear of one another
var own = []Kind{
	{Noun: "widget", Spec: &protocolv1.Widget{}, Slash: true},
	{Noun: "subscription", Spec: &protocolv1.Subscription{}},
}

// One registration of a kind, its spec read into the message of the kind
type Item[M proto.Message] struct {
	Key  string
	Spec M
}

// What the guest registered of the kind of M, in the order it did, a spec that does not read left out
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

// Registrations of the extension the host takes, in the order they came: those of a kind no registrant takes, of a kind of trust its
// manifest does not grant, of a vetted kind from an extension that was not installed from the catalog at an official or verified entry, of
// a key taken twice in a kind, or whose spec does not read, left out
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

// Whether the extension may bring registrations of the kind: its manifest grants the kind when it is one of trust, and a vetted kind comes
// from the catalog at an official or verified entry
func (e *Extension) Brings(kind Kind) bool {
	if kind.Grant != "" && (e.Manifest == nil || !slices.Contains(e.Manifest.Grants.Kinds, kind.Grant)) {
		return false
	}
	// An extension a project keeps brings only what serves the sessions of that project
	if e.Place != "" && !kind.Project {
		return false
	}
	return !kind.Vetted || e.Vetted()
}

// Whether the extension was installed from the catalog at an entry the catalog lists as official or verified
func (e *Extension) Vetted() bool {
	return e.Record.Source == FromCatalog && e.Record.Entry != "" && slices.Contains(defaultTiers, e.Record.Tier)
}

// Kinds of trust the manifest grants that a registrant of this build takes, in the order they were registered
func (h *Extensions) Trusted(m *Manifest) []Kind {
	var out []Kind
	for _, kind := range h.Kinds() {
		if kind.Grant != "" && m != nil && slices.Contains(m.Grants.Kinds, kind.Grant) {
			out = append(out, kind)
		}
	}
	return out
}

// What the extension may do, one line each in a person's words: what its grants reach, then what each kind of trust it brings and each
// request it is granted may do, a strong right said as such, and the kinds and requests its manifest grants that this build takes none of
func (h *Extensions) Allows(m *Manifest) []string {
	out := m.Lines()
	known := map[string]bool{}
	for _, kind := range h.Trusted(m) {
		known[kind.Grant] = true
		trust := strs.Full(kind.Trust)
		if kind.Vetted {
			trust += " Taken only from an extension the catalog lists as official or verified."
		}
		out = append(out, trust)
	}
	for _, granted := range m.Grants.Kinds {
		if !known[granted] {
			out = append(out, "Brings a kind "+granted+", which this icebath does not take.")
		}
	}
	answered := map[string]bool{}
	for _, answer := range h.Granted(m) {
		answered[answer.Grant] = true
		trust := strs.Full(answer.Trust)
		if answer.Strong {
			trust += " This is a strong right: what it does there counts as done by you, so grant it only to code you trust as much."
		}
		out = append(out, trust)
	}
	for _, granted := range m.Grants.Requests {
		if !answered[granted] {
			out = append(out, "Asks for "+granted+", which this icebath does not answer.")
		}
	}
	return out
}

// Profiles of the guests the host made, running or stopped, by name: those whose extensions ran code since icebath started
func (h *Extensions) Profiles() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	seen := map[string]bool{}
	for key := range h.guests {
		seen[key.profile] = true
	}
	return slices.Sorted(maps.Keys(seen))
}
