package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// journeyUsage is the /journey argument syntax summary.
const journeyUsage = "[list|skills|notes|find <words>|show <node>|edit <node> <text>|delete <node> [confirm]]"

// journeyGuide is the /journey help text.
const journeyGuide = "/journey shows what the agent has learned over time: skills it wrote and notes it saved. /journey list prints every " +
	"node with its ID, /journey skills and /journey notes print the nodes of one kind, and /journey find <words> prints the nodes whose " +
	"name, text, category or linked skills hold every word. /journey show <node> prints a node's full text, /journey edit <node> <text> " +
	"replaces it, and /journey delete <node> removes a note or archives a skill after you confirm. A node is its ID, a skill name, or " +
	"the start of an ID."

// recent caps how many timeline events and charted nodes /journey shows.
const recent = 8

// journeyCommand is /journey, the learning journey as plain text.
func (c commands) journeyCommand() slash.Command {
	return slash.Command{Name: "journey", UiAction: slash.OpenView("journey"), Aliases: []string{"learning", "memory-graph"}, Usage: journeyUsage,
		Help: "Show what the agent has learned over time", Run: c.journey,
		Who: []slash.Who{{Verbs: []string{"edit", "delete ... confirm", "remove ... confirm", "rm ... confirm"}, Callers: slash.Clients,
			Because: "rewrites what the agent learned"}}}
}

func (c commands) journey(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.journeyAnswer(ctx, call))
}

func (c commands) journeyAnswer(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return journeyGuide, nil
	}
	if call.Config == nil {
		return "", errors.New("/journey needs a session.")
	}
	cfg := call.Config
	verb := ""
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	options := slash.Options{}
	if verb == "edit" {
		options.Raw = 1
	}
	given, err := slash.Parse("journey", verb, journeyUsage, options, call.Argument, words)
	if err != nil {
		return "", err
	}
	changes := verb == "edit" || (verb == "delete" || verb == "remove" || verb == "rm") && confirms(given.Words)
	if changes && call.Commands != nil {
		return "", fmt.Errorf("Only command admins can run /journey %s here.", verb)
	}
	journey := c.memory.Journey(cfg)
	switch verb {
	case "", "show", "view":
		if verb == "" || len(given.Words) == 0 {
			return overview(journey), nil
		}
		node, err := resolve(journey, given.Words[0])
		if err != nil {
			return "", err
		}
		text, _, err := c.memory.NodeText(cfg, node.ID)
		if err != nil {
			return "", err
		}
		return "**" + node.Name + "** (`" + node.ID + "`)\n\n" + text, nil
	case "list", "ls":
		return listing(journey), nil
	case "skills", "notes":
		kind := memory.NodeSkill
		if verb == "notes" {
			kind = memory.NodeMemory
		}
		if len(given.Words) > 0 {
			return "", given.Wrong("/journey " + verb + " takes no words. /journey find <words> finds nodes by their words.")
		}
		kept, err := journey.Only(kind, "")
		if err != nil {
			return "", err
		}
		if len(kept.Nodes) == 0 {
			return "No " + strings.ToLower(memory.NodeKindTitle(kind)) + " are on the journey yet.", nil
		}
		return "**" + memory.NodeKindTitle(kind) + "**\n" + listing(kept), nil
	case "find", "search":
		query := given.Rest(0)
		if query == "" {
			return "", given.Wrong("Give the words a node holds, such as /journey find docker.")
		}
		kept, err := journey.Only("", query)
		if err != nil {
			return "", err
		}
		if len(kept.Nodes) == 0 {
			return "No node holds every word of " + strs.Typed(query) + ". /journey list shows every node.", nil
		}
		return "**Nodes that hold " + strs.Typed(query) + "**\n" + listing(kept), nil
	case "edit":
		if len(given.Words) < 2 || strings.TrimSpace(given.Rest(1)) == "" {
			return "", given.Wrong("Name the node, then the new text.")
		}
		node, err := resolve(journey, given.Words[0])
		if err != nil {
			return "", err
		}
		result, err := c.memory.EditNode(ctx, cfg, node.ID, given.Rest(1))
		if err != nil {
			return "", err
		}
		if !result.OK() && result.Problem != memory.Unchanged {
			return "", errors.New(waits(result))
		}
		return "Saved " + node.Name + ".", nil
	case "delete", "remove", "rm":
		return c.forget(ctx, cfg, journey, given)
	}
	return "", slash.Wrong("journey", journeyUsage, fmt.Sprintf("Unknown /journey subcommand %s. ", strs.Typed(verb))+journeyGuide)
}

// forget previews a node's deletion, or deletes it once confirmed.
func (c commands) forget(ctx context.Context, cfg *config.Config, journey memory.Journey, given slash.Given) (string, error) {
	words := given.Words
	confirmed := len(words) > 1 && confirms(words)
	if confirmed {
		words = words[:len(words)-1]
	}
	if len(words) != 1 {
		return "", given.Wrong("Name one node, then confirm.")
	}
	node, err := resolve(journey, words[0])
	if err != nil {
		return "", err
	}
	if !confirmed {
		what := "removes the note"
		if node.Kind == memory.NodeSkill {
			what = "archives the skill"
		}
		return "This " + what + " " + strs.Typed(node.Name) + ".\n\n/journey delete " + node.ID + " confirm goes ahead.", nil
	}
	message, result, err := c.memory.DeleteNode(ctx, cfg, node.ID)
	if err != nil {
		return "", err
	}
	if !result.OK() {
		return "", errors.New(waits(result))
	}
	return message, nil
}

// resolve finds the node a word names: its exact ID, a skill name, or a unique ID prefix.
func resolve(journey memory.Journey, word string) (memory.Node, error) {
	word = strings.TrimSpace(word)
	for _, id := range []string{word, memory.NodeSkill + ":" + word} {
		if at := slices.IndexFunc(journey.Nodes, func(n memory.Node) bool { return n.ID == id }); at >= 0 {
			return journey.Nodes[at], nil
		}
	}
	var found []memory.Node
	for _, node := range journey.Nodes {
		if strings.HasPrefix(node.ID, word) || strings.EqualFold(node.Name, word) {
			found = append(found, node)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return memory.Node{}, fmt.Errorf("No node %s is on the journey. /journey list shows every node.", strs.Typed(word))
	}
	return memory.Node{}, fmt.Errorf("%s matches %s. Give more of the ID.", strs.Typed(word), strs.Count(len(found), "node"))
}

// glyph marks a node as a note or a skill.
func glyph(node memory.Node) string {
	if node.Kind == memory.NodeMemory {
		return "◆"
	}
	return "●"
}

// day formats a time as a date, or a dash when unknown.
func day(at time.Time) string {
	if at.IsZero() {
		return "—"
	}
	return at.Local().Format("2 Jan 2006")
}

// oldestFirst returns the journey's nodes ordered by when they were learned.
func oldestFirst(journey memory.Journey) []memory.Node {
	nodes := slices.Clone(journey.Nodes)
	slices.SortStableFunc(nodes, func(a, b memory.Node) int { return a.When.Compare(b.When) })
	return nodes
}

// listing prints every node oldest first with its ID, mark, what it is, name and date.
func listing(journey memory.Journey) string {
	if len(journey.Nodes) == 0 {
		return "Nothing is learned yet."
	}
	lines := make([]string, 0, len(journey.Nodes))
	for _, node := range oldestFirst(journey) {
		lines = append(lines, "`"+node.ID+"` "+glyph(node)+" "+node.KindTitle()+": "+node.Name+" ("+day(node.When)+")")
	}
	return strings.Join(lines, "\n")
}

// overview summarizes the journey: what was learned and when, by category, the latest events and the most used skills.
func overview(journey memory.Journey) string {
	if len(journey.Nodes) == 0 {
		return "Nothing is learned yet. As the agent saves notes and writes skills, they map out here."
	}
	skills, notes := 0, 0
	for _, node := range journey.Nodes {
		if node.Kind == memory.NodeMemory {
			notes++
		} else {
			skills++
		}
	}
	nodes := oldestFirst(journey)
	lines := []string{"**Journey**: learned skills and notes over time",
		"● " + strs.Count(skills, "skill") + "   ◆ " + strs.Count(notes, "note") + "   " + strs.Count(journey.Edges, "link"),
		"From " + day(nodes[0].When) + " to " + day(nodes[len(nodes)-1].When) + "."}
	happened := map[string]int{}
	for _, event := range journey.Events {
		happened[event.Kind]++
	}
	var counts []string
	for _, kind := range memory.Happenings() {
		if happened[kind] > 0 {
			counts = append(counts, memory.HappeningTitle(kind)+" "+fmt.Sprint(happened[kind]))
		}
	}
	if len(counts) > 0 {
		lines = append(lines, strings.Join(counts, ", ")+".")
	}
	if len(journey.Categories) > 0 {
		var categories []string
		for _, category := range journey.Categories {
			categories = append(categories, category.Title()+" "+fmt.Sprint(category.Count))
		}
		lines = append(lines, "Skill categories: "+strings.Join(categories, ", ")+".")
	}
	if len(journey.Events) > 0 {
		lines = append(lines, "", "**Latest**")
		for _, event := range journey.Events[max(0, len(journey.Events)-recent):] {
			lines = append(lines, "- "+day(event.At)+", "+memory.HappeningTitle(event.Kind)+": "+strs.Sentence(cmp.Or(event.Name, event.Node))+
				" "+strs.Sentence(event.What))
		}
	}
	used := slices.DeleteFunc(slices.Clone(journey.Nodes), func(n memory.Node) bool { return n.Kind != memory.NodeSkill || n.Uses == 0 })
	slices.SortStableFunc(used, func(a, b memory.Node) int { return cmp.Compare(b.Uses, a.Uses) })
	if len(used) > 0 {
		lines = append(lines, "", "**Most used**")
		for _, node := range used[:min(len(used), recent)] {
			line := "- " + node.Name + ": " + strs.Count(int(node.Uses), "use")
			if node.Pinned {
				line += ", pinned"
			}
			lines = append(lines, line)
		}
	}
	return strings.Join(append(lines, "", "/journey list shows every node with its ID, /journey skills and /journey notes the nodes of "+
		"one kind, and /journey find <words> the nodes that hold those words."), "\n")
}
