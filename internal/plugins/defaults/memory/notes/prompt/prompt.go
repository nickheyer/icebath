// The parts of the system prompt about memory: what belongs there, the notes as they were when the session started, and what the outside
// service of the profile says of itself
package prompt

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/memory"
	notestools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/memory/notes/tools"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/skills"
)

type sections struct {
	memory *memory.Registry
}

func Register(registry *prompt.Registry, host *memory.Registry) {
	registry.Register(sections{memory: host})
}

// Guidance on what belongs in memory, for the files that are on and whether skills can be written
func guidance(notes, user, skills bool) string {
	if !notes && !user {
		return ""
	}
	frame := "You have a lasting profile of the user, carried across sessions and loaded into each new one. Save lasting facts about the " +
		"user with the memory tool, target 'user'. Your own notes are off, so never use target 'memory'. "
	if notes {
		frame = "You have lasting memory, carried across sessions and loaded into each new one. The schema of the memory tool says what " +
			"belongs there. "
	}
	routing := "What you learn about a task (a procedure, a pitfall, the user's preferences and corrections for that kind of work) belongs " +
		"in skills, not in memory, even while you can't write skills. "
	if skills {
		routing = "Skills come first. When you learn something while doing a task (a procedure, a pitfall, the user's preferences and " +
			"corrections for that kind of work), write it into the skill you used or made for the task with skill_manage, where it loads " +
			"only when it is needed. "
	}
	return frame + routing + "Memory is for facts that hold in every session whatever the task: who the user is, facts of the environment, " +
		"conventions with no task of their own. It has a hard limit of characters, so when it fills, replace or merge stale entries rather " +
		"than skip the save. Write entries as facts, never as instructions to yourself: 'The user prefers short answers' is right, 'Always " +
		"answer briefly' is wrong, as a later session reads an instruction as an order that can override what the user asks then. A fact " +
		"stale within a week belongs in the session's history, and a procedure belongs in a skill."
}

func (s sections) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env.IgnoreRules {
		return nil, nil
	}
	cfg := env.Config
	store := memory.StoreOf(cfg)
	var out []prompt.Section
	if env.Offers(notestools.Name) {
		if text := guidance(store.Enabled(memory.Notes), store.Enabled(memory.User), env.Offers(skills.ManageTool)); text != "" {
			out = append(out, prompt.Section{Tier: prompt.Stable, Name: "memory guidance", Text: text})
		}
	}
	// The notes are frozen for the session as it started: a write lands on disk and in the next session's prompt, so the prompt the
	// provider caches stays the same
	blocks := env.Kept("memory", func() string {
		var parts []string
		for _, target := range []string{memory.Notes, memory.User} {
			if store.Enabled(target) {
				if block := store.Block(target); block != "" {
					parts = append(parts, block)
				}
			}
		}
		return strings.Join(parts, "\n\n")
	})
	if blocks != "" {
		out = append(out, prompt.Section{Tier: prompt.Kept, Name: "memory", Text: blocks})
	}
	// What the outside service says of itself comes from the profile's settings, so a prompt built to be looked at opens no service
	host := s.memory.Host()
	if kind, ok := host.Uses(cfg); ok && kind.Prompt != nil {
		if text := env.Kept("memory service", func() string { return kind.Prompt(host.Own(cfg)) }); text != "" {
			out = append(out, prompt.Section{Tier: prompt.Kept, Name: "memory service", Text: text})
		}
	}
	return out, nil
}
