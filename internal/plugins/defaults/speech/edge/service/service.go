// Package service provides Microsoft Edge read-aloud text-to-speech.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/languages"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/edge/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/speech/edge/edgetts"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/internal/speech/listing"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// deadline is the timeout for a single Edge synthesis request.
const deadline = 60 * time.Second

// Extra metadata keys stored on Edge voice rows.
const (
	// spelling is the full service voice identifier used in synthesis requests.
	spelling = "name"
	// status is GA, Preview or Deprecated.
	status = "status"
	codec  = "codec"
)

func Register(registry *speech.Registry) {
	client := &edgetts.Client{}
	registry.Register(speech.Services{Speakers: []speech.Voice{{
		Name: config.Name, Title: "Microsoft Edge TTS", About: "Good free voices, no API key needed", Label: "Edge TTS",
		Setup:  speech.Setup{Badge: "recommended · free"},
		Limit:  func(*speech.Job) int { return config.DefaultLimit },
		Format: "mp3", Opus: speech.TranscodedOpus,
		Synthesize: func(ctx context.Context, job *speech.Job, request speech.Request) (string, error) {
			return synthesize(ctx, client, job, request)
		},
		Choices: []speech.Choices{speech.Offered(config.Voice, func(ctx context.Context, job *speech.Job) ([]speech.Row, error) {
			return job.Rows(ctx, voices(client, job), false)
		}, nil)},
	}}})
}

// voices fetches the Edge voice catalog and maps each entry to a speech.Row.
func voices(client *edgetts.Client, job *speech.Job) speech.List {
	return speech.List{Service: config.Name, Name: "voices", Read: func(ctx context.Context) ([]speech.Row, error) {
		listed, err := client.Voices(ctx, job.Config.Getenv)
		if err != nil {
			return nil, err
		}
		rows := make([]speech.Row, 0, len(listed))
		for _, v := range listed {
			row := speech.Row{Gender: v.Gender, Styles: append(slices.Clone(v.VoiceTag.VoicePersonalities), v.VoiceTag.ContentCategories...)}
			row.ID, row.Title, row.Kind = v.ShortName, v.FriendlyName, speech.KindVoice
			if v.Locale != "" {
				row.Languages = []string{v.Locale}
			}
			row.Deprecated = strings.EqualFold(v.Status, "Deprecated")
			row.Extra = map[string]any{spelling: v.Name, status: v.Status, codec: v.SuggestedCodec}
			rows = append(rows, row)
		}
		return rows, nil
	}}
}

// language returns the preferred language from profile settings, STT language, or system locale.
func language(job *speech.Job) string {
	for _, value := range []string{job.Text(languagesconfig.Use, ""), job.Text(speechconfig.Language, ""), languages.Told()} {
		if code := lang.Normalize(value); code != "" && code != "c" && code != "posix" {
			return code
		}
	}
	return ""
}

// fallback selects a default GA voice matching code by exact locale, then base language, then any GA voice.
func fallback(rows []speech.Row, code string) (speech.Row, bool) {
	available := func(row speech.Row) bool {
		stated := listing.Text(row.Extra[status])
		return stated == "" || strings.EqualFold(stated, "GA")
	}
	for _, fits := range []func(speech.Row) bool{
		func(row speech.Row) bool {
			return available(row) && code != "" && slices.ContainsFunc(row.Languages, func(l string) bool { return strings.EqualFold(l, code) })
		},
		func(row speech.Row) bool { return available(row) && row.Speaks(code) },
		available,
	} {
		if row, ok := speech.First(rows, fits); ok {
			return row, true
		}
	}
	return speech.Row{}, false
}

// voice resolves the configured voice (or picks a fallback when empty) to its full Edge voice identifier.
// If the voice list cannot be fetched, the configured value is passed through directly.
func voice(ctx context.Context, client *edgetts.Client, job *speech.Job) (string, error) {
	chosen := job.Text(config.Voice, "")
	rows, err := job.Rows(ctx, voices(client, job), false)
	if chosen == "" {
		row, ok := fallback(rows, language(job))
		if !ok {
			if err != nil {
				return "", speech.Misconfigured(fmt.Sprintf("No Edge voice is configured, and the voice list failed to load: %v. Set Voice (%s).", err,
					config.Voice))
			}
			return "", speech.Misconfigured(fmt.Sprintf("No Edge voice is configured, and no available Edge voices were returned. Set Voice (%s).", config.Voice))
		}
		chosen = row.ID
	}
	if row, ok := speech.Find(rows, chosen); ok {
		if name := listing.Text(row.Extra[spelling]); name != "" {
			return name, nil
		}
	}
	for _, row := range rows {
		if name := listing.Text(row.Extra[spelling]); strings.EqualFold(name, chosen) {
			return name, nil
		}
	}
	if len(rows) == 0 {
		return chosen, nil
	}
	return "", speech.Misconfigured(fmt.Sprintf("%s is not a valid Edge voice. Choose a voice from the Voice list (%s).", chosen, config.Voice))
}

// rate formats a speed multiplier as an Edge signed percentage string (e.g. +25%).
func rate(speed float64) string {
	return fmt.Sprintf("%+d%%", int(math.RoundToEven((speed-1.0)*100)))
}

func synthesize(ctx context.Context, client *edgetts.Client, job *speech.Job, request speech.Request) (string, error) {
	speed, _ := job.Speed(request, config.Speed)
	name, err := voice(ctx, client, job)
	if err != nil {
		return "", err
	}
	options := edgetts.Options{Voice: name}
	if speed != 1.0 {
		options.Rate = rate(speed)
	}
	bounded, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	var audio bytes.Buffer
	if err := client.Synthesize(bounded, job.Config.Getenv, request.Text, options, &audio); err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return "", errors.New("Edge TTS timed out after 60 seconds")
		}
		return "", err
	}
	return request.Path, os.WriteFile(request.Path, audio.Bytes(), 0o644)
}
