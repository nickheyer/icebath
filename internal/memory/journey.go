package memory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Node represents an item learned by the agent: a skill or a memory entry.
type Node struct {
	// ID is "skill:<name>" for skills or "<target>:<fingerprint>" for memory entries.
	ID   string
	Kind string
	Name string
	// Detail is the skill description or full memory entry text.
	Detail string
	// Category is the skill category or memory target name.
	Category string
	// State is the skill lifecycle state: active, stale, or archived.
	State  string
	When   time.Time
	Uses   int64
	Pinned bool
	// Related lists linked skill names (explicitly declared for skills, keyword-matched for entries).
	Related []string
	// Path is the backing file path.
	Path string
}

// Node kind constants.
const (
	NodeSkill  = "skill"
	NodeMemory = "memory"
)

// NodeKinds returns the kinds of journey node in the order the server lists them: skills, then notes.
func NodeKinds() []string {
	return []string{NodeSkill, NodeMemory}
}

// NodeKindTitle returns the server's name for the nodes of kind, "Skills" or "Notes", or the kind itself with a capital letter for a
// kind the server does not know.
func NodeKindTitle(kind string) string {
	switch kind {
	case NodeSkill:
		return "Skills"
	case NodeMemory:
		return "Notes"
	}
	return strs.Capital(kind)
}

// KindTitle returns the server's name for what n is: "Skill" for a skill, and the title of its note file for a note entry.
func (n Node) KindTitle() string {
	if n.Kind == NodeSkill {
		return "Skill"
	}
	return Title(n.Category)
}

// Category summarizes the skill count for a category in the journey.
type Category struct {
	Name  string
	Count int
}

// Title returns the server's name for the category.
func (c Category) Title() string {
	return skills.CategoryTitle(c.Name)
}

// Only returns the part of j that holds nodes of kind (NodeSkill or NodeMemory, or every kind when empty) whose name, text, category
// and linked skills hold every word of query in any letter case (every node when query is blank), with the links, categories and
// events of those nodes alone. An event of a skill no longer on the journey stays when its kind and its own words match. A kind the
// journey does not have is refused.
func (j Journey) Only(kind, query string) (Journey, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind != "" && !slices.Contains(NodeKinds(), kind) {
		return Journey{}, fmt.Errorf("The journey has no kind %s. Name %s, or none for every kind.", strs.Typed(kind),
			strs.Or(NodeKinds()))
	}
	words := strings.Fields(strings.ToLower(query))
	if kind == "" && len(words) == 0 {
		return j, nil
	}
	holds := func(text string) bool {
		text = strings.ToLower(text)
		return !slices.ContainsFunc(words, func(word string) bool { return !strings.Contains(text, word) })
	}
	var out Journey
	kept := map[string]bool{}
	counted := map[string]int{}
	for _, node := range j.Nodes {
		if kind != "" && node.Kind != kind || !holds(strings.Join(append([]string{node.Name, node.Detail, node.Category}, node.Related...), " ")) {
			continue
		}
		kept[node.ID] = true
		out.Nodes = append(out.Nodes, node)
		out.Edges += len(node.Related)
		if node.Kind == NodeSkill {
			counted[node.Category]++
		}
	}
	for name, count := range counted {
		out.Categories = append(out.Categories, Category{Name: name, Count: count})
	}
	slices.SortFunc(out.Categories, func(a, b Category) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name))
	})
	for _, event := range j.Events {
		of := NodeSkill
		if event.Kind == Remembered {
			of = NodeMemory
		}
		switch {
		case event.Node != "" && kept[event.Node]:
		case event.Node == "" && (kind == "" || kind == of) && holds(event.Name+" "+event.What):
		default:
			continue
		}
		out.Events = append(out.Events, event)
	}
	return out, nil
}

// Journey aggregates learned skills and memory entries with links and timeline events.
type Journey struct {
	Nodes []Node
	// Edges is the total count of outgoing node links.
	Edges int
	// Categories lists skill categories sorted by descending count.
	Categories []Category
	// Events lists chronological timeline events, oldest first.
	Events []Event
}

// tokens extracts lowercase words of at least 4 characters for matching memory entries to skills.
func tokens(text string) map[string]bool {
	out := map[string]bool{}
	for word := range Words(text) {
		if len(word) >= 4 {
			out[word] = true
		}
	}
	return out
}

// Journey returns the profile's learned skills (managed, used, or patched) and memory entries, sorted newest first.
func (m *Memory) Journey(cfg *config.Config) Journey {
	scope := m.skills.Scope(cfg, "")
	usage, _ := scope.Usage()
	var journey Journey
	counted := map[string]int{}
	var skillNodes []Node
	for _, entry := range scope.Loadable(true) {
		record := usage[entry.Name]
		if record == nil {
			continue
		}
		if !record.Managed() && record.UseCount == 0 && record.PatchCount == 0 {
			continue
		}
		category := cmp.Or(entry.Category, "general")
		counted[category]++
		skillNodes = append(skillNodes, Node{ID: NodeSkill + ":" + entry.Name, Kind: NodeSkill, Name: entry.Name, Detail: entry.Description,
			Category: category, State: cmp.Or(record.State, skills.StateActive), Uses: record.UseCount, Pinned: record.Pinned, Path: entry.Path,
			When: learned(record, entry.Path), Related: strs.Unique(entry.Frontmatter.Related())})
	}
	// Index skill keywords by node slice index for entry matching.
	holding := map[string][]int{}
	for i, skill := range skillNodes {
		for word := range tokens(skill.Name + " " + skill.Detail) {
			holding[word] = append(holding[word], i)
		}
	}
	shared := make([]int, len(skillNodes))
	store := m.StoreOf(cfg)
	// Prefer per-entry creation timestamps, falling back to the file modification time.
	stamps := store.Written()
	for _, target := range Targets() {
		path := store.Path(target)
		file := store.file(target)
		for _, entry := range file.entries {
			when, stamped := stamps[target+":"+fingerprint(entry)]
			if !stamped {
				when = file.modified
			}
			node := Node{ID: target + ":" + fingerprint(entry), Kind: NodeMemory, Name: strs.Line(entry), Detail: entry,
				Category: target, When: when, Path: path}
			clear(shared)
			for word := range tokens(entry) {
				for _, i := range holding[word] {
					shared[i]++
				}
			}
			for i, skill := range skillNodes {
				if shared[i] >= 2 {
					node.Related = append(node.Related, skill.Name)
				}
			}
			journey.Nodes = append(journey.Nodes, node)
		}
	}
	// Drop self-links and links to skills not present in the journey.
	held := map[string]bool{}
	for _, skill := range skillNodes {
		held[skill.Name] = true
	}
	for i := range skillNodes {
		own := skillNodes[i].Name
		skillNodes[i].Related = slices.DeleteFunc(skillNodes[i].Related, func(name string) bool { return !held[name] || name == own })
	}
	journey.Nodes = append(journey.Nodes, skillNodes...)
	for _, node := range journey.Nodes {
		journey.Edges += len(node.Related)
	}
	slices.SortStableFunc(journey.Nodes, func(a, b Node) int { return b.When.Compare(a.When) })
	for name, count := range counted {
		journey.Categories = append(journey.Categories, Category{Name: name, Count: count})
	}
	slices.SortFunc(journey.Categories, func(a, b Category) int {
		return cmp.Or(cmp.Compare(b.Count, a.Count), cmp.Compare(a.Name, b.Name))
	})
	journey.Events = m.events(cfg, journey.Nodes)
	return journey
}

// learned returns the best-known timestamp for when a skill was created or first observed.
func learned(record *skills.Record, path string) time.Time {
	for _, stamp := range []string{record.CreatedAt, record.FirstSeenAt} {
		if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			return at
		}
	}
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Time{}
}

// fingerprint computes a short stable hex digest for a memory entry.
func fingerprint(entry string) string {
	sum := sha256.Sum256([]byte(entry))
	return hex.EncodeToString(sum[:6])
}

// ErrNoNode is returned when a requested skill or memory entry no longer exists.
var ErrNoNode = errors.New("That item no longer exists. Reopen the journey to refresh.")

// entryOf resolves a memory node ID to its target and entry text.
func (m *Memory) entryOf(cfg *config.Config, id string) (string, string, error) {
	target, print, ok := strings.Cut(id, ":")
	if !ok || target != Notes && target != User {
		return "", "", ErrNoNode
	}
	for _, entry := range m.StoreOf(cfg).file(target).entries {
		if fingerprint(entry) == print {
			return target, entry, nil
		}
	}
	return "", "", ErrNoNode
}

// skillOf resolves a skill node ID to its skill name and SKILL.md path.
func (m *Memory) skillOf(cfg *config.Config, id string) (string, string, error) {
	name, ok := strings.CutPrefix(id, NodeSkill+":")
	if !ok {
		return "", "", ErrNoNode
	}
	for _, entry := range m.skills.Scope(cfg, "").Loadable(true) {
		if entry.Name == name {
			return name, entry.Path, nil
		}
	}
	return "", "", ErrNoNode
}

// maxSkill caps how many bytes of a SKILL.md file are read into memory.
const maxSkill = skills.MaxContent * utf8.UTFMax

// NodeText returns the full text of a node (SKILL.md or memory entry) and whether it is a skill.
func (m *Memory) NodeText(cfg *config.Config, id string) (string, bool, error) {
	if strings.HasPrefix(id, NodeSkill+":") {
		name, path, err := m.skillOf(cfg, id)
		if err != nil {
			return "", true, err
		}
		f, err := os.Open(path)
		if err != nil {
			return "", true, err
		}
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, maxSkill+1))
		if err != nil {
			return "", true, err
		}
		if len(data) > maxSkill {
			return "", true, errors.New(name + " is over the skill size limit, so it is not shown here. Open " + filepath.Clean(path) +
				" in an editor instead.")
		}
		return string(data), true, nil
	}
	_, entry, err := m.entryOf(cfg, id)
	return entry, false, err
}

// EditNode replaces the full text of a skill or memory entry.
func (m *Memory) EditNode(ctx context.Context, cfg *config.Config, id, text string) (Result, error) {
	if strings.HasPrefix(id, NodeSkill+":") {
		name, _, err := m.skillOf(cfg, id)
		if err != nil {
			return Result{}, err
		}
		if strings.TrimSpace(text) == "" {
			return Result{}, errors.New("A skill can't be empty. Archive it instead.")
		}
		result, err := m.skills.Scope(cfg, "").Manage(skills.As(ctx, skills.ActorUser), skills.Op{Action: "edit", Name: name, Content: &text})
		if err != nil {
			return Result{}, err
		}
		if result["success"] != true {
			message, _ := result["error"].(string)
			return Result{}, errors.New(strs.Sentence(cmp.Or(message, "The skill was not saved.")))
		}
		return Result{}, nil
	}
	if strings.TrimSpace(text) == "" {
		return Result{}, errors.New("An entry can't be empty. Remove it instead.")
	}
	target, entry, err := m.entryOf(cfg, id)
	if err != nil {
		return Result{}, err
	}
	return m.StoreOf(cfg).Set(ctx, target, entry, text)
}

// DeleteNode removes a memory entry or archives a non-pinned skill.
func (m *Memory) DeleteNode(ctx context.Context, cfg *config.Config, id string) (string, Result, error) {
	if strings.HasPrefix(id, NodeSkill+":") {
		name, _, err := m.skillOf(cfg, id)
		if err != nil {
			return "", Result{}, err
		}
		scope := m.skills.Scope(cfg, "")
		if record, _ := scope.Record(name); record != nil && record.Pinned {
			return "", Result{}, errors.New(name + " is pinned. Unpin it with /curator unpin " + name + " first.")
		}
		if _, err := scope.Archive(skills.As(ctx, skills.ActorUser), name); err != nil {
			return "", Result{}, errors.New(strs.Sentence(err.Error()))
		}
		return name + " is archived. Restore it with /curator restore " + name + " any time.", Result{}, nil
	}
	target, entry, err := m.entryOf(cfg, id)
	if err != nil {
		return "", Result{}, err
	}
	result, err := m.StoreOf(cfg).Remove(ctx, target, entry)
	return "Removed.", result, err
}
