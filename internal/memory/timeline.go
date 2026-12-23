package memory

import (
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Timeline event kinds.
const (
	// Remembered represents writing a note entry.
	Remembered = "remembered"
	// Learned represents creating a new skill.
	Learned = "learned"
	// Changed represents editing a skill.
	Changed = "changed"
	// Curated represents an automated curator action on a skill.
	Curated = "curated"
)

// Happenings returns the timeline event kinds in the order the server lists them: notes written, skills learned, skills changed and
// the curator's work.
func Happenings() []string {
	return []string{Remembered, Learned, Changed, Curated}
}

// HappeningTitle returns the server's name for a timeline event kind, such as "Notes written" for Remembered, or the kind itself with
// a capital letter for a kind the server does not know.
func HappeningTitle(kind string) string {
	switch kind {
	case Remembered:
		return "Notes written"
	case Learned:
		return "Skills learned"
	case Changed:
		return "Skills changed"
	case Curated:
		return "Curator's work"
	}
	return strs.Capital(kind)
}

// Event represents a single chronological entry on the learning journey timeline.
type Event struct {
	At   time.Time
	Kind string
	// Node is the associated node ID (empty if the skill was later removed/archived), and Name is the skill name or entry headline.
	Node, Name string
	// Summary sentence displayed to the user (e.g., "The curator archived it.").
	What string
}

// changers maps skill audit actors to sentence subjects.
var changers = sync.OnceValue(func() map[string]string {
	return map[string]string{skills.ActorAgent: "The agent", skills.ActorCurator: "The curator", skills.ActorUser: "You"}
})

// events builds the chronological timeline from current journey nodes and the skill audit log.
func (m *Memory) events(cfg *config.Config, nodes []Node) []Event {
	var out []Event
	held := map[string]bool{}
	for _, node := range nodes {
		switch node.Kind {
		case NodeMemory:
			out = append(out, Event{At: node.When, Kind: Remembered, Node: node.ID, Name: node.Name, What: "Written to " + Title(node.Category) + "."})
		case NodeSkill:
			held[node.Name] = true
			out = append(out, Event{At: node.When, Kind: Learned, Node: node.ID, Name: node.Name, What: "Learned."})
		}
	}
	entries, _ := m.skills.Scope(cfg, "").Entries("", -1)
	named := changers()
	for _, entry := range entries {
		at, err := time.Parse(time.RFC3339Nano, entry.TS)
		if err != nil || entry.Skill == "" || entry.Action == "pre-rollback" || entry.Action == "create" && held[entry.Skill] {
			continue
		}
		event := Event{At: at, Kind: Changed, Name: entry.Skill}
		if held[entry.Skill] {
			event.Node = NodeSkill + ":" + entry.Skill
		}
		wording, _ := skills.Worded(entry.Action)
		who := named[entry.Actor]
		if who == "" {
			who = "The agent"
		}
		switch {
		case entry.Action == "create":
			event.Kind, event.What = Learned, "Learned, and no longer among the skills."
		case entry.Actor == skills.ActorCurator:
			event.Kind, event.What = Curated, who+" "+wording.Did+" it."
		default:
			event.What = who + " " + wording.Did + " it."
		}
		out = append(out, event)
	}
	slices.SortStableFunc(out, func(a, b Event) int { return a.At.Compare(b.At) })
	return out
}
