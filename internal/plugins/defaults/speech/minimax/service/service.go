// Package service provides MiniMax text-to-speech for global and mainland China regions.
package service

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/minimax/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// endpoints has each region's speech address, and official has each region's MiniMax hosts. They are built on first use.
var (
	endpoints = sync.OnceValue(func() map[string]string {
		return map[string]string{"global": config.GlobalBase, "cn": config.ChinaBase}
	})
	official = sync.OnceValue(func() map[string]map[string]bool {
		return map[string]map[string]bool{"global": strs.Set("api.minimax.io", "api.minimax.chat"), "cn": strs.Set("api.minimaxi.com")}
	})
)

// label is the service name used in unexpected-response logs.
const label = "MiniMax"

// emotion is the row kind for an emotion that a model accepts.
const emotion = "emotion"

func Register(registry *speech.Registry) {
	listed := func(list func(job *speech.Job) speech.List) func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
		return func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
			return job.Rows(ctx, list(job), false)
		}
	}
	registry.Register(speech.Services{Speakers: []speech.Voice{{
		Name: config.Name, Title: "MiniMax", Label: "MiniMax TTS", About: "Voices with emotion and pitch control, needs a MiniMax API key",
		Ready:      func(job *speech.Job) bool { _, err := route(job); return err == nil },
		Limit:      func(*speech.Job) int { return config.DefaultLimit },
		Synthesize: synthesize,
		Opus:       speech.TranscodedOpus,
		Setup:      speech.Setup{Keys: []string{config.GlobalKeyEnv, config.ChinaKeyEnv}, SignIn: "minimax", Link: "https://www.minimax.io/platform"},
		Choices: []speech.Choices{speech.Offered(config.VoiceID, listed(voices), nil), speech.Offered(config.Model, listed(models), nil),
			speech.Offered(config.Emotion, listed(func(job *speech.Job) speech.List { return emotions(job, model(job)) }), nil)},
	}}})
}

// runtime stores the resolved MiniMax region, API endpoint, and API key.
type runtime struct {
	region, endpoint, key string
}

func route(job *speech.Job) (runtime, error) {
	keys := map[string][2]string{
		"global": {config.GlobalKeyEnv, job.Key(config.GlobalKeyEnv, "minimax")},
		"cn":     {config.ChinaKeyEnv, job.Key(config.ChinaKeyEnv, "minimax-cn")},
	}
	region := strings.ToLower(job.Text(config.Region, ""))
	if region == "" {
		region = "global"
		if keys["cn"][1] != "" && keys["global"][1] == "" {
			region = "cn"
		}
	}
	source, key := keys[region][0], keys[region][1]
	if key == "" {
		return runtime{}, speech.Misconfigured(fmt.Sprintf("%s not set for MiniMax TTS region %s", source, region))
	}
	endpoint := job.Text(config.BaseURL, endpoints()[region])
	other := "global"
	if region == "global" {
		other = "cn"
	}
	if parsed, err := url.Parse(endpoint); err == nil && official()[other][strings.ToLower(parsed.Hostname())] {
		return runtime{}, speech.Misconfigured(fmt.Sprintf("tts.minimax.base_url points to the %s MiniMax endpoint but region is %s", other, region))
	}
	return runtime{region: region, endpoint: endpoint, key: key}, nil
}

// grouped appends the GroupId query parameter if configured and not already present.
func grouped(job *speech.Job, address string) string {
	group := strs.Filled(job.Text(config.GroupID, ""), job.Getenv(config.GroupEnv))
	if group == "" || strings.Contains(address, "GroupId=") {
		return address
	}
	separator := "?"
	if strings.Contains(address, "?") {
		separator = "&"
	}
	return address + separator + "GroupId=" + group
}

// voiceAddress derives the get_voice endpoint URL from the TTS endpoint.
func voiceAddress(endpoint string) (string, error) {
	parsed, err := url.Parse(endpoint)
	if err != nil {
		return "", err
	}
	parsed.Path = path.Join(path.Dir(parsed.Path), "get_voice")
	return parsed.String(), nil
}

// voices fetches cloned, generated, and system voices from MiniMax.
func voices(job *speech.Job) speech.List {
	rt, _ := route(job)
	return speech.List{Service: config.Name, Name: "voices", Source: []string{rt.endpoint, rt.key},
		Read: func(ctx context.Context) ([]speech.Row, error) {
			rt, err := route(job)
			if err != nil {
				return nil, err
			}
			address, err := voiceAddress(rt.endpoint)
			if err != nil {
				return nil, err
			}
			address = grouped(job, address)
			response, err := speech.PostJSON(ctx, job.Config.Getenv, address, map[string]any{"voice_type": "all"},
				map[string]string{"Authorization": "Bearer " + rt.key})
			if err != nil {
				return nil, err
			}
			if err := speech.Failed(response); err != nil {
				return nil, err
			}
			result, err := speech.Object(response, "MiniMax voices")
			if err != nil {
				return nil, err
			}
			if err := refused(result); err != nil {
				return nil, err
			}
			var rows []speech.Row
			stated := false
			for _, group := range []string{"voice_cloning", "voice_generation", "system_voice"} {
				raw := result[group]
				if raw == nil {
					continue
				}
				entries, ok := raw.([]any)
				if !ok {
					return nil, listing.Unexpected(label, address, result)
				}
				stated = true
				for _, entry := range entries {
					voice, _ := entry.(map[string]any)
					id := listing.Text(voice["voice_id"])
					if id == "" {
						return nil, listing.Unexpected(label, address, result)
					}
					row := speech.Row{About: strings.Join(listing.Texts(voice["description"]), " "), Styles: []string{strings.ReplaceAll(group, "_", " ")}}
					row.ID, row.Title, row.Kind = id, listing.Text(voice["voice_name"]), speech.KindVoice
					rows = append(rows, row)
				}
			}
			if !stated {
				return nil, listing.Unexpected(label, address, result)
			}
			return rows, nil
		}}
}

// models returns the cached list of MiniMax TTS models learned from API error responses.
func models(job *speech.Job) speech.List {
	rt, _ := route(job)
	return speech.List{Service: config.Name, Name: speech.KindSpeech, Source: []string{rt.endpoint, rt.key}}
}

// emotions returns the cached list of supported emotions for model learned from API error responses.
func emotions(job *speech.Job, model string) speech.List {
	rt, _ := route(job)
	return speech.List{Service: config.Name, Name: emotion, Source: []string{rt.endpoint, rt.key, model}}
}

// model returns the Model setting, the first learned model, or "" to omit the model field.
func model(job *speech.Job) string {
	if set := job.Text(config.Model, ""); set != "" {
		return set
	}
	rows, _ := job.Rows(job.Context(), models(job), false)
	if row, ok := speech.First(rows, nil); ok {
		return row.ID
	}
	return ""
}

// failure represents an error returned in MiniMax's base_resp object.
type failure struct {
	Code    string
	Message string
	// Refusal contains parsed field and accepted-value details from the error text.
	Refusal listing.Refusal
}

func (f *failure) Error() string {
	return fmt.Sprintf("MiniMax TTS API error (code %s): %s", f.Code, f.Message)
}

// refused checks base_resp.status_code and returns a *failure if nonzero.
func refused(result map[string]any) error {
	base, _ := result["base_resp"].(map[string]any)
	status, present := base["status_code"]
	if !present {
		status = -1
	}
	if code, ok := status.(float64); ok && code == 0 {
		return nil
	}
	message := "unknown error"
	if text, ok := base["status_msg"]; ok {
		message = speech.Text(text)
	}
	return &failure{Code: speech.Text(status), Message: message, Refusal: listing.Read(0, speech.Text(result))}
}

// payload builds the JSON request body for either t2a_v2 or legacy endpoints.
func payload(job *speech.Job, request speech.Request, modern bool, model, voice string) map[string]any {
	speed, _ := job.Speed(request, config.Speed)
	body := map[string]any{"text": request.Text}
	if model != "" {
		body["model"] = model
	}
	if !modern {
		body["voice_id"] = voice
		return body
	}
	settings := map[string]any{"voice_id": voice, "speed": speed, "vol": job.Float(config.Volume), "pitch": job.Config.GetInt(config.Pitch)}
	if feeling := job.Text(config.Emotion, ""); feeling != "" {
		settings["emotion"] = feeling
	}
	body["voice_setting"] = settings
	body["audio_setting"] = map[string]any{"sample_rate": job.Config.GetInt(config.SampleRate), "bitrate": job.Config.GetInt(config.Bitrate), "format": "mp3",
		"channel": 1}
	return body
}

// judge inspects a MiniMax failure, caches accepted models or emotions, and returns a retry model if Model is unset.
func judge(job *speech.Job, sent string, err error) (string, error) {
	refusal, ok := errors.AsType[*failure](err)
	if !ok {
		return "", err
	}
	switch {
	case refusal.Refusal.Names("emotion") && job.Text(config.Emotion, "") != "":
		job.Taught(emotions(job, sent), emotion, refusal.Refusal.Accepted)
		return "", speech.Misconfigured(fmt.Sprintf("MiniMax rejected the emotion: %s. Set Emotion (%s) to a supported emotion, or leave it empty.",
			refusal.Message, config.Emotion))
	case refusal.Refusal.Names("model"):
		job.Taught(models(job), speech.KindSpeech, refusal.Refusal.Accepted)
		if job.Text(config.Model, "") == "" {
			for _, next := range refusal.Refusal.Accepted {
				if next != sent {
					return next, err
				}
			}
		}
		return "", speech.Misconfigured(fmt.Sprintf("MiniMax rejected the model: %s. Set Model (%s) to a supported model.", refusal.Message, config.Model))
	}
	return "", err
}

// synthesize generates speech via t2a_v2 (JSON hex audio) or legacy audio endpoints, retrying once if an unset model is rejected with alternatives.
func synthesize(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
	rt, err := route(job)
	if err != nil {
		return "", err
	}
	voice, err := job.Choose(ctx, config.VoiceID, voices(job), nil, "MiniMax voice")
	if err != nil {
		return "", err
	}
	address := grouped(job, rt.endpoint)
	modern := strings.Contains(address, "t2a_v2")
	chosen := model(job)
	for attempt := 0; ; attempt++ {
		_, err := send(ctx, job, rt, address, modern, payload(job, request, modern, chosen, voice), request.Path)
		if err == nil {
			return request.Path, nil
		}
		next, failed := judge(job, chosen, err)
		if next != "" && attempt == 0 {
			log.Info().Msgf("MiniMax rejected the speech model; retrying with suggested model %s", next)
			chosen = next
			continue
		}
		return "", failed
	}
}

// send posts one speech request and writes its audio to the path.
func send(ctx context.Context, job *speech.Job, rt runtime, address string, modern bool, body map[string]any, output string) (string, error) {
	response, err := speech.PostJSON(ctx, job.Config.Getenv, address, body, map[string]string{"Authorization": "Bearer " + rt.key})
	if err != nil {
		return "", err
	}
	if modern {
		if err := speech.Failed(response); err != nil {
			return "", err
		}
		result, err := speech.Object(response, "MiniMax TTS")
		if err != nil {
			return "", err
		}
		if err := refused(result); err != nil {
			return "", err
		}
		data, _ := result["data"].(map[string]any)
		encoded, _ := data["audio"].(string)
		if encoded == "" {
			return "", errors.New("MiniMax TTS returned empty audio data")
		}
		audio, err := hex.DecodeString(encoded)
		if err != nil {
			return "", speech.Misconfigured(err.Error())
		}
		return output, os.WriteFile(output, audio, 0o666)
	}
	kind := response.Header.Get("Content-Type")
	if strings.Contains(kind, "audio/") {
		return speech.Save(response, output, "MiniMax TTS")
	}
	raw, err := speech.Body(response, "MiniMax TTS", 0)
	if err != nil {
		return "", err
	}
	var decoded map[string]any
	if len(raw) > 0 {
		var parsed any
		if !utf8.Valid(raw) || json.Unmarshal(raw, &parsed) != nil {
			return "", unexpected(response, kind, len(raw))
		}
		if decoded, _ = parsed.(map[string]any); decoded == nil {
			return "", unexpected(response, kind, len(raw))
		}
	}
	if err := refused(decoded); err != nil {
		return "", err
	}
	return "", errors.New("MiniMax TTS did not return any audio data")
}

// unexpected builds an HTTP status or unexpected Content-Type error for non-audio, non-JSON responses.
func unexpected(response *http.Response, kind string, size int) error {
	if response.StatusCode >= 400 {
		reason := strings.TrimSpace(strings.TrimPrefix(response.Status, strconv.Itoa(response.StatusCode)))
		return &speech.StatusError{Status: response.StatusCode, Reason: reason, URL: response.Request.URL.String()}
	}
	return fmt.Errorf("MiniMax TTS returned unexpected Content-Type '%s' (%d bytes)", kind, size)
}
