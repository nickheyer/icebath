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

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/msgraph"
	pipelineconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/teamspipeline/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Addresses of Notion and Linear, and the version of Notion's API alpha wrote for
const (
	notionAPI     = "https://api.notion.com/v1"
	notionVersion = "2025-09-03"
	linearAPI     = "https://api.linear.app/graphql"
	linearCreate  = "mutation($input: IssueCreateInput!) { issueCreate(input: $input) { success issue { id identifier url } } }"
	linearUpdate  = "mutation($id: String!, $input: IssueUpdateInput!) { issueUpdate(id: $id, input: $input) { success issue { id identifier url } } }"
)

// Longest a sink takes to take a summary
const sinkLimit = 30 * time.Second

// Key a place keeps what it took of a meeting's summary under
func sinkKey(sink, meeting string) string { return sink + "|" + meeting }

// The meeting of a sink's key
func sinkMeeting(key string) string {
	_, meeting, _ := strings.Cut(key, "|")
	return meeting
}

// A sink of a summary: its name, whether the settings turn it on, and what writes to it, handed what it took before
type sink struct {
	name  string
	on    bool
	write func(ctx context.Context, existing map[string]any) (map[string]any, error)
}

// The sinks of the profile's settings beside the places of deliveries: Microsoft Graph as a person, Notion and Linear
func (p *Pipeline) sinks(cfg *config.Config, client *msgraph.Client, job *Job) []sink {
	summary, meeting := job.Summary, job.Meeting.ID
	chat, team, channel := strings.TrimSpace(cfg.GetString(pipelineconfig.TeamsChat)), strings.TrimSpace(cfg.GetString(pipelineconfig.TeamsTeam)),
		strings.TrimSpace(cfg.GetString(pipelineconfig.TeamsChannel))
	token := strings.TrimSpace(cfg.GetString(pipelineconfig.GraphToken))
	database := strings.TrimSpace(cfg.GetString(pipelineconfig.NotionDatabase))
	teamID := strings.TrimSpace(cfg.GetString(pipelineconfig.LinearTeam))
	return []sink{
		{name: "graph", on: token != "" && (chat != "" || team != "" && channel != ""),
			write: func(ctx context.Context, _ map[string]any) (map[string]any, error) {
				path, record := "/chats/"+url.PathEscape(chat)+"/messages", map[string]any{"target_type": "chat", "chat_id": chat}
				if chat == "" {
					path = "/teams/" + url.PathEscape(team) + "/channels/" + url.PathEscape(channel) + "/messages"
					record = map[string]any{"target_type": "channel", "team_id": team, "channel_id": channel}
				}
				var posted struct {
					ID     string `json:"id"`
					WebURL string `json:"webUrl"`
				}
				body := map[string]any{"body": map[string]any{"contentType": "html", "content": summary.HTML(meeting)}}
				if err := client.As(token).Send(ctx, http.MethodPost, path, body, &posted); err != nil {
					return nil, err
				}
				record["message_id"], record["web_url"] = posted.ID, posted.WebURL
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

// Sends JSON with the headers to a service and reads its JSON answer into out: a refusal said in the service's own words
func call(ctx context.Context, cfg *config.Config, method, address string, header map[string]string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, sinkLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	for name, value := range header {
		request.Header.Set(name, value)
	}
	answer, err := httpx.Client(cfg.Getenv, sinkLimit).Do(request)
	if err != nil {
		return fmt.Errorf("%s could not be reached: %s", request.URL.Host, httpx.Unaddressed(err).Error())
	}
	defer answer.Body.Close()
	said, _ := io.ReadAll(io.LimitReader(answer.Body, 4<<20))
	if answer.StatusCode < 200 || answer.StatusCode > 299 {
		var parsed any
		reason := strings.TrimSpace(strings.ToValidUTF8(string(said), ""))
		if json.Unmarshal(said, &parsed) == nil {
			reason = strs.Filled(httpx.Message(parsed), reason)
		}
		return fmt.Errorf("%s answered %d: %s", request.URL.Host, answer.StatusCode, strs.Line(reason))
	}
	if out != nil {
		return json.Unmarshal(said, out)
	}
	return nil
}

// The text of a Notion rich text property
func richText(content string) map[string]any {
	return map[string]any{"rich_text": []any{map[string]any{"text": map[string]any{"content": content}}}}
}

// Makes the summary a page of the Notion database, or changes the properties of the page made before, as alpha did
func notion(ctx context.Context, cfg *config.Config, summary *Summary, meeting, database string, existing map[string]any) (map[string]any, error) {
	key := strings.TrimSpace(cfg.Getenv(pipelineconfig.NotionKey))
	if key == "" {
		return nil, errors.New("Notion takes no summary without NOTION_API_KEY among the secrets of the profile.")
	}
	header := map[string]string{"Authorization": "Bearer " + key, "Notion-Version": notionVersion}
	properties := map[string]any{strs.Filled(cfg.GetString(pipelineconfig.NotionTitle), "Name"): map[string]any{
		"title": []any{map[string]any{"text": map[string]any{"content": summary.title(meeting)}}}}}
	if name := strings.TrimSpace(cfg.GetString(pipelineconfig.NotionSummary)); name != "" {
		text := []rune(summary.Text)
		properties[name] = richText(string(text[:min(len(text), 1900)]))
	}
	if name := strings.TrimSpace(cfg.GetString(pipelineconfig.NotionMeeting)); name != "" {
		properties[name] = richText(meeting)
	}
	var page struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if id, _ := existing["page_id"].(string); id != "" {
		if err := call(ctx, cfg, http.MethodPatch, notionAPI+"/pages/"+url.PathEscape(id), header, map[string]any{"properties": properties},
			&page); err != nil {
			return nil, err
		}
	} else {
		var blocks []any
		for _, section := range []struct{ heading, body string }{{"Summary", strings.TrimSpace(summary.Text)},
			{"Key Decisions", bulleted(summary.Decisions)}, {"Action Items", bulleted(summary.Actions)}, {"Risks", bulleted(summary.Risks)}} {
			// A part with nothing in it is left out of the page
			if section.body == "" {
				continue
			}
			blocks = append(blocks, map[string]any{"object": "block", "type": "heading_2", "heading_2": richText(section.heading)},
				map[string]any{"object": "block", "type": "paragraph", "paragraph": richText(section.body)})
		}
		body := map[string]any{"parent": map[string]any{"database_id": database}, "properties": properties, "children": blocks}
		if err := call(ctx, cfg, http.MethodPost, notionAPI+"/pages", header, body, &page); err != nil {
			return nil, err
		}
	}
	if page.ID == "" {
		return nil, errors.New("Notion answered with no page.")
	}
	return map[string]any{"page_id": page.ID, "url": page.URL}, nil
}

// Makes the summary an issue of the Linear team, or changes the issue made before, as alpha did
func linear(ctx context.Context, cfg *config.Config, summary *Summary, meeting, team string, existing map[string]any) (map[string]any, error) {
	key := strings.TrimSpace(cfg.Getenv(pipelineconfig.LinearKey))
	if key == "" {
		return nil, errors.New("Linear takes no summary without LINEAR_API_KEY among the secrets of the profile.")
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
	if err := call(ctx, cfg, http.MethodPost, linearAPI, map[string]string{"Authorization": key}, body, &answer); err != nil {
		return nil, err
	}
	found := answer.Data.Update.Issue
	if found.ID == "" {
		found = answer.Data.Create.Issue
	}
	if found.ID == "" {
		reason := "it answered with no issue"
		if len(answer.Errors) > 0 {
			reason = answer.Errors[0].Message
		}
		return nil, fmt.Errorf("Linear took no summary: %s", strs.Line(reason))
	}
	return map[string]any{"issue_id": found.ID, "identifier": found.Identifier, "url": found.URL}, nil
}

// Hands the summary to the places of the profile's deliveries, each once: the Teams chat app posts to teams:<chat>, any other chat app,
// a file, a webhook; with none named, a notice of the profile's windows. What each said is noted on the job as it settles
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
		if said, ok := job.Delivered[place]; ok && !force && said == DeliveredWord {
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
			said := DeliveredWord
			if problems != "" {
				said = strs.Full(problems)
			}
			if err := Update(context.Background(), cfg, func(state *State) error {
				if kept := state.Jobs[job.ID]; kept != nil {
					if kept.Delivered == nil {
						kept.Delivered = map[string]string{}
					}
					kept.Delivered[place] = said
				}
				return nil
			}); err != nil {
				log.Warn().Err(err).Str("job", job.ID).Str("place", place).Msg("What a place said of a Teams meeting's summary could not be kept")
			}
			p.tell(Happened{Kind: HappenedDelivered, Profile: cfg.Profile(), Failed: problems != ""})
		})
	}
}

// What a place that took a summary is noted as
const DeliveredWord = "delivered"
