package memory

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// One thing the agent learned: a skill it wrote or uses, or an entry of its notes
type Node struct {
	// skill:<name>, or memory: or user: and the fingerprint of the entry
	ID   string
	Kind string
	Name string
	// Description of a skill, the whole entry of the notes
	Detail string
	// Category of a skill, the file of an entry
	Category string
	// State of a skill: active, stale or archived
	State  string
	When   time.Time
	Uses   int64
	Pinned bool
	// Names of the skills it is tied to: those a skill names as related, those an entry shares words with
	Related []string
	// File it lives in
	Path string
}

// Kinds of node
const (
	NodeSkill  = "skill"
	NodeMemory = "memory"
)

// How many skills of a category the journey has
type Category struct {
	Name  string
	Count int
}

// What the agent learned, newest first, and how it ties together
type Journey struct {
	Nodes []Node
	// Ties between nodes, each counted from the node that names it
	Edges int
	// Categories of the skills, most first
	Categories []Category
	// What happened along the way, the marks of its timeline, oldest first
	Events []Event
}

// Words of an entry or a skill that tie them, at least four letters long
func tokens(text string) map[string]bool {
	out := map[string]bool{}
	for word := range Words(text) {
		if len(word) >= 4 {
			out[word] = true
		}
	}
	return out
}

// The journey of the profile: the skills with a sign of learning, the agent's own or used, and every entry of the notes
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
	// The skills each word of a skill's name and description is in, read once for every entry
	holding := map[string][]int{}
	for i, skill := range skillNodes {
		for word := range tokens(skill.Name + " " + skill.Detail) {
			holding[word] = append(holding[word], i)
		}
	}
	shared := make([]int, len(skillNodes))
	store := StoreOf(cfg)
	// Each entry is dated by its own writing where the record kept it, otherwise by the last change of its file
	stamps := store.Written()
	for _, target := range Targets() {
		path := store.Path(target)
		file := store.file(target)
		for _, entry := range file.entries {
			when, stamped := stamps[target+":"+fingerprint(entry)]
			if !stamped {
				when = file.modified
			}
			node := Node{ID: target + ":" + fingerprint(entry), Kind: NodeMemory, Name: strs.Clip(FirstLine(entry), 80), Detail: entry,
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
	// A skill may name as related one the journey does not hold, such as one never used, or itself, neither of which ties it to another
	// node, so both are left out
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

// When a skill was learned: made, otherwise first seen, otherwise its file's time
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

// First line of the text, trimmed
func FirstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}

// Short digest of an entry that names it however the file around it changes
func fingerprint(entry string) string {
	sum := sha256.Sum256([]byte(entry))
	return hex.EncodeToString(sum[:6])
}

// Refusal of a node that is no longer there
var ErrNoNode = errors.New("That is no longer there. Open the journey again.")

// The file and entry a memory node names, the entry found by its fingerprint
func entryOf(cfg *config.Config, id string) (string, string, error) {
	target, print, ok := strings.Cut(id, ":")
	if !ok || target != Notes && target != User {
		return "", "", ErrNoNode
	}
	for _, entry := range StoreOf(cfg).file(target).entries {
		if fingerprint(entry) == print {
			return target, entry, nil
		}
	}
	return "", "", ErrNoNode
}

// The skill a skill node names, and its SKILL.md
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

// Most bytes of a SKILL.md the journey reads: the most characters a skill may hold, each in its longest encoding
const maxSkill = skills.MaxContent * utf8.UTFMax

// The whole text of a node: the entry of the notes, or the SKILL.md of the skill. Whether it is a skill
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
			return "", true, errors.New(name + " is over the skill size limit, so it is not shown here. Open " + fsx.Tilde(path) +
				" in an editor instead.")
		}
		return string(data), true, nil
	}
	_, entry, err := entryOf(cfg, id)
	return entry, false, err
}

// Puts the text in place of the node, as the user wrote it: the whole SKILL.md of a skill through the skill tools, so the change is logged,
// or the entry of the notes. What the store answered for an entry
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
	target, entry, err := entryOf(cfg, id)
	if err != nil {
		return Result{}, err
	}
	return StoreOf(cfg).Set(ctx, target, entry, text)
}

// Removes the node: the entry from the notes, or the skill to the archive, a pinned skill left as it is. What became of it for a skill,
// what the store answered for an entry
func (m *Memory) DeleteNode(ctx context.Context, cfg *config.Config, id string) (string, Result, error) {
	if strings.HasPrefix(id, NodeSkill+":") {
		name, _, err := m.skillOf(cfg, id)
		if err != nil {
			return "", Result{}, err
		}
		scope := m.skills.Scope(cfg, "")
		if record, _ := scope.Record(name); record != nil && record.Pinned {
			return "", Result{}, errors.New(name + " is pinned. Unpin it on the Curator screen first.")
		}
		if _, err := scope.Archive(skills.As(ctx, skills.ActorUser), name); err != nil {
			return "", Result{}, errors.New(strs.Sentence(err.Error()))
		}
		return name + " is archived. Restore it on the Curator screen any time.", Result{}, nil
	}
	target, entry, err := entryOf(cfg, id)
	if err != nil {
		return "", Result{}, err
	}
	result, err := StoreOf(cfg).Remove(ctx, target, entry)
	return "Removed.", result, err
}
