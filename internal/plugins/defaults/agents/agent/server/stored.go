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

// Session model config keys tracking the stored prompt build signature, refresh epoch, and interface surface.
const (
	promptKey   = "_prompt_key"
	promptEpoch = "_prompt_epoch"
	// Length of the static system prompt prefix shared across sessions.
	promptStatic = "_prompt_static"
	// Interface surface used when building the stored prompt, including its guidance and Platform line.
	promptSurface = "_prompt_surface"
)

// storedPrompt holds the metadata recorded in a session's model config for its stored system prompt.
type promptRecord struct {
	Key     string `json:"_prompt_key"`
	Epoch   int64  `json:"_prompt_epoch"`
	Static  int    `json:"_prompt_static"`
	Surface string `json:"_prompt_surface"`
}

// readPromptMeta returns the stored prompt metadata from a session's model config, or nil if absent.
func promptRecordOf(session *sessionsv1.Session) *promptRecord {
	var record promptRecord
	if session.GetModelConfig() == "" || json.Unmarshal([]byte(session.GetModelConfig()), &record) != nil || record.Key == "" {
		return nil
	}
	return &record
}

// storedPrompt loads the reusable system prompt for the session if its build key and epoch still match, returning nil and whether any prior prompt existed.
func (a *Agent) storedPrompt(ctx context.Context, store sessions.Store, settings *config.Config, id string, record *promptRecord, key string,
	epoch int64, client *tools.Client) (*system, bool) {
	if record == nil {
		// A stored prompt without metadata still marks the session as previously initialized.
		text, err := store.SystemPrompt(ctx, id)
		return nil, err == nil && text != ""
	}
	switch {
	case record.Key != key:
		log.Info().Str("session", id).Msg("Stored system prompt key changed; rebuilding")
		return nil, true
	case record.Epoch != epoch:
		log.Info().Str("session", id).Int64("refresh", epoch).Msg("Prompt refresh requested; rebuilding from current sources")
		return nil, true
	}
	text, err := store.SystemPrompt(ctx, id)
	if err != nil || text == "" {
		log.Warn().Str("session", id).Err(err).Msg("Failed to read stored system prompt; rebuilding")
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

// keepPrompt persists the built system prompt, offered tools, build key, refresh epoch, and surface, returning whether both writes succeeded.
func (a *Agent) keepPrompt(ctx context.Context, store sessions.Store, id string, built *system, offered []string) bool {
	// Persist the prompt even if the turn that triggered it was cancelled.
	ctx = context.WithoutCancel(ctx)
	if err := store.SetSystemPrompt(ctx, id, built.text, offered); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to store session system prompt; will retry next turn")
		return false
	}
	if err := store.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{promptKey: built.key, promptEpoch: built.epoch,
		promptStatic: len(built.static), promptSurface: built.surface}}); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to save system prompt metadata; will retry next turn")
		return false
	}
	return true
}
