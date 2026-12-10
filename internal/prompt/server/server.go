package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/server"
	promptv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/prompt/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/prompt/v1/promptv1connect"
)

type service struct {
	config *config.Config
	prompt *prompt.Prompt
}

func Register(host *server.Server, cfg *config.Config, p *prompt.Prompt) {
	host.Register(&service{config: cfg, prompt: p})
}

func (s *service) Mount(services *connect.Server) {
	promptv1connect.RegisterPromptServiceHandler(services, s)
}

// Prompt a new session of the profile the window works on would be sent, part by part
func (s *service) Size(ctx context.Context, request *promptv1.SizeRequest) (*promptv1.SizeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, "")
	if err != nil {
		return nil, err
	}
	env, toolsets, err := s.prompt.Preview(ctx, cfg, request.GetDirectory(), request.GetPlatform())
	if err != nil {
		return nil, failure(err)
	}
	sections, err := s.prompt.Sections(ctx, env)
	if err != nil {
		return nil, err
	}
	whole := prompt.Join(sections)
	response := &promptv1.SizeResponse{
		Platform: env.Platform,
		Model:    env.Model,
		Chars:    int64(utf8.RuneCountInString(whole)),
		Bytes:    int64(len(whole)),
	}
	for _, tier := range prompt.Tiers {
		var in []prompt.Section
		for _, section := range sections {
			if section.Tier == tier {
				in = append(in, section)
				if text := strings.TrimSpace(section.Text); section.Name != "" && text != "" {
					response.Sections = append(response.Sections, part(section.Name, tier, text))
				}
			}
		}
		response.Tiers = append(response.Tiers, part(tier.String(), tier, prompt.Join(in)))
	}
	sources, err := s.prompt.Sources(ctx, env)
	if err != nil {
		return nil, err
	}
	for _, source := range sources {
		response.ContextFiles = append(response.ContextFiles, &promptv1.ContextFile{Label: source.Label, Path: source.Path, Chars: int64(source.Chars),
			Tokens: int64(source.Tokens), Loaded: source.Loaded(), Status: string(source.Status)})
	}
	// The tools go to a provider as one JSON list of their definitions, as many bytes as the definitions with a comma between two and the
	// brackets around them, or null for none
	all := int64(len("null"))
	if env.Definitions != nil {
		all = int64(len("[]") + max(len(env.Definitions)-1, 0))
	}
	sets := map[string]*promptv1.Toolset{}
	for _, definition := range env.Definitions {
		function, _ := definition["function"].(map[string]any)
		name, _ := function["name"].(string)
		toolset := cmp.Or(toolsets[name], "(unknown)")
		set := sets[toolset]
		if set == nil {
			set = &promptv1.Toolset{Name: toolset}
			sets[toolset] = set
			response.Toolsets = append(response.Toolsets, set)
		}
		schema, err := encoded(definition)
		if err != nil {
			return nil, err
		}
		set.Tools++
		set.Bytes += schema
		all += schema
	}
	response.Tools, response.ToolBytes = int64(len(env.Definitions)), all
	slices.SortFunc(response.Toolsets, func(a, b *promptv1.Toolset) int {
		return cmp.Or(cmp.Compare(b.GetBytes(), a.GetBytes()), cmp.Compare(a.GetName(), b.GetName()))
	})
	return response, nil
}

func part(name string, tier prompt.Tier, text string) *promptv1.Part {
	return &promptv1.Part{Name: name, Tier: tier.String(), Chars: int64(utf8.RuneCountInString(text)), Bytes: int64(len(text))}
}

// Bytes of the JSON a provider is sent for the value
func encoded(value any) (int64, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return 0, err
	}
	return int64(out.Len() - 1), nil
}

// Error as the caller reads it, nothing to build prompts with being a precondition
func failure(err error) error {
	if errors.Is(err, prompt.ErrNoKeeper) {
		return connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	return err
}
