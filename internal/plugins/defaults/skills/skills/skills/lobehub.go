package skills

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const lobeHubIndex = "https://chat-agents.lobehub.com/index.json"

// lobehub queries the LobeHub agent marketplace, converting agents into SKILL.md bundles.
type lobehub struct {
	r      *run
	once   sync.Once
	agents []lobeAgent
}

type lobeMeta struct {
	Title       web.Text  `json:"title"`
	Description web.Text  `json:"description"`
	Tags        web.Texts `json:"tags"`
}

type lobeAgent struct {
	Identifier web.Text  `json:"identifier"`
	Meta       *lobeMeta `json:"meta"`
	// Fallback fields when meta is nil.
	lobeMeta
	Config struct {
		SystemRole web.Text `json:"systemRole"`
	} `json:"config"`
}

// about returns the agent's metadata, preferring Meta when present.
func (a lobeAgent) about() lobeMeta {
	if a.Meta != nil {
		return *a.Meta
	}
	return a.lobeMeta
}

func (a lobeAgent) title() string {
	if title := string(a.about().Title); title != "" {
		return title
	}
	return string(a.Identifier)
}

func (l *lobehub) ID() string { return "lobehub" }

// list returns cached or fetched LobeHub agents.
func (l *lobehub) list(ctx context.Context) []lobeAgent {
	l.once.Do(func() {
		var raw json.RawMessage
		if !l.r.cached("lobehub_index", cacheTTL, &raw) {
			var ok bool
			if raw, ok = lobeHubRaw(ctx, &l.r.reach, lobeHubIndex); !ok {
				return
			}
			l.r.keep("lobehub_index", raw)
		}
		l.agents = lobeAgents(raw)
	})
	return l.agents
}

// lobeHubRaw fetches raw JSON from the LobeHub index endpoint.
func lobeHubRaw(ctx context.Context, at *reach, address string) (json.RawMessage, bool) {
	var raw json.RawMessage
	if !at.getJSON(ctx, address, request{timeout: 30 * time.Second}, &raw) || !web.Holds(raw) {
		return nil, false
	}
	return raw, true
}

// lobeAgents decodes agents from either a top-level array or an {"agents": ...} object.
func lobeAgents(raw json.RawMessage) []lobeAgent {
	var agents []lobeAgent
	var wrapped struct {
		Agents []lobeAgent `json:"agents"`
	}
	if json.Unmarshal(raw, &agents) != nil && json.Unmarshal(raw, &wrapped) == nil {
		agents = wrapped.Agents
	}
	return agents
}

// lobeHubCatalog fetches all LobeHub agents as Meta entries; whole is false on failure or empty response.
func lobeHubCatalog(ctx context.Context, at *reach, address string) (results []Meta, whole bool) {
	raw, ok := lobeHubRaw(ctx, at, address)
	if !ok {
		return nil, false
	}
	for _, a := range lobeAgents(raw) {
		results = append(results, lobeEntry(a))
	}
	return results, len(results) > 0
}

func lobeMetaOf(a lobeAgent, name, description string) Meta {
	return Meta{Name: name, Description: description, Source: "lobehub", Identifier: "lobehub/" + name, Trust: "community",
		Tags: append([]string{}, a.about().Tags...), Extra: map[string]any{}}
}

// lobeEntry converts an agent into a Meta entry using its identifier or a slugified title.
func lobeEntry(a lobeAgent) Meta {
	identifier := string(a.Identifier)
	if identifier == "" {
		identifier = strings.ReplaceAll(strings.ToLower(a.title()), " ", "-")
	}
	return lobeMetaOf(a, identifier, string(a.about().Description))
}

// Search returns agents matching query across title, description, and tags.
func (l *lobehub) Search(ctx context.Context, query string, limit int, _ string) []Meta {
	q := strings.ToLower(query)
	var out []Meta
	for _, a := range l.list(ctx) {
		if len(out) >= limit {
			break
		}
		about := a.about()
		if !matches(q, a.title(), string(about.Description), []string(about.Tags)) {
			continue
		}
		out = append(out, lobeEntry(a))
	}
	return out
}

func lobeID(identifier string) string {
	if rest, ok := strings.CutPrefix(identifier, "lobehub/"); ok {
		return rest
	}
	return identifier
}

// Fetch downloads an agent JSON payload and renders it as a SKILL.md bundle.
func (l *lobehub) Fetch(ctx context.Context, identifier string) *Bundle {
	id := lobeID(identifier)
	var agent lobeAgent
	var raw json.RawMessage
	if !l.r.getJSON(ctx, "https://chat-agents.lobehub.com/"+id+".json", request{timeout: 15 * time.Second}, &raw) || !web.Holds(raw) ||
		json.Unmarshal(raw, &agent) != nil {
		return nil
	}
	return &Bundle{Name: id, Files: []File{{Path: "SKILL.md", Data: []byte(lobeSkill(agent))}}, Source: "lobehub", Identifier: "lobehub/" + id,
		Trust: "community", Metadata: map[string]any{}}
}

func (l *lobehub) Inspect(ctx context.Context, identifier string) *Meta {
	id := lobeID(identifier)
	for _, a := range l.list(ctx) {
		if string(a.Identifier) == id {
			m := lobeMetaOf(a, id, string(a.about().Description))
			return &m
		}
	}
	return nil
}

func (l *lobehub) Revision(context.Context, string) string { return "" }

// lobeSkill renders a LobeHub agent as a SKILL.md document with YAML frontmatter and instructions.
func lobeSkill(a lobeAgent) string {
	about := a.about()
	identifier := string(a.Identifier)
	if identifier == "" {
		identifier = "lobehub-agent"
	}
	title := string(about.Title)
	if title == "" {
		title = identifier
	}
	description := string(about.Description)
	role := string(a.Config.SystemRole)
	if role == "" {
		role = "(No system role defined)"
	}
	// Truncate frontmatter description to the 1,024-char Agent Skills limit and JSON-encode for valid YAML; keep full text in body.
	quoted, _ := json.Marshal(strs.Fit(strs.Line(description), 1024, "..."))
	fm := []string{"---", "name: " + identifier, "description: " + string(quoted), "metadata:", "  icebath:",
		"    tags: [" + strings.Join(about.Tags, ", ") + "]", "  lobehub:", "    source: lobehub", "---"}
	body := []string{"# " + title, "", description, "", "## Instructions", "", role}
	return strings.Join(fm, "\n") + "\n\n" + strings.Join(body, "\n") + "\n"
}
