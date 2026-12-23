package server

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// Tune applies chat-level instructions, writable paths, skills, and model overrides to a session.
// Model overrides apply only when the chat's configured model changes, preserving explicit user picks. Invalid models leave the model unchanged and return an error.
func (c Chats) Tune(ctx context.Context, session string, tuning gateway.Tuning) error {
	a := c.Agent
	r, err := a.run(session)
	if err != nil {
		return err
	}
	instructions, names := strings.TrimSpace(tuning.Instructions), skillNames(tuning.Skills)
	provider, model := strings.TrimSpace(tuning.Provider), strings.TrimSpace(tuning.Model)
	held := ""
	if provider != "" || model != "" {
		held = provider + "\n" + model
	}
	own := r.own()
	told, _ := own[agentconfig.ChatInstructions].(string)
	routed, _ := own[agentconfig.ChatModel].(string)
	allowed, _ := own[toolsconfig.WriteSafeRoot].(string)
	folders, err := toolsconfig.JobFolders(tuning.Writable)
	if err != nil {
		return err
	}
	writable, _ := toolsconfig.JobSettings(folders)[toolsconfig.WriteSafeRoot].(string)
	r.mu.Lock()
	loaded := slices.Clone(r.skills)
	r.mu.Unlock()
	if told == instructions && routed == held && slices.Equal(loaded, names) && allowed == writable {
		return nil
	}
	values := map[string]any{agentconfig.ChatInstructions: nil, agentconfig.ChatModel: nil, toolsconfig.WriteSafeRoot: nil}
	if instructions != "" {
		values[agentconfig.ChatInstructions] = instructions
	}
	if writable != "" {
		values[toolsconfig.WriteSafeRoot] = writable
	}
	if routed != "" {
		values[agentconfig.ChatModel] = routed
	}
	var refused error
	switch {
	case routed == held:
	case held == "":
		values[agentconfig.ChatModel], values[agentconfig.Provider], values[agentconfig.Model] = nil, nil, nil
	default:
		route, _, err := a.modelValues(ctx, r, provider, model)
		if err != nil {
			refused = err
			break
		}
		maps.Copy(values, route)
		values[agentconfig.ChatModel] = held
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	merged, err := a.storeOwn(ctx, r, values)
	if err != nil {
		return err
	}
	var skills any
	if len(names) > 0 {
		skills = names
	}
	if err := store.Update(ctx, session, sessions.Change{ModelConfig: map[string]any{skillsKey: skills}}); err != nil {
		return err
	}
	r.mu.Lock()
	r.overrides, r.skills = merged, names
	r.mu.Unlock()
	a.changed(r)
	return refused
}
