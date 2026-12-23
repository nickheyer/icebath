package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TriageTask is the helper model task that scores collected items for triage, and TriageTool is the agent tool that runs it.
const (
	TriageTask = "monitor"
	TriageTool = "triage_items"
)

// Triage output formats.
const (
	TriageText = "text"
	TriageJSON = "json"
)

// Triage scoring defaults and limits.
const (
	triageThreshold = 7
	// triageView caps the characters of one item shown to the scoring model.
	triageView = 1200
	// triageBatch caps the items scored in one call, so the prompt and the scores it returns stay within triageTokens.
	triageBatch  = 50
	triageTokens = 4096
)

// triageIDs and triageViews list the item fields used to identify an item and to show it compactly to the scoring model.
var (
	triageIDs   = []string{"id", "guid", "message_id", "url", "link"}
	triageViews = []string{"title", "subject", "summary", "text", "body", "from", "sender", "url"}
)

// helpers holds the registries used to call helper models outside a session.
type helpers struct {
	tasks       *auxiliary.Registry
	providers   *provider.Registry
	transports  *transport.Registry
	credentials *credentials.Registry
}

// Helping hands the scheduler the registries it uses to call the triage helper model.
func (s *Scheduler) Helping(tasks *auxiliary.Registry, providers *provider.Registry, transports *transport.Registry,
	credentials *credentials.Registry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.helpers = helpers{tasks: tasks, providers: providers, transports: transports, credentials: credentials}
}

// Tasks returns the triage helper model task.
func (s *Scheduler) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: TriageTask, Title: "Watch scoring", About: "Model that scores items collected by scheduled watches",
		Order: 72, Timeout: 120}}
}

// triageOf validates a triage stage, returning nil when its criteria are empty (which clears the stage).
func triageOf(t Triage) (*Triage, error) {
	t.Criteria, t.Format = strings.TrimSpace(t.Criteria), strings.ToLower(strings.TrimSpace(t.Format))
	if t.Criteria == "" {
		return nil, nil
	}
	if t.Threshold == 0 {
		t.Threshold = triageThreshold
	}
	if t.Threshold < 0 || t.Threshold > 10 {
		return nil, fmt.Errorf("Triage threshold must be from 0 to 10, not %d.", t.Threshold)
	}
	switch t.Format {
	case "":
		t.Format = TriageText
	case TriageText, TriageJSON:
	default:
		return nil, fmt.Errorf("Triage format must be text or json, not %q.", t.Format)
	}
	return &t, nil
}

// Scored is one triaged item at or above the threshold.
type Scored struct {
	ID     string         `json:"id"`
	Score  int            `json:"score"`
	Reason string         `json:"reason,omitempty"`
	Item   map[string]any `json:"item"`
}

// TriageItems parses raw as JSON items (a list, an object with an items list, or a single object), scores them against criteria with
// the triage helper model in batches of triageBatch, and returns the items scoring at least threshold rendered in format. An empty result means
// nothing matters, so the caller stays silent. A scoring failure is an error so important items are never dropped quietly.
func (s *Scheduler) TriageItems(ctx context.Context, cfg *config.Config, raw string, stage Triage) (string, error) {
	t, err := triageOf(stage)
	if err != nil {
		return "", err
	}
	if t == nil {
		return "", errors.New("Triage needs a rule describing which items matter.")
	}
	items, err := triageInput(raw)
	if err != nil || len(items) == 0 {
		return "", err
	}
	s.mu.Lock()
	h := s.helpers
	s.mu.Unlock()
	if h.tasks == nil {
		return "", errors.New("Helper models are unavailable here, so the items could not be scored.")
	}
	client := &auxiliary.Client{Tasks: h.tasks, Config: cfg, Providers: h.providers, Transports: h.transports, Credentials: h.credentials}
	zero := 0.0
	var kept []Scored
	// Items are scored in batches, so a long list is scored whole instead of overflowing one call.
	for start := 0; start < len(items); start += triageBatch {
		batch := items[start:min(start+triageBatch, len(items))]
		answer, err := client.Complete(ctx, auxiliary.Request{Task: TriageTask,
			Messages: auxiliary.Prompt(triageSystem, triagePrompt(batch, t.Criteria)), MaxTokens: triageTokens, Temperature: &zero,
			Format: triageFormat()})
		if err != nil {
			return "", fmt.Errorf("Scoring the items failed: %s", strs.Full(err.Error()))
		}
		scores, err := triageScores(answer, len(batch))
		if err != nil {
			return "", err
		}
		for i, item := range batch {
			if score, ok := scores[i]; ok && *score.Score >= t.Threshold {
				kept = append(kept, Scored{ID: triageID(item, start+i), Score: *score.Score, Reason: score.Reason, Item: item})
			}
		}
	}
	if len(kept) == 0 {
		return "", nil
	}
	if t.Format == TriageJSON {
		out, err := json.MarshalIndent(kept, "", "  ")
		return string(out), err
	}
	return triageText(kept), nil
}

// triageInput parses the items to score. Blank input has no items.
func triageInput(raw string) ([]map[string]any, error) {
	raw = strings.TrimSpace(strings.TrimPrefix(raw, "\ufeff"))
	if raw == "" {
		return nil, nil
	}
	var data any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		return nil, fmt.Errorf("Triage input is not valid JSON: %s. Print a JSON list of items or an object with an items list.", strs.Full(err.Error()))
	}
	var list []any
	switch value := data.(type) {
	case map[string]any:
		inner, ok := value["items"].([]any)
		if !ok {
			return []map[string]any{value}, nil
		}
		list = inner
	case []any:
		list = value
	default:
		return nil, errors.New("Triage input must be a JSON list of items or an object with an items list.")
	}
	items := make([]map[string]any, 0, len(list))
	for _, entry := range list {
		if item, ok := entry.(map[string]any); ok {
			items = append(items, item)
		}
	}
	return items, nil
}

// triageID returns the first identifying field of item, or item-<index> when it has none.
func triageID(item map[string]any, index int) string {
	for _, key := range triageIDs {
		if text := triageString(item[key]); text != "" {
			return text
		}
	}
	return "item-" + strconv.Itoa(index)
}

// triageString formats a scalar item field as text, returning empty for missing or structured values.
func triageString(value any) string {
	switch v := value.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

const triageSystem = "You score items for urgency and importance against the user's rule. Give every item an integer score from 0 " +
	"(irrelevant) to 10 (needs attention now) and a short reason. Score each item on its own merits and never skip one."

// triageFormat is the structured answer the scoring model gives: one score and reason per item index.
var triageFormat = sync.OnceValue(func() *provider.Format {
	return &provider.Format{Name: "triage_scores", Schema: map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"scores"},
		"properties": map[string]any{"scores": map[string]any{"type": "array", "items": map[string]any{
			"type": "object", "additionalProperties": false, "required": []string{"index", "score", "reason"},
			"properties": map[string]any{
				"index":  map[string]any{"type": "integer"},
				"score":  map[string]any{"type": "integer", "minimum": 0, "maximum": 10},
				"reason": map[string]any{"type": "string"},
			}}}}}}
})

// triagePrompt lists the rule and a compact view of each item for the scoring model.
func triagePrompt(items []map[string]any, criteria string) string {
	var b strings.Builder
	b.WriteString("USER IMPORTANCE RULE:\n")
	b.WriteString(criteria)
	b.WriteString("\n\nITEMS:\n")
	for i, item := range items {
		view := map[string]any{}
		for _, key := range triageViews {
			if value, ok := item[key]; ok {
				view[key] = value
			}
		}
		if len(view) == 0 {
			view = item
		}
		data, _ := json.Marshal(view)
		fmt.Fprintf(&b, "[%d] %s\n", i, strs.Head(string(data), triageView))
	}
	b.WriteString("\nReturn one score object per item, using the item's number as its index.")
	return b.String()
}

type triageScore struct {
	Index  *int   `json:"index"`
	Score  *int   `json:"score"`
	Reason string `json:"reason"`
}

// triageScores reads the scores from the model answer, accepting a scores object, a bare list, or either inside code fences.
func triageScores(answer string, count int) (map[int]triageScore, error) {
	text := strings.TrimSpace(auxiliary.Unfence(answer))
	var listed []triageScore
	var wrapped struct {
		Scores []triageScore `json:"scores"`
	}
	switch {
	case json.Unmarshal([]byte(text), &wrapped) == nil && wrapped.Scores != nil:
		listed = wrapped.Scores
	case json.Unmarshal([]byte(text), &listed) == nil:
	default:
		start, end := strings.Index(text, "["), strings.LastIndex(text, "]")
		if start < 0 || end <= start || json.Unmarshal([]byte(text[start:end+1]), &listed) != nil {
			return nil, errors.New("The scoring model did not return item scores, so the items could not be triaged.")
		}
	}
	out := map[int]triageScore{}
	for _, score := range listed {
		if score.Index != nil && score.Score != nil && *score.Index >= 0 && *score.Index < count {
			out[*score.Index] = score
		}
	}
	return out, nil
}

// triageText renders kept items as markdown blocks with their score, title, link and reason.
func triageText(kept []Scored) string {
	blocks := make([]string, 0, len(kept))
	for _, scored := range kept {
		title := strs.Filled(triageString(scored.Item["title"]), triageString(scored.Item["subject"]), triageString(scored.Item["summary"]), scored.ID)
		block := fmt.Sprintf("## [%d/10] %s", scored.Score, title)
		if link := strs.Filled(triageString(scored.Item["url"]), triageString(scored.Item["link"])); link != "" {
			block += "\n" + link
		}
		if scored.Reason != "" {
			block += "\n_" + strings.TrimSpace(scored.Reason) + "_"
		}
		blocks = append(blocks, block)
	}
	return strings.Join(blocks, "\n\n")
}
