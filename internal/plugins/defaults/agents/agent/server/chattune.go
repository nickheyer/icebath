package server

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	filesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/files/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
)

// Has the session of a chat follow what the rules of its chat say from now on. The instructions are kept as the session's own setting
// and added to what the agent is told from the next reply on, and the skills are the ones its prompt loads, each taking the place of what
// the rules said before. The session is held to the model of the rules when they name another than they last did, and takes the model of
// new sessions again once they name none, so a model the person picks in the chat holds until the rules change. A model that cannot be
// used leaves the session's model as it is and is returned as the error, the rest of the rules still followed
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
	allowed, _ := own[filesconfig.WriteSafeRoot].(string)
	folders, err := filesconfig.JobFolders(tuning.Writable)
	if err != nil {
		return err
	}
	writable, _ := filesconfig.JobSettings(folders)[filesconfig.WriteSafeRoot].(string)
	r.mu.Lock()
	loaded := slices.Clone(r.skills)
	r.mu.Unlock()
	if told == instructions && routed == held && slices.Equal(loaded, names) && allowed == writable {
		return nil
	}
	values := map[string]any{agentconfig.ChatInstructions: nil, agentconfig.ChatModel: nil, filesconfig.WriteSafeRoot: nil}
	if instructions != "" {
		values[agentconfig.ChatInstructions] = instructions
	}
	if writable != "" {
		values[filesconfig.WriteSafeRoot] = writable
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
