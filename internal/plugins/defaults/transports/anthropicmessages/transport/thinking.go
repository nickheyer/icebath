package transport

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// defaultOutputLimit is the default max_tokens cap used when no model limit is configured.
const defaultOutputLimit = 128_000

// fingerprint hashes a signed thinking or redacted_thinking block.
func fingerprint(block map[string]any) string {
	kind, _ := block["type"].(string)
	field := "signature"
	switch kind {
	case "thinking":
	case "redacted_thinking":
		field = "data"
	default:
		return ""
	}
	value, _ := block[field].(string)
	if value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(kind + "\x00" + value))
	return hex.EncodeToString(sum[:])
}

// rejections tracks and caches thinking signatures rejected per session.
type rejections struct {
	dir string
	mu  sync.Mutex
	// Keyed by session ID.
	sessions map[string]map[string]bool
}

func (r *rejections) path(session string) string {
	sum := sha256.Sum256([]byte(session))
	return filepath.Join(r.dir, "anthropic", "rejected-thinking", hex.EncodeToString(sum[:12])+".json")
}

// loadLocked returns or initializes the session fingerprint map; caller must hold r.mu.
func (r *rejections) loadLocked(session string) map[string]bool {
	if r.sessions == nil {
		r.sessions = map[string]map[string]bool{}
	}
	if known, ok := r.sessions[session]; ok {
		return known
	}
	known := map[string]bool{}
	if raw, err := os.ReadFile(r.path(session)); err == nil {
		var list []string
		if json.Unmarshal(raw, &list) == nil {
			for _, fp := range list {
				known[fp] = true
			}
		}
	}
	r.sessions[session] = known
	return known
}

// of returns a snapshot copy of rejected thinking fingerprints for session.
func (r *rejections) of(session string) map[string]bool {
	if session == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.loadLocked(session))
}

// add records rejected thinking fingerprints for session and persists them.
func (r *rejections) add(session string, fingerprints []string) {
	if session == "" || len(fingerprints) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	known := r.loadLocked(session)
	for _, fp := range fingerprints {
		known[fp] = true
	}
	list := make([]string, 0, len(known))
	for fp := range known {
		list = append(list, fp)
	}
	slices.Sort(list)
	raw, _ := json.Marshal(list)
	if err := fsx.Write(r.path(session), raw, 0o600); err != nil {
		log.Debug().Err(err).Msg("Failed to persist rejected thinking fingerprints for session")
	}
}

// strip removes rejected (or all, if every is true) signed thinking blocks from messages.
func strip(messages []map[string]any, refused map[string]bool, every bool) ([]string, int) {
	var sent []string
	removed := 0
	for _, message := range messages {
		content, ok := message["content"].([]any)
		if !ok || message["role"] != "assistant" {
			continue
		}
		kept := content[:0:0]
		for _, b := range content {
			block, _ := b.(map[string]any)
			if fp := fingerprint(block); fp != "" {
				if every || refused[fp] {
					removed++
					continue
				}
				sent = append(sent, fp)
			}
			kept = append(kept, b)
		}
		if len(kept) == 0 {
			kept = []any{textBlock(emptyText)}
		}
		message["content"] = kept
	}
	return sent, removed
}

// signatureRefused reports whether failure indicates the API rejected a replayed thinking signature.
func signatureRefused(failure *provider.APIError) bool {
	if failure == nil || failure.StatusCode != 400 {
		return false
	}
	text := strings.ToLower(failure.Message + " " + fmt.Sprint(failure.Err))
	return strings.Contains(text, "thinking_signature_invalid") || strings.Contains(text, "thinking") && anyIn(text, "signature",
		"cannot be modified", "must remain as they "+"were") || strings.Contains(text, "redacted_thinking") && strings.Contains(text, "invalid")
}

// anyIn reports whether text contains any of phrases.
func anyIn(text string, phrases ...string) bool {
	for _, phrase := range phrases {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

// fieldReplayedThinking is the refusal key for replayed thinking blocks in Facts.Refused.
const fieldReplayedThinking = "messages.content.thinking"

// readThinking translates thinking-related 400 errors into transport lessons.
func readThinking(failure *provider.APIError, sent map[string]any, facts provider.Facts) []transport.Lesson {
	text := strings.ToLower(failure.Message + " " + fmt.Sprint(failure.Err))
	if failure.StatusCode != http.StatusBadRequest || signatureRefused(failure) || !anyIn(text, "not supported", "unsupported", "not allowed",
		"not permitted", "invalid", "does not support", "is not available") {
		return nil
	}
	thinking, _ := sent[provider.FieldThinking].(map[string]any)
	asked := strings.ToLower(transport.Text(thinking["type"]))
	switch {
	case asked == "enabled" && anyIn(text, "thinking.type.enabled", "budget_tokens", "type \"enabled\"", "type 'enabled'", "'enabled'"):
		return []transport.Lesson{{Field: provider.FieldThinkingBudget, Remedy: provider.RemedyDrop}}
	case asked == "adaptive" && anyIn(text, "thinking.type.adaptive", "adaptive"):
		return []transport.Lesson{{Field: provider.FieldOutputEffort, Remedy: provider.RemedyDrop}}
	case asked == "disabled" && anyIn(text, "thinking.type.disabled", "disabled"):
		return []transport.Lesson{{Field: provider.FieldThinking, Remedy: provider.RemedyOn}}
	}
	if anyIn(text, "thinking block", "redacted_thinking", "thinking content", "type 'thinking'", "type \"thinking\"", "`thinking`") &&
		anyIn(text, "messages", "content", "block") && replaysThinking(sent) && facts.Sends(fieldReplayedThinking) {
		return []transport.Lesson{{Field: fieldReplayedThinking, Remedy: provider.RemedyDrop}}
	}
	return nil
}

// replaysThinking reports whether any replayed assistant turn in body contains a thinking block.
func replaysThinking(body map[string]any) bool {
	messages, _ := body["messages"].([]any)
	for _, m := range messages {
		message, _ := m.(map[string]any)
		content, _ := message["content"].([]any)
		if message["role"] == "assistant" && hasKind(content, thinkingTypes) {
			return true
		}
	}
	return false
}
