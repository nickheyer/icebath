package service

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	openaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/openai/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/speech/openai/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/speech/compatible"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// sessions bounds how many models one live voice request opens a session with before it gives up.
const sessions = 3

// liveModel selects the model for live voice sessions: only a model with evidence that it holds one, such as a stated live kind, audio in
// and out, an earlier session, or a list the service taught, and at most sessions of them per request.
var liveModel = compatible.Ask{Setting: config.LiveModel, Kind: speech.KindLive, What: "live voice model", Most: sessions}

// talker describes OpenAI live voice: the client holds the WebRTC media session, and the server only exchanges its offer for an answer so
// the API key never reaches the client.
func talker(setup speech.Setup) speech.Talker {
	return speech.Talker{
		Name: config.Name, Title: "OpenAI", About: "Live voice sessions, requires an OpenAI API key",
		Missing: func(_ context.Context, job *speech.Job) string {
			if _, _, err := talkRoute(job); err != nil {
				return err.Error()
			}
			return ""
		},
		Model: func(job *speech.Job) string { return job.Text(config.LiveModel, "") },
		Voice: func(job *speech.Job) string { return job.Text(config.LiveVoice, "") },
		Open:  converse,
		Setup: setup,
		Choices: []speech.Choices{
			speech.Offered(config.LiveModel, offered(talking, speech.KindLive), nil),
			speech.Offered(config.LiveVoice, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
				c, _, err := talking(job)
				if err != nil {
					return nil, err
				}
				model, err := c.Choose(ctx, job, liveModel)
				if err != nil {
					return nil, err
				}
				return job.Rows(ctx, c.Voices(model), false)
			}, nil),
		},
	}
}

// talkRoute resolves the API key and base URL for OpenAI live voice, sending the main OpenAI key only to OpenAI hosts.
func talkRoute(job *speech.Job) (string, string, error) {
	base := job.Text(config.LiveBaseURL, openaiprovider.BaseURL)
	if dedicated := strings.TrimSpace(job.Getenv(config.AudioKeyEnv)); dedicated != "" {
		return dedicated, base, nil
	}
	if httpx.BaseHostMatches(base, openaiprovider.Host) {
		if key := audioKey(job); key != "" {
			return key, base, nil
		}
	}
	if private(base) || !httpx.BaseHostMatches(base, openaiprovider.Host) {
		return compatible.Keyless, base, nil
	}
	return "", "", speech.Misconfigured(fmt.Sprintf(noKey, "Live voice"))
}

// talking returns the model catalog for OpenAI live voice.
func talking(job *speech.Job) (compatible.Catalog, speech.OpenAI, error) {
	key, base, err := talkRoute(job)
	if err != nil {
		return compatible.Catalog{}, speech.OpenAI{}, err
	}
	headers, err := attributed(job, base)
	if err != nil {
		return compatible.Catalog{}, speech.OpenAI{}, err
	}
	return compatible.Catalog{Service: config.Name, Base: base, Key: key, Headers: headers}, speech.OpenAI{}, nil
}

// converse opens a live voice session, falling back through the models with live voice evidence when the service rejects an automatically
// chosen one.
func converse(ctx context.Context, job *speech.Job, offer speech.Offer) (speech.Answer, error) {
	c, _, err := talking(job)
	if err != nil {
		return speech.Answer{}, err
	}
	var answer speech.Answer
	model, err := c.Attempt(ctx, job, liveModel, func(model string) error {
		opened, err := session(ctx, job, c, model, offer)
		answer = opened
		return err
	})
	if err != nil {
		return speech.Answer{}, err
	}
	answer.Model = model
	return answer, nil
}

// session posts the offer to {base}/live/sessions with client delegation, so each request the live model hands off reaches the client,
// which sends it to the agent and streams the reply back for the voice to speak.
func session(ctx context.Context, job *speech.Job, c compatible.Catalog, model string, offer speech.Offer) (speech.Answer, error) {
	settings := map[string]any{"model": model, "instructions": offer.Instructions, "delegation": map[string]any{"type": "client"}}
	if voice := job.Text(config.LiveVoice, ""); voice != "" {
		settings["audio"] = map[string]any{"output": map[string]any{"voice": voice}}
	}
	if items := seeded(offer.History); len(items) > 0 {
		settings["input"] = items
	}
	headers := map[string]string{"Accept": "application/json"}
	maps.Copy(headers, c.Headers)
	if key := c.Bearer(); key != "" {
		headers["Authorization"] = "Bearer " + key
	}
	body := map[string]any{"session": settings, "transport": map[string]any{"type": "webrtc", "sdp": offer.SDP}}
	response, err := speech.PostJSON(ctx, job.Config.Getenv, c.Root()+"/live/sessions", body, headers)
	if err != nil {
		return speech.Answer{}, err
	}
	if err := speech.Failed(response); err != nil {
		return speech.Answer{}, err
	}
	reply, err := speech.Object(response, "OpenAI live session")
	if err != nil {
		return speech.Answer{}, err
	}
	opened, _ := reply["session"].(map[string]any)
	transport, _ := reply["transport"].(map[string]any)
	id, _ := opened["id"].(string)
	sdp, _ := transport["sdp"].(string)
	if sdp == "" {
		return speech.Answer{}, errors.New("OpenAI opened the live session without a WebRTC answer.")
	}
	return speech.Answer{Session: id, SDP: sdp}, nil
}

// seeded converts earlier text turns into conversation items that seed the live session.
func seeded(history []speech.Said) []map[string]any {
	items := make([]map[string]any, 0, len(history))
	for _, said := range history {
		role, part := "user", "input_text"
		if said.Role == "assistant" {
			role, part = "assistant", "output_text"
		}
		items = append(items, map[string]any{"type": "message", "role": role, "content": []map[string]any{{"type": part, "text": said.Text}}})
	}
	return items
}
