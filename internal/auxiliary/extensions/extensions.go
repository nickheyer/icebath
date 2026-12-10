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

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Helper model tasks the questions of extensions run on: one for questions of text, one for questions about images, which takes the
// settings of the task of images for those it leaves unset and needs a model that sees them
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

// The questions extensions ask the profile's helper models, for a manifest whose requests name models: the helper tasks they run on,
// whose settings pick the model, and the answer of their request, its tokens counted to the extension that asked and to the session it
// names
func Register(host *extensions.Extensions, ax *auxiliary.Auxiliary, providers *provider.Registry, transports *transport.Registry,
	accounts *credentials.Registry, catalog *models.Models, stores *sessions.Registry) {
	ax.Register(tasks{})
	h := helpers{tasks: &ax.Registry, providers: providers, transports: transports, credentials: accounts, models: catalog, sessions: stores}
	host.Register(extensions.Parts{Serve: []extensions.Answer{{Request: &protocolv1.Complete{}, Name: "complete", Grant: "models",
		Noun:   "helper model answers",
		Trust:  "Asks the profile's helper models questions. This spends provider tokens.",
		Starts: true, Most: 10 * time.Minute, Often: 60, Together: 4, Serve: h.complete}}})
}

type tasks struct{}

func (tasks) Tasks() []auxiliary.Task {
	return []auxiliary.Task{{Name: task, Title: "Extensions", About: "Questions extensions ask a model", Order: 90, Timeout: 120},
		{Name: imagesTask, Title: "Extensions with images", About: "Questions about images extensions ask a model", Order: 91, Timeout: 120,
			Vision: true, Inherit: auxiliaryconfig.Vision}}
}

// complete sends one question to a helper model in the extension's profile, routed by the profile's task settings: a question about images
// goes to the image task, its JSON answer is checked against the extension's schema, and its usage counts toward the extension and the
// given session.
func (h helpers) complete(ctx context.Context, asker extensions.Asker, request proto.Message) (proto.Message, error) {
	asked := request.(*protocolv1.Complete)
	if strings.TrimSpace(asked.GetPrompt()) == "" {
		return nil, errors.New("The question to the helper model has no prompt.")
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
	// A call for a session shares the provider's caches as the session's own requests do, under the first session of its chain of summaries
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
		MaxTokens: int(max(asked.GetMaxTokens(), 0)), For: asker.Title()}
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
			return nil, fmt.Errorf("The helper model's answer is not the requested JSON: %s", strs.Full(err.Error()))
		}
		if out.Json, err = structpb.NewValue(value); err != nil {
			return nil, fmt.Errorf("The helper model's answer can't be encoded as JSON: %s", strs.Full(err.Error()))
		}
	}
	// The call as the session keeps it: a helper call of the task, on the route that answered, kept off the session's own counters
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
			log.Debug().Str("session", session).Str("extension", asker.Title()).Err(err).Msg("Token persistence failed")
		}
	}
	return out, nil
}

// formatName returns the title for an answer's schema in the model request: the extension's given title, limited to the letters, digits, _
// and - that providers accept, and to 64 characters, OpenAI's documented length limit for a JSON schema name.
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

// Pictures of a question as the extension hands them: bytes as they are, a file it may read read whole up to the most one call hands a
// model, refused in words otherwise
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
			return nil, fmt.Errorf("Picture %d of the question, %s, can't be read: %s", i+1, path, strs.Full(err.Error()))
		case !info.Mode().IsRegular():
			return nil, fmt.Errorf("Picture %d, %s, is not a file.", i+1, path)
		case info.Size() > auxiliary.MostImageBytes:
			return nil, fmt.Errorf("Picture %d, %s, is larger than the %d MB limit per call.", i+1, path,
				auxiliary.MostImageBytes>>20)
		}
		data, err := os.ReadFile(readable)
		if err != nil {
			return nil, fmt.Errorf("Picture %d of the question, %s, can't be read: %s", i+1, path, strs.Full(err.Error()))
		}
		out = append(out, auxiliary.Picture{Mime: image.GetMime(), Data: data})
	}
	return out, nil
}

// seeing refuses a question about images when the profile's helper models can't see them: the images task has no route, or its model is
// known to be unable to see images. It returns nil when the model can see images or is not known to be unable to.
func seeing(ctx context.Context, client *auxiliary.Client) error {
	route, err := client.Route(ctx, imagesTask)
	if err != nil {
		return wire.Unavailable("The question is about images, and no helper model can take it: %s", strs.Lower(strs.Full(err.Error())))
	}
	if sees, known := client.Sees(ctx, route); known && !sees {
		return wire.Unavailable("The question is about images, but %s, the model set for Extensions with images under Helper models, can't "+
			"see them. Pick a model that can see images in /settings.", strs.Filled(route.Provider+":"+route.Model, route.Model))
	}
	return nil
}
