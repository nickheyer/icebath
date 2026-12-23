package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Notion and Linear API endpoints and Notion API version.
const (
	notionAPI     = "https://api.notion.com/v1"
	notionVersion = "2025-09-03"
	linearAPI     = "https://api.linear.app/graphql"
	linearCreate  = "mutation($input: IssueCreateInput!) { issueCreate(input: $input) { success issue { id identifier url } } }"
	linearUpdate  = "mutation($id: String!, $input: IssueUpdateInput!) { issueUpdate(id: $id, input: $input) { success issue { id identifier url } } }"
)

// sinkLimit is the HTTP timeout for external sink requests.
const sinkLimit = 30 * time.Second

// sinkKey builds the deduplication key for a sink and meeting ID.
func sinkKey(sink, meeting string) string { return sink + "|" + meeting }

// sinkMeeting extracts the meeting ID from a sink key.
func sinkMeeting(key string) string {
	_, meeting, _ := strings.Cut(key, "|")
	return meeting
}

// sink describes a summary output target.
type sink struct {
	name  string
	on    bool
	write func(ctx context.Context, existing map[string]any) (map[string]any, error)
}

// sinks returns configured external sinks (Graph user chat/channel, Notion, Linear) for job.
func (p *Pipeline) sinks(cfg *config.Config, client *msgraph.Client, job *Job) []sink {
	summary, meeting := job.Summary, job.Meeting.ID
	chat, team, channel := strings.TrimSpace(cfg.GetString(pipelineconfig.TeamsChat)), strings.TrimSpace(cfg.GetString(pipelineconfig.TeamsTeam)),
		strings.TrimSpace(cfg.GetString(pipelineconfig.TeamsChannel))
	token := strings.TrimSpace(cfg.GetString(pipelineconfig.GraphToken))
	hook := strings.TrimSpace(cfg.GetString(pipelineconfig.TeamsWebhook))
	mode := teamsMode(cfg.GetString(pipelineconfig.TeamsMode), hook, chat, team, channel)
	database := strings.TrimSpace(cfg.GetString(pipelineconfig.NotionDatabase))
	teamID := strings.TrimSpace(cfg.GetString(pipelineconfig.LinearTeam))
	return []sink{
		{name: "teams_webhook", on: mode == pipelineconfig.ModeWebhook,
			write: func(ctx context.Context, _ map[string]any) (map[string]any, error) {
				if hook == "" {
					return nil, errors.New("Set the Teams incoming webhook URL (TEAMS_INCOMING_WEBHOOK_URL) to post summaries through a webhook.")
				}
				status, err := call(ctx, cfg, http.MethodPost, hook, nil, map[string]any{"text": summary.TeamsText(meeting)}, nil)
				if err != nil {
					return nil, err
				}
				host := hook
				if parsed, err := url.Parse(hook); err == nil {
					host = parsed.Host
				}
				// Keep the host only: the full webhook URL carries the credential that authorizes posting.
				return map[string]any{"delivery_mode": pipelineconfig.ModeWebhook, "webhook_host": host, "status_code": status, "delivered": true}, nil
			}},
		{name: "graph", on: mode == pipelineconfig.ModeGraph,
			write: func(ctx context.Context, _ map[string]any) (map[string]any, error) {
				path, record := "/chats/"+url.PathEscape(chat)+"/messages", map[string]any{"target_type": "chat", "chat_id": chat}
				if chat == "" {
					if team == "" || channel == "" {
						return nil, errors.New("Graph posting needs a Teams chat ID, or both a team ID and a channel ID.")
					}
					path = "/teams/" + url.PathEscape(team) + "/channels/" + url.PathEscape(channel) + "/messages"
					record = map[string]any{"target_type": "channel", "team_id": team, "channel_id": channel}
				}
				var posted struct {
					ID     string `json:"id"`
					WebURL string `json:"webUrl"`
				}
				body := map[string]any{"body": map[string]any{"contentType": "html", "content": summary.HTML(meeting)}}
				// Without a delegated user token the app's own credentials post the message.
				poster := client
				if poster == nil {
					var err error
					if poster, err = p.Client(cfg); err != nil {
						return nil, err
					}
				}
				if token != "" {
					poster = poster.As(token)
				}
				if err := poster.Send(ctx, http.MethodPost, path, body, &posted); err != nil {
					return nil, err
				}
				record["delivery_mode"], record["message_id"], record["web_url"] = pipelineconfig.ModeGraph, posted.ID, posted.WebURL
				return record, nil
			}},
		{name: "notion", on: database != "", write: func(ctx context.Context, existing map[string]any) (map[string]any, error) {
			return notion(ctx, cfg, summary, meeting, database, existing)
		}},
		{name: "linear", on: teamID != "", write: func(ctx context.Context, existing map[string]any) (map[string]any, error) {
			return linear(ctx, cfg, summary, meeting, teamID, existing)
		}},
	}
}

// teamsMode resolves the Teams posting mode: an explicit mode wins, otherwise the webhook when its URL is set, otherwise Graph when a
// chat or a team channel is set, otherwise none.
func teamsMode(mode, hook, chat, team, channel string) string {
	switch mode = strings.ToLower(strings.TrimSpace(mode)); mode {
	case pipelineconfig.ModeWebhook, pipelineconfig.ModeGraph:
		return mode
	}
	switch {
	case hook != "":
		return pipelineconfig.ModeWebhook
	case chat != "" || team != "" && channel != "":
		return pipelineconfig.ModeGraph
	}
	return ""
}

// call sends a JSON HTTP request, decodes the response into out, and returns the HTTP status.
func call(ctx context.Context, cfg *config.Config, method, address string, header map[string]string, body, out any) (int, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, sinkLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(data))
	if err != nil {
		return 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	for name, value := range header {
		request.Header.Set(name, value)
	}
	answer, err := httpx.Client(cfg.Getenv, sinkLimit).Do(request)
	if err != nil {
		return 0, fmt.Errorf("%s could not be reached: %s", request.URL.Host, httpx.Unaddressed(err).Error())
	}
	defer answer.Body.Close()
	rawResp, _ := io.ReadAll(io.LimitReader(answer.Body, 4<<20))
	if answer.StatusCode < 200 || answer.StatusCode > 299 {
		var parsed any
		reason := strings.TrimSpace(strings.ToValidUTF8(string(rawResp), ""))
		if json.Unmarshal(rawResp, &parsed) == nil {
			reason = strs.Filled(httpx.Message(parsed), reason)
		}
		return answer.StatusCode, fmt.Errorf("%s returned HTTP %d: %s", request.URL.Host, answer.StatusCode, strs.Line(reason))
	}
	if out != nil {
		return answer.StatusCode, json.Unmarshal(rawResp, out)
	}
	return answer.StatusCode, nil
}

// Notion's documented limits: 2,000 characters, counted in UTF-16 units, in one rich text object, and 100 objects in one rich text array.
const (
	notionText  = 2000
	notionItems = 100
)

// pieces splits the content into rich text objects of at most notionText UTF-16 units each, which Notion shows joined, so no character is
// lost.
func pieces(content string) []any {
	var out []any
	for content != "" {
		cut, units := 0, 0
		for at, r := range content {
			size := max(utf16.RuneLen(r), 1)
			if units+size > notionText {
				break
			}
			units, cut = units+size, at+utf8.RuneLen(r)
		}
		out = append(out, map[string]any{"text": map[string]any{"content": content[:cut]}})
		content = content[cut:]
	}
	return out
}

// richText converts content into a Notion rich text property value, splitting across up to notionItems chunks.
// If content exceeds 100 chunks (~200,000 characters), the final chunk is truncated to 1,000 characters with "...".
func richText(content string) map[string]any {
	split := pieces(content)
	if len(split) > notionItems {
		rest := content[len(textOf(split[:notionItems-1])):]
		split = append(split[:notionItems-1], map[string]any{"text": map[string]any{"content": strs.Fit(rest, notionText/2, "...")}})
	}
	return map[string]any{"rich_text": split}
}

// textOf joins the content of the rich text objects.
func textOf(split []any) string {
	var b strings.Builder
	for _, piece := range split {
		b.WriteString(piece.(map[string]any)["text"].(map[string]any)["content"].(string))
	}
	return b.String()
}

// paragraphs gives the text as Notion paragraph blocks, as many as the rich text array limit needs, so no character is lost.
func paragraphs(text string) []any {
	split := pieces(text)
	var out []any
	for start := 0; start < len(split); start += notionItems {
		out = append(out, map[string]any{"object": "block", "type": "paragraph",
			"paragraph": map[string]any{"rich_text": split[start:min(start+notionItems, len(split))]}})
	}
	return out
}

// notion creates or updates a summary page in a Notion database.
func notion(ctx context.Context, cfg *config.Config, summary *Summary, meeting, database string, existing map[string]any) (map[string]any, error) {
	key := strings.TrimSpace(cfg.Getenv(pipelineconfig.NotionKey))
	if key == "" {
		return nil, errors.New("NOTION_API_KEY must be set in the profile's secrets to create Notion pages.")
	}
	header := map[string]string{"Authorization": "Bearer " + key, "Notion-Version": notionVersion}
	properties := map[string]any{strs.Filled(cfg.GetString(pipelineconfig.NotionTitle), "Name"): map[string]any{
		"title": richText(summary.title(meeting))["rich_text"]}}
	if name := strings.TrimSpace(cfg.GetString(pipelineconfig.NotionSummary)); name != "" {
		properties[name] = richText(summary.Text)
	}
	if name := strings.TrimSpace(cfg.GetString(pipelineconfig.NotionMeeting)); name != "" {
		properties[name] = richText(meeting)
	}
	var page struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if id, _ := existing["page_id"].(string); id != "" {
		if _, err := call(ctx, cfg, http.MethodPatch, notionAPI+"/pages/"+url.PathEscape(id), header, map[string]any{"properties": properties},
			&page); err != nil {
			return nil, err
		}
	} else {
		var blocks []any
		for _, section := range []struct{ heading, body string }{{"Summary", strings.TrimSpace(summary.Text)},
			{"Key Decisions", bulleted(summary.Decisions)}, {"Action Items", bulleted(summary.Actions)}, {"Risks", bulleted(summary.Risks)}} {
			// Omit empty sections from the page.
			if section.body == "" {
				continue
			}
			blocks = append(blocks, map[string]any{"object": "block", "type": "heading_2", "heading_2": richText(section.heading)})
			blocks = append(blocks, paragraphs(section.body)...)
		}
		body := map[string]any{"parent": map[string]any{"database_id": database}, "properties": properties, "children": blocks}
		if _, err := call(ctx, cfg, http.MethodPost, notionAPI+"/pages", header, body, &page); err != nil {
			return nil, err
		}
	}
	if page.ID == "" {
		return nil, errors.New("Notion API response did not include a page ID.")
	}
	return map[string]any{"page_id": page.ID, "url": page.URL}, nil
}

// linear creates or updates a summary issue in a Linear team.
func linear(ctx context.Context, cfg *config.Config, summary *Summary, meeting, team string, existing map[string]any) (map[string]any, error) {
	key := strings.TrimSpace(cfg.Getenv(pipelineconfig.LinearKey))
	if key == "" {
		return nil, errors.New("LINEAR_API_KEY must be set in the profile's secrets to create Linear issues.")
	}
	title := summary.Title
	if strings.TrimSpace(title) == "" {
		title = "Meeting Summary: " + meeting
	}
	input := map[string]any{"title": title, "description": summary.Markdown(meeting)}
	body := map[string]any{"query": linearUpdate, "variables": map[string]any{"id": existing["issue_id"], "input": input}}
	if id, _ := existing["issue_id"].(string); id == "" {
		input["teamId"] = team
		body = map[string]any{"query": linearCreate, "variables": map[string]any{"input": input}}
	}
	type issue struct {
		ID         string `json:"id"`
		Identifier string `json:"identifier"`
		URL        string `json:"url"`
	}
	var answer struct {
		Data struct {
			Create struct {
				Issue issue `json:"issue"`
			} `json:"issueCreate"`
			Update struct {
				Issue issue `json:"issue"`
			} `json:"issueUpdate"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if _, err := call(ctx, cfg, http.MethodPost, linearAPI, map[string]string{"Authorization": key}, body, &answer); err != nil {
		return nil, err
	}
	found := answer.Data.Update.Issue
	if found.ID == "" {
		found = answer.Data.Create.Issue
	}
	if found.ID == "" {
		reason := "response did not include an issue ID"
		if len(answer.Errors) > 0 {
			reason = answer.Errors[0].Message
		}
		return nil, fmt.Errorf("Linear rejected the summary: %s", strs.Line(reason))
	}
	return map[string]any{"issue_id": found.ID, "identifier": found.Identifier, "url": found.URL}, nil
}

// deliver dispatches the summary to configured runner delivery destinations.
func (p *Pipeline) deliver(ctx context.Context, cfg *config.Config, job *Job, force bool) {
	places := strings.TrimSpace(cfg.GetString(pipelineconfig.Deliver))
	if places == "" {
		places = "notice"
	}
	var due []string
	for place := range strings.SplitSeq(places, ",") {
		place = strings.TrimSpace(place)
		if place == "" {
			continue
		}
		if status, ok := job.Delivered[place]; ok && !force && status == DeliveredWord {
			continue
		}
		due = append(due, place)
	}
	if len(due) == 0 {
		return
	}
	text := job.Summary.Markdown(job.Meeting.ID)
	if job.Meeting.JoinURL != "" {
		text += "\n\nMeeting: " + job.Meeting.JoinURL
	}
	for _, place := range due {
		p.host.Deliver(nil, cfg, place, runner.Delivery{Title: "Teams meeting: " + job.Summary.title(job.Meeting.ID), Text: text, Source: Source,
			Origin: job.ID}, func(problems string) {
			status := DeliveredWord
			if problems != "" {
				status = strs.Full(problems)
			}
			if err := Update(context.Background(), cfg, func(state *State) error {
				if kept := state.Jobs[job.ID]; kept != nil {
					if kept.Delivered == nil {
						kept.Delivered = map[string]string{}
					}
					kept.Delivered[place] = status
				}
				return nil
			}); err != nil {
				log.Warn().Err(err).Str("job", job.ID).Str("place", place).Msg("Failed to save delivery status for Teams meeting summary")
			}
			p.tell(Happened{Kind: HappenedDelivered, Profile: cfg.Profile(), Failed: problems != ""})
		})
	}
}

// DeliveredWord is the status recorded when a delivery destination succeeds.
const DeliveredWord = "delivered"
