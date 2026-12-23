package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Auxiliary task names for extension completion requests (text and vision).
const (
	task       = "extensions"
	imagesTask = "extensions_images"
)

type helpers struct {
	tasks       *auxiliary.Registry
	providers   *provider.Registry
	transports  *transport.Registry
	credentials *credentials.Registry
	models      *models.Models
	sessions    *sessions.Registry
}

// Register adds extension helper tasks and registers the extension "complete" RPC handler.
func Register(host *extensions.Extensions, ax *auxiliary.Auxiliary, providers *provider.Registry, transports *transport.Registry,
	accounts *credentials.Registry, catalog *models.Models, stores *sessions.Registry) {
	ax.Register(tasks{})
	h := helpers{tasks: &ax.Registry, providers: providers, transports: transports, credentials: accounts, models: catalog, sessions: stores}
	host.Register(extensions.Parts{Serve: []extensions.Answer{{Request: &protocolv1.Complete{}, Name: "complete", Grant: "models",
		Noun:   "helper model answers",
		Trust:  "Sends prompts to the profile's helper models. This spends provider tokens.",
		Starts: true, Most: 10 * time.Minute, Often: 60, Together: 4, Serve: h.complete}}})
}

type tasks struct{}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: task, Title: "Extensions", About: "Prompts sent by extensions", Order: 90, Timeout: 120},
		{Name: imagesTask, Title: "Extensions with images", About: "Image prompts sent by extensions", Order: 91, Timeout: 120,
			Vision: true, Inherit: auxiliaryconfig.Vision}}
}

// complete executes a helper model prompt for an extension, routing image requests to imagesTask,
// validating any JSON schema response, and recording token usage against the extension and session.
func (h helpers) complete(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.Complete)
	if strings.TrimSpace(asked.GetPrompt()) == "" {
		return nil, errors.New("The helper model prompt cannot be empty.")
	}
	session := strings.TrimSpace(asked.GetSession())
	if session != "" {
		if err := asker.Owned(ctx, session); err != nil {
			return nil, err
		}
	}
	pictures, err := pictures(asker, asked.GetImages())
	if err != nil {
		return nil, err
	}
	media, err := auxiliary.Pictured(pictures)
	if err != nil {
		return nil, err
	}
	client := &auxiliary.Client{Tasks: h.tasks, Config: asker.Config, Providers: h.providers, Transports: h.transports,
		Credentials: h.credentials, Scope: session}
	// Share the session's root prompt-cache scope across compacted session lineages.
	if session != "" {
		if store, err := h.sessions.Of(asker.Config); err == nil {
			if lineage, err := store.Lineage(ctx, session); err == nil {
				client.Scope = transport.Root(lineage, session)
			}
		}
	}
	name := task
	if len(media) > 0 {
		name = imagesTask
		if err := seeing(ctx, client); err != nil {
			return nil, err
		}
	}
	call := auxiliary.Request{Task: name, Messages: auxiliary.Prompt(asked.GetSystem(), asked.GetPrompt(), media...),
		MaxTokens: int(max(asked.GetMaxTokens(), 0)), For: asker.Extension.Name}
	if shape := asked.GetSchema().AsMap(); len(shape) > 0 {
		call.Format = &provider.Format{Name: formatName(asked.GetSchemaName()), Schema: shape, Strict: true}
	}
	answer, err := client.Ask(ctx, call)
	if err != nil {
		return nil, err
	}
	used := answer.Usage
	out := &protocolv1.CompleteAnswer{Text: answer.Text, Finish: answer.Finish, Provider: answer.Route.Provider, Model: answer.Route.Model,
		Input: used.Input, CacheRead: used.CacheRead, CacheWrite: used.CacheWrite, Output: used.Output, Reasoning: used.Reasoning}
	if call.Format != nil {
		var value any
		if err := json.Unmarshal([]byte(answer.Text), &value); err != nil {
			return nil, fmt.Errorf("The helper model response is not valid JSON: %s", strs.Full(err.Error()))
		}
		if out.Json, err = structpb.NewValue(value); err != nil {
			return nil, fmt.Errorf("The helper model response cannot be encoded as JSON: %s", strs.Full(err.Error()))
		}
	}
	// Record auxiliary usage under the session without modifying the session's own token counters.
	spent := sessions.AuxiliaryCall{Model: answer.Route.Model, Provider: answer.Route.Provider, BaseURL: answer.Route.Shown(),
		Tokens: sessions.TokenCounts{Input: used.Input, Output: used.Output, CacheRead: used.CacheRead, CacheWrite: used.CacheWrite,
			Reasoning: used.Reasoning}, Calls: 1, CostStatus: "unknown", CostSource: "none", Profile: asker.Config.Profile()}
	if h.models != nil && used != (provider.Usage{}) {
		cost := h.models.Cost(ctx, asker.Config, answer.Route, used)
		spent.Estimated, spent.CostStatus, spent.CostSource = cost.Amount(), cost.Status, cost.Source
		if cost.USD != nil {
			out.Cost = new(cost.Amount())
		}
	}
	if session != "" && used != (provider.Usage{}) {
		store, err := h.sessions.Of(asker.Config)
		if err == nil {
			kept, cancel := context.WithTimeout(context.WithoutCancel(ctx), auxiliary.KeepWait)
			err = store.AuxiliaryUsage(kept, session, name, spent)
			cancel()
		}
		if err != nil {
			log.Debug().Str("session", session).Str("extension", asker.Extension.Name).Err(err).Msg("Token persistence failed")
		}
	}
	return out, nil
}

// formatName sanitizes given into a JSON schema name matching OpenAI's 64-character [a-zA-Z0-9_-] limit.
func formatName(given string) string {
	name := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			return r
		}
		return '_'
	}, strings.TrimSpace(given))
	return strs.Head(strs.Filled(strings.Trim(name, "_"), "answer"), 64)
}

// pictures loads inline bytes or readable file paths from given, enforcing per-file size limits.
func pictures(asker extensions.Asker, given []*protocolv1.CompleteImage) ([]auxiliary.Picture, error) {
	var out []auxiliary.Picture
	for i, image := range given {
		path := strings.TrimSpace(image.GetPath())
		if path == "" {
			out = append(out, auxiliary.Picture{Mime: image.GetMime(), Data: image.GetData()})
			continue
		}
		readable, err := asker.Readable(path)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(readable)
		switch {
		case err != nil:
			return nil, fmt.Errorf("Image %d (%s) cannot be read: %s", i+1, path, strs.Full(err.Error()))
		case !info.Mode().IsRegular():
			return nil, fmt.Errorf("Image %d (%s) is not a regular file.", i+1, path)
		case info.Size() > auxiliary.MostImageBytes:
			return nil, fmt.Errorf("Image %d (%s) exceeds the %d MB limit per call.", i+1, path,
				auxiliary.MostImageBytes>>20)
		}
		data, err := os.ReadFile(readable)
		if err != nil {
			return nil, fmt.Errorf("Image %d (%s) cannot be read: %s", i+1, path, strs.Full(err.Error()))
		}
		out = append(out, auxiliary.Picture{Mime: image.GetMime(), Data: data})
	}
	return out, nil
}

// seeing verifies that imagesTask resolves to a route that supports (or is not known to lack) vision.
func seeing(ctx context.Context, client *auxiliary.Client) error {
	route, err := client.Route(ctx, imagesTask)
	if err != nil {
		return wire.Unavailable("This request includes images, and no helper model is available: %s", strs.Lower(strs.Full(err.Error())))
	}
	if sees, known := client.Sees(ctx, route); known && !sees {
		return wire.Unavailable("This request includes images, but %s (configured for Extensions with images under Helper models) does not "+
			"support images. Pick a vision-capable model in /settings.", strs.Filled(route.Provider+":"+route.Model, route.Model))
	}
	return nil
}
