package server

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Session model config keys tracking the stored prompt build signature, refresh epoch, and interface surface.
const (
	promptKey   = "_prompt_key"
	promptEpoch = "_prompt_epoch"
	// Bytes each prompt tier takes in the stored prompt, in tier order. The first is the static prefix shared across sessions.
	promptSpans = "_prompt_spans"
	// Interface surface used when building the stored prompt, including its guidance and Platform line.
	promptSurface = "_prompt_surface"
)

// storedPrompt holds the metadata recorded in a session's model config for its stored system prompt.
type promptRecord struct {
	Key     string `json:"_prompt_key"`
	Epoch   int64  `json:"_prompt_epoch"`
	Spans   []int  `json:"_prompt_spans"`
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
func (a *Agent) storedPrompt(ctx context.Context, store sessions.Store, settings *config.Config, id string, bare bool, record *promptRecord, key string,
	epoch int64, client *tools.Client) (*system, bool) {
	if record == nil {
		// A stored prompt without metadata still marks the session as previously initialized.
		text, err := store.SystemPrompt(ctx, id)
		return nil, err == nil && text != ""
	}
	switch {
	case record.Key != key:
		log.Info().Str("session", id).Msg("Stored system prompt key changed, so the prompt is rebuilt")
		return nil, true
	case record.Epoch != epoch:
		log.Info().Str("session", id).Int64("refresh", epoch).Msg("Prompt refresh requested, so the prompt is rebuilt from current sources")
		return nil, true
	}
	text, err := store.SystemPrompt(ctx, id)
	if err != nil || text == "" {
		log.Warn().Str("session", id).Err(err).Msg("Failed to read stored system prompt, so the prompt is rebuilt")
		return nil, true
	}
	prefill, err := a.examples.of(id, bare, settings, client)
	if err != nil {
		return nil, true
	}
	// A prompt whose tiers cannot be told apart could not have a part left out for a provider set not to receive it.
	static, ok := prompt.Cut(text, record.Spans, prompt.Static)
	if !ok {
		log.Info().Str("session", id).Msg("Stored system prompt does not record its parts, so the prompt is rebuilt")
		return nil, true
	}
	return &system{key: key, text: text, spans: record.Spans, static: static, prefill: prefill, epoch: epoch, surface: record.Surface,
		saved: true}, true
}

// heldPrompt returns the session's stored system prompt with the spans recorded for it, for sizing a session that has no built prompt.
func heldPrompt(ctx context.Context, store sessions.Store, id string) (string, []int) {
	text, err := store.SystemPrompt(ctx, id)
	if err != nil || strings.TrimSpace(text) == "" {
		return "", nil
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return text, nil
	}
	if record := promptRecordOf(session); record != nil {
		return text, record.Spans
	}
	return text, nil
}

// keepPrompt persists the built system prompt, offered tools, build key, refresh epoch, and surface, returning whether both writes succeeded.
func (a *Agent) keepPrompt(ctx context.Context, store sessions.Store, id string, built *system, offered []string) bool {
	// Persist the prompt even if the turn that triggered it was cancelled.
	ctx = context.WithoutCancel(ctx)
	if err := store.SetSystemPrompt(ctx, id, built.text, offered); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to store session system prompt, so it is tried again next turn")
		return false
	}
	if err := store.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{promptKey: built.key, promptEpoch: built.epoch,
		promptSpans: built.spans, promptSurface: built.surface}}); err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to save system prompt metadata, so it is tried again next turn")
		return false
	}
	return true
}
