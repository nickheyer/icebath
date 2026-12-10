package server

import (
	"context"
	"encoding/json"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Keys of the model settings of a session that record what its stored prompt was built for, under which refresh count and on which surface
const (
	promptKey   = "_prompt_key"
	promptEpoch = "_prompt_epoch"
	// Length of the start of the stored prompt that stays the same from session to session
	promptStatic = "_prompt_static"
	// Surface the stored prompt was built on, whose hints and Platform line it carries
	promptSurface = "_prompt_surface"
)

// What a session's model settings record of the prompt it stored
type promptRecord struct {
	Key     string `json:"_prompt_key"`
	Epoch   int64  `json:"_prompt_epoch"`
	Static  int    `json:"_prompt_static"`
	Surface string `json:"_prompt_surface"`
}

// What the session's model settings record of the prompt it stored, nil when they record none
func promptRecordOf(session *sessionsv1.Session) *promptRecord {
	var record promptRecord
	if session.GetModelConfig() == "" || json.Unmarshal([]byte(session.GetModelConfig()), &record) != nil || record.Key == "" {
		return nil
	}
	return &record
}

// Prompt the session stored on an earlier run, so the provider's prompt cache still holds it, and whether the session stored a prompt at
// all. The prompt is nil when there is none, it was built for something else, or a refresh asked for a new one since
func (a *Agent) storedPrompt(ctx context.Context, store sessions.Store, settings *config.Config, id string, record *promptRecord, key string,
	epoch int64, client *tools.Client) (*system, bool) {
	if record == nil {
		// A prompt stored without its record, where the second write failed, still makes the session one that started before
		text, err := store.SystemPrompt(ctx, id)
		return nil, err == nil && text != ""
	}
	switch {
	case record.Key != key:
		log.Info().Str("session", id).Msg("The session's stored system prompt was built for another model, folder, set of tools or setting, so it is built again")
		return nil, true
	case record.Epoch != epoch:
		log.Info().Str("session", id).Int64("refresh", epoch).Msg("A refresh of the session's prompt was asked for, so it is built again from the current sources")
		return nil, true
	}
	text, err := store.SystemPrompt(ctx, id)
	if err != nil || text == "" {
		log.Warn().Str("session", id).Err(err).Msg("The session's stored system prompt could not be read, so it is built again and the provider's prompt cache misses until it is stored")
		return nil, true
	}
	prefill, err := agentprompt.Prefill(settings, client)
	if err != nil {
		return nil, true
	}
	built := &system{key: key, text: text, prefill: prefill, epoch: epoch, surface: record.Surface, saved: true}
	if record.Static > 0 && record.Static <= len(text) {
		built.static = text[:record.Static]
	}
	return built, true
}

// Stores the prompt built for the session with the tools it offers, what it was built for, the refresh count it answers and the surface
// it was built on. Whether the store took both
func (a *Agent) keepPrompt(ctx context.Context, store sessions.Store, id string, built *system, offered []string) bool {
	// The prompt built is kept though the turn it was built for was stopped since
	ctx = context.WithoutCancel(ctx)
	if err := store.SetSystemPrompt(ctx, id, built.text, offered); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Could not store the session's system prompt, so it is stored again on the next turn")
		return false
	}
	if err := store.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{promptKey: built.key, promptEpoch: built.epoch,
		promptStatic: len(built.static), promptSurface: built.surface}}); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Could not record what the session's system prompt was built for, so it is recorded again on the next turn")
		return false
	}
	return true
}
