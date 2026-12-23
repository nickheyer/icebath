package server

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
	"github.com/lotekrelay/icebath/v2/internal/server"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// crudError maps a configuration write error to a Connect error code.
func crudError(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	if locked, ok := errors.AsType[*config.LockedError](err); ok {
		return connect.NewError(connect.CodePermissionDenied, locked.Error())
	}
	if ignored, ok := errors.AsType[*config.IgnoredError](err); ok {
		return connect.NewError(connect.CodeFailedPrecondition, ignored.Error())
	}
	return connect.NewError(connect.CodeInvalidArgument, err.Error())
}

// textField extracts trimmed text from a scalar value or a slice of lines.
func textField(value any) string {
	switch value := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(value)
	case []any:
		lines := make([]string, 0, len(value))
		for _, item := range value {
			if line := strings.TrimSpace(fmt.Sprint(item)); line != "" {
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	case []string:
		lines := make([]string, 0, len(value))
		for _, item := range value {
			if line := strings.TrimSpace(item); line != "" {
				lines = append(lines, line)
			}
		}
		return strings.Join(lines, "\n")
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

// aliasProto converts a stored alias entry into its response shape without exposing the API key.
func aliasProto(name string, fields map[string]any) *agentv1.ModelAlias {
	return &agentv1.ModelAlias{
		Name:      name,
		Model:     aliasField(fields[providertarget.ShortcutModel]),
		Provider:  aliasField(fields[providertarget.ShortcutProvider]),
		BaseUrl:   aliasField(fields[providertarget.ShortcutBase]),
		KeyEnv:    aliasField(fields[providertarget.ShortcutKeyEnv]),
		HasApiKey: aliasField(fields[providertarget.ShortcutKey]) != "",
	}
}

// storedAliasKey returns the existing unexpanded API key for alias name, or empty if unset.
func storedAliasKey(settings *config.Config, name string) string {
	if fields, ok := settings.Stored(agentconfig.Aliases + "." + name).(map[string]any); ok {
		if key := aliasField(fields[providertarget.ShortcutKey]); key != "" {
			return key
		}
	}
	if written, ok := settings.Written(agentconfig.Aliases).(map[string]any); ok {
		if fields, ok := written[name].(map[string]any); ok {
			return aliasField(fields[providertarget.ShortcutKey])
		}
	}
	return ""
}

// Aliases returns the saved model aliases for the requested profile without raw API keys.
func (s *service) Aliases(ctx context.Context, request *agentv1.AliasesRequest) (*agentv1.AliasesResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	written, _ := settings.Written(agentconfig.Aliases).(map[string]any)
	out := make([]*agentv1.ModelAlias, 0, len(written))
	for _, name := range slices.Sorted(maps.Keys(written)) {
		fields, ok := written[name].(map[string]any)
		if !ok {
			continue
		}
		out = append(out, aliasProto(name, fields))
	}
	return &agentv1.AliasesResponse{Aliases: out}, nil
}

// SaveAlias creates or updates a model alias, preserving any stored API key when the request omits it.
func (s *service) SaveAlias(ctx context.Context, request *agentv1.SaveAliasRequest) (*agentv1.SaveAliasResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	in := request.GetAlias()
	if in == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify the alias to save.")
	}
	name := strings.ToLower(strings.TrimSpace(in.GetName()))
	if name == "" || !config.Named(name) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("A shortcut name may contain only lowercase letters, digits, hyphens, and underscores (for example, fast), not %s.", in.GetName()))
	}
	model := strings.TrimSpace(in.GetModel())
	if model == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Shortcut %s requires a model.", name))
	}
	entry := map[string]any{
		providertarget.ShortcutModel: model,
	}
	if provider := strings.TrimSpace(in.GetProvider()); provider != "" {
		entry[providertarget.ShortcutProvider] = provider
	}
	if baseURL := strings.TrimSpace(in.GetBaseUrl()); baseURL != "" {
		entry[providertarget.ShortcutBase] = baseURL
	}
	if keyEnv := strings.TrimSpace(in.GetKeyEnv()); keyEnv != "" {
		entry[providertarget.ShortcutKeyEnv] = keyEnv
	}
	apiKey := strings.TrimSpace(in.GetApiKey())
	if apiKey == "" {
		apiKey = storedAliasKey(settings, name)
	}
	if apiKey != "" {
		entry[providertarget.ShortcutKey] = apiKey
	}
	if err := settings.Change(agentconfig.Aliases+"."+name, entry); err != nil {
		return nil, crudError(err)
	}
	saved := entry
	if written, ok := settings.Written(agentconfig.Aliases).(map[string]any); ok {
		if fields, ok := written[name].(map[string]any); ok {
			saved = fields
		}
	}
	return &agentv1.SaveAliasResponse{Alias: aliasProto(name, saved)}, nil
}

// RemoveAlias deletes a saved model alias from the requested profile.
func (s *service) RemoveAlias(ctx context.Context, request *agentv1.RemoveAliasRequest) (*agentv1.RemoveAliasResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := strings.ToLower(strings.TrimSpace(request.GetName()))
	if name == "" || !config.Named(name) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("A shortcut name may contain only lowercase letters, digits, hyphens, and underscores (for example, fast), not %s.", request.GetName()))
	}
	key := agentconfig.Aliases + "." + name
	if settings.Stored(key) == nil {
		return &agentv1.RemoveAliasResponse{Removed: false}, nil
	}
	if err := settings.Change(key, nil); err != nil {
		return nil, crudError(err)
	}
	return &agentv1.RemoveAliasResponse{Removed: true}, nil
}

// QuickCommands returns the saved quick commands for the requested profile.
func (s *service) QuickCommands(ctx context.Context, request *agentv1.QuickCommandsRequest) (*agentv1.QuickCommandsResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	written, _ := settings.Written(agentconfig.QuickCommands).(map[string]any)
	out := make([]*agentv1.QuickCommand, 0, len(written))
	for _, name := range slices.Sorted(maps.Keys(written)) {
		fields, ok := written[name].(map[string]any)
		if !ok {
			continue
		}
		kind := strings.ToLower(textField(fields["type"]))
		if kind == "" {
			kind = agentconfig.QuickExec
		}
		out = append(out, &agentv1.QuickCommand{
			Name:        name,
			Type:        kind,
			Command:     textField(fields["command"]),
			Description: textField(fields["description"]),
		})
	}
	return &agentv1.QuickCommandsResponse{Commands: out}, nil
}

// SaveQuickCommand creates or updates a custom quick command for the requested profile.
func (s *service) SaveQuickCommand(ctx context.Context, request *agentv1.SaveQuickCommandRequest) (*agentv1.SaveQuickCommandResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	in := request.GetCommand()
	if in == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify the quick command to save.")
	}
	name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(in.GetName()), "/")))
	if name == "" || !config.Named(name) || !named().MatchString("/"+name) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("A quick command name may contain only lowercase letters, digits, hyphens, and underscores, not %s.", in.GetName()))
	}
	kind := strings.ToLower(strings.TrimSpace(in.GetType()))
	if kind == "" {
		kind = agentconfig.QuickExec
	}
	if kind != agentconfig.QuickExec && kind != agentconfig.QuickAlias {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("The quick command /%s has the kind %q, which must be exec or alias.", name, in.GetType()))
	}
	cmd := strings.TrimSpace(in.GetCommand())
	if cmd == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("Quick command /%s requires a command.", name))
	}
	if kind == agentconfig.QuickAlias {
		if _, err := s.agent.quickTarget(settings, "/"+name, cmd); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
	}
	desc := strings.TrimSpace(in.GetDescription())
	entry := map[string]any{
		"type":    kind,
		"command": cmd,
	}
	if desc != "" {
		entry["description"] = desc
	}
	if err := settings.Change(agentconfig.QuickCommands+"."+name, entry); err != nil {
		return nil, crudError(err)
	}
	return &agentv1.SaveQuickCommandResponse{
		Command: &agentv1.QuickCommand{
			Name:        name,
			Type:        kind,
			Command:     cmd,
			Description: desc,
		},
	}, nil
}

// RemoveQuickCommand deletes a saved quick command from the requested profile.
func (s *service) RemoveQuickCommand(ctx context.Context, request *agentv1.RemoveQuickCommandRequest) (*agentv1.RemoveQuickCommandResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(request.GetName()), "/")))
	if name == "" || !config.Named(name) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("A quick command name may contain only lowercase letters, digits, hyphens, and underscores, not %s.", request.GetName()))
	}
	key := agentconfig.QuickCommands + "." + name
	if settings.Stored(key) == nil {
		return &agentv1.RemoveQuickCommandResponse{Removed: false}, nil
	}
	if err := settings.Change(key, nil); err != nil {
		return nil, crudError(err)
	}
	return &agentv1.RemoveQuickCommandResponse{Removed: true}, nil
}

// personalityProto converts a raw custom personality entry into its response shape.
func personalityProto(name string, raw any) *agentv1.Personality {
	if fields, ok := raw.(map[string]any); ok {
		return &agentv1.Personality{
			Name:         name,
			Description:  textField(fields["description"]),
			SystemPrompt: textField(fields["system_prompt"]),
			Tone:         textField(fields["tone"]),
			Style:        textField(fields["style"]),
		}
	}
	return &agentv1.Personality{
		Name:         name,
		SystemPrompt: textField(raw),
	}
}

// Personalities returns the custom personalities saved in the requested profile.
func (s *service) Personalities(ctx context.Context, request *agentv1.PersonalitiesRequest) (*agentv1.PersonalitiesResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	written, _ := settings.Written(agentconfig.Personalities).(map[string]any)
	out := make([]*agentv1.Personality, 0, len(written))
	for _, name := range slices.Sorted(maps.Keys(written)) {
		if written[name] == nil {
			continue
		}
		out = append(out, personalityProto(name, written[name]))
	}
	return &agentv1.PersonalitiesResponse{Personalities: out}, nil
}

// SavePersonality creates or updates a custom personality for the requested profile.
func (s *service) SavePersonality(ctx context.Context, request *agentv1.SavePersonalityRequest) (*agentv1.SavePersonalityResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	in := request.GetPersonality()
	if in == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify the personality to save.")
	}
	name := strings.ToLower(strings.TrimSpace(in.GetName()))
	if name == "" || agentprompt.Neutral(name) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("%s is reserved and cannot be used as a custom personality name.", in.GetName()))
	}
	if !config.Named(name) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("A personality name may contain only lowercase letters, digits, hyphens, and underscores (for example, calm), not %s.", in.GetName()))
	}
	desc := strings.TrimSpace(in.GetDescription())
	prompt := strings.TrimSpace(in.GetSystemPrompt())
	tone := strings.TrimSpace(in.GetTone())
	style := strings.TrimSpace(in.GetStyle())
	if prompt == "" && tone == "" && style == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("Personality %s requires instructions, a tone, or a style.", name))
	}
	entry := map[string]any{}
	if desc != "" {
		entry["description"] = desc
	}
	if prompt != "" {
		entry["system_prompt"] = prompt
	}
	if tone != "" {
		entry["tone"] = tone
	}
	if style != "" {
		entry["style"] = style
	}
	if err := settings.Change(agentconfig.Personalities+"."+name, entry); err != nil {
		return nil, crudError(err)
	}
	return &agentv1.SavePersonalityResponse{
		Personality: &agentv1.Personality{
			Name:         name,
			Description:  desc,
			SystemPrompt: prompt,
			Tone:         tone,
			Style:        style,
		},
	}, nil
}

// RemovePersonality deletes a custom personality. The profile personality setting goes back to empty when it named the deleted
// personality directly, and stays as written when it reads the personality from a variable, which the user changes in the keys file.
func (s *service) RemovePersonality(ctx context.Context, request *agentv1.RemovePersonalityRequest) (*agentv1.RemovePersonalityResponse, error) {
	settings, err := server.Profile(ctx, s.agent.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	name := strings.ToLower(strings.TrimSpace(request.GetName()))
	if name == "" || agentprompt.Neutral(name) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("%s is reserved and cannot be removed as a custom personality.", request.GetName()))
	}
	if !config.Named(name) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Sprintf("A personality name may contain only lowercase letters, digits, hyphens, and underscores (for example, calm), not %s.", request.GetName()))
	}
	key := agentconfig.Personalities + "." + name
	if settings.Stored(key) == nil {
		return &agentv1.RemovePersonalityResponse{Removed: false}, nil
	}
	if err := settings.Change(key, nil); err != nil {
		return nil, crudError(err)
	}
	// A setting that reads the personality from a variable stays as written, and new sessions start without a personality until the
	// variable points at a personality that exists.
	written, _ := settings.Written(agentconfig.Personality).(string)
	if active := strings.TrimSpace(settings.GetString(agentconfig.Personality)); active != "" && !config.Referencing(written) {
		if _, ok := agentprompt.Find(settings, active); !ok && settings.Lock(agentconfig.Personality) == nil {
			_ = settings.Change(agentconfig.Personality, "")
		}
	}
	return &agentv1.RemovePersonalityResponse{Removed: true}, nil
}
