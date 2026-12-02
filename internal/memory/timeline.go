package memory

import (
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
)

// Kinds of what happened on the journey
const (
	// An entry of the notes written
	Remembered = "remembered"
	// A skill made, by the agent or the person
	Learned = "learned"
	// A skill changed by the agent or the person
	Changed = "changed"
	// The curator's work on a skill
	Curated = "curated"
)

// Kinds of what happened on the journey, in the order its timeline stacks them
func Happenings() []string {
	return []string{Remembered, Learned, Changed, Curated}
}

// One thing that happened on the journey, a mark on its timeline
type Event struct {
	At   time.Time
	Kind string
	// Node it is of, empty for a skill the journey no longer holds, and the name of the skill or the first line of the entry
	Node, Name string
	// What happened, a sentence a person reads, such as "The curator archived it."
	What string
}

// Who made a change to a skill, as a sentence opens with it
var changers = map[string]string{skills.ActorAgent: "The agent", skills.ActorCurator: "The curator", skills.ActorUser: "You"}

// What happened on the journey, oldest first: each entry of the notes as it was written and each skill it holds as it was learned, then
// what the skills' change log holds: the changes the agent and the person made and the curator's work, and the skills made that it no
// longer holds, such as those archived since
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
		who := changers[entry.Actor]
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

// What a kind of event is called on the timeline's legend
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
	return strings.ToUpper(kind[:min(1, len(kind))]) + kind[min(1, len(kind)):]
}
