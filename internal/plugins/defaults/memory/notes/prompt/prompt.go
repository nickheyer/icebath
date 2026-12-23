// Package prompt contributes memory guidance, frozen memory snapshots, and external service instructions to the system prompt.
package prompt

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/memory"
	notestools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/memory/notes/tools"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/skills"
)

type sections struct {
	memory *memory.Registry
}

func Register(registry *prompt.Registry, host *memory.Registry) {
	registry.Register(sections{memory: host})
}

// guidance builds memory usage instructions based on enabled stores and skill manageability.
func guidance(notes, user, skills bool) string {
	if !notes && !user {
		return ""
	}
	frame := "You have a persistent user profile loaded into every new session. Save lasting facts about the user using the memory tool " +
		"with target 'user'. Your own notes are disabled, so do not use target 'memory'. "
	if notes {
		frame = "You have persistent memory loaded into every new session. See the memory tool schema for what belongs there. "
	}
	routing := "Task-specific lessons (procedures, pitfalls, preferences, and corrections) belong in skills rather than memory, even if " +
		"skill editing is unavailable. "
	if skills {
		routing = "Skills come first. When you learn task-specific procedures, pitfalls, preferences, or corrections, save them to the " +
			"relevant skill with skill_manage so they load only when needed. "
	}
	return frame + routing + "Memory is for cross-session facts independent of any single task: user identity, environment facts, and " +
		"general conventions. It has a hard character limit, so when full, replace or merge stale entries instead of skipping the save. " +
		"Write entries as facts rather than self-instructions ('The user prefers short answers' is good; 'Always answer briefly' is bad " +
		"because future sessions treat instructions as overrides). Short-lived facts belong in session history, and procedures belong in " +
		"skills."
}

func (s sections) Sections(_ context.Context, env *prompt.Env) ([]prompt.Section, error) {
	if env.IgnoreRules || memory.Hosted(env.Config) {
		return nil, nil
	}
	cfg := env.Config
	store := s.memory.StoreOf(cfg)
	var out []prompt.Section
	if env.Offers(notestools.Name) {
		if text := guidance(store.Enabled(memory.Notes), store.Enabled(memory.User), env.Offers(skills.ManageTool)); text != "" {
			out = append(out, prompt.Section{Tier: prompt.Stable, Name: "memory guidance", Text: text})
		}
	}
	// Freeze memory blocks for the session lifetime to preserve provider prompt caching; writes appear in future sessions.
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
	// Build external memory service prompt text from profile config without opening the service.
	host := s.memory.Host()
	if kind, ok := host.Uses(cfg); ok && kind.Prompt != nil {
		if text := env.Kept("memory service", func() string { return kind.Prompt(host.Own(cfg)) }); text != "" {
			out = append(out, prompt.Section{Tier: prompt.Kept, Name: "memory service", Text: text})
		}
	}
	return out, nil
}
