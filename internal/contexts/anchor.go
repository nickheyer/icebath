package contexts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// AnchorKey is the session model-config key storing the persisted usage anchor.
const AnchorKey = "_usage_anchor"

// Anchor records provider-reported token usage and prefix fingerprints for incremental context size estimation.
type Anchor struct {
	Prompt     int    `json:"prompt_tokens"`
	Completion int    `json:"completion_tokens"`
	Count      int    `json:"base_count"`
	LastRole   string `json:"base_last_role"`
	Last       string `json:"base_last_fp"`
	Prefix     string `json:"base_prefix_fp"`
}

// fingerprint hashes the model-visible fields of message m.
func fingerprint(m *sessionsv1.Message) string {
	if m == nil {
		return ""
	}
	payload := map[string]any{"role": Role(m)}
	if m.GetText() != "" {
		payload["content"] = m.GetText()
	}
	if m.GetSent() != "" {
		payload["api_content"] = m.GetSent()
	}
	if m.GetToolCallId() != "" {
		payload["tool_call_id"] = m.GetToolCallId()
	}
	if calls := m.GetToolCalls(); len(calls) > 0 {
		var listed []map[string]string
		for _, call := range calls {
			listed = append(listed, map[string]string{"id": call.GetId(), "name": call.GetName(), "arguments": call.GetArguments()})
		}
		payload["tool_calls"] = listed
	}
	data, _ := json.Marshal(payload)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// prefix hashes the role and fingerprint of the first count messages, returning "" if fewer exist.
func prefix(messages []*sessionsv1.Message, count int) string {
	if count <= 0 || len(messages) < count {
		return ""
	}
	parts := make([][2]string, count)
	for i, m := range messages[:count] {
		parts[i] = [2]string{Role(m), fingerprint(m)}
	}
	data, _ := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Capture builds an Anchor from a provider usage report and message slice, returning nil if prompt <= 0 or messages is empty.
func Capture(prompt, completion int, messages []*sessionsv1.Message) *Anchor {
	if prompt <= 0 || len(messages) == 0 {
		return nil
	}
	last := messages[len(messages)-1]
	return &Anchor{Prompt: prompt, Completion: max(completion, 0), Count: len(messages), LastRole: Role(last), Last: fingerprint(last),
		Prefix: prefix(messages, len(messages))}
}

// matches reports whether messages still begin with the exact prefix recorded by the anchor.
func (a *Anchor) matches(messages []*sessionsv1.Message) bool {
	if a == nil || a.Count <= 0 || len(messages) < a.Count {
		return false
	}
	base := messages[a.Count-1]
	return Role(base) == a.LastRole && a.Last != "" && fingerprint(base) == a.Last && a.Prefix != "" && prefix(messages, a.Count) == a.Prefix
}

// since returns the index of the first message after the anchored prefix (skipping its assistant reply) and whether the anchor matches.
func (a *Anchor) since(messages []*sessionsv1.Message) (int, bool) {
	if !a.matches(messages) {
		return 0, false
	}
	start := a.Count
	if start < len(messages) && messages[start].GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
		start++
	}
	return start, true
}

// Delta returns messages appended after the anchored request/reply pair and whether the anchor still matches.
func (a *Anchor) Delta(messages []*sessionsv1.Message) ([]*sessionsv1.Message, bool) {
	start, ok := a.since(messages)
	if !ok {
		return nil, false
	}
	return messages[start:], true
}

// Tokens estimates total prompt tokens by adding the anchored count and Estimate over delta messages.
// Returns the token count, whether the anchor matched, and whether any delta messages were estimated.
func (a *Anchor) Tokens(messages []*sessionsv1.Message, image int, replayed []int) (int, bool, bool) {
	start, ok := a.since(messages)
	if !ok {
		return 0, false, false
	}
	if len(replayed) == len(messages) {
		replayed = replayed[start:]
	} else {
		replayed = nil
	}
	delta := messages[start:]
	return a.Prompt + a.Completion + Estimate(delta, image, replayed), true, len(delta) > 0
}

// SaveAnchor persists anchor into the session's model config, or clears it when anchor is nil.
func SaveAnchor(ctx context.Context, store sessions.Store, session string, anchor *Anchor) {
	if store == nil || session == "" {
		return
	}
	var value any
	if anchor != nil {
		value = map[string]any{"prompt_tokens": anchor.Prompt, "completion_tokens": anchor.Completion, "base_count": anchor.Count,
			"base_last_role": anchor.LastRole, "base_last_fp": anchor.Last, "base_prefix_fp": anchor.Prefix}
	}
	if err := store.Update(ctx, session, sessions.Change{ModelConfig: map[string]any{AnchorKey: value}}); err != nil {
		log.Debug().Str("session", session).Err(err).Msg("usage anchor persist failed")
	}
}

// LoadAnchor loads a persisted anchor if it still matches the prefix of messages, clearing stale anchors and returning nil otherwise.
func LoadAnchor(ctx context.Context, store sessions.Store, session string, messages []*sessionsv1.Message) *Anchor {
	if store == nil || session == "" || len(messages) == 0 {
		return nil
	}
	record, err := store.Get(ctx, session)
	if err != nil || record.GetModelConfig() == "" {
		return nil
	}
	var config map[string]any
	if json.Unmarshal([]byte(record.GetModelConfig()), &config) != nil {
		return nil
	}
	raw, ok := config[AnchorKey].(map[string]any)
	if !ok {
		return nil
	}
	anchor := &Anchor{Prompt: cast.ToInt(raw["prompt_tokens"]), Completion: max(cast.ToInt(raw["completion_tokens"]), 0), Count: cast.ToInt(raw["base_count"]),
		LastRole: cast.ToString(raw["base_last_role"]), Last: cast.ToString(raw["base_last_fp"]), Prefix: cast.ToString(raw["base_prefix_fp"])}
	if anchor.Prompt <= 0 || anchor.Count <= 0 || anchor.Last == "" || anchor.Prefix == "" {
		return nil
	}
	if !anchor.matches(messages) {
		SaveAnchor(ctx, store, session, nil)
		return nil
	}
	return anchor
}
