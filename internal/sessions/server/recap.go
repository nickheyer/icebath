package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Recap summarizes the recent activity of session from its stored model view. registry names the files each tool call touched and may
// be nil.
func Recap(ctx context.Context, cfg *config.Config, store sessions.Store, registry *tools.Registry, session *sessionsv1.Session) (sessions.Recap, error) {
	messages, err := store.Messages(ctx, session.GetId(), sessions.Model)
	if err != nil {
		return sessions.Recap{}, failure(err)
	}
	var touched func(name, arguments string) []string
	if registry != nil {
		env := &tools.Env{Cwd: session.GetDirectory(), Config: cfg}
		touched = func(name, arguments string) []string {
			def, ok := registry.Def(name)
			if !ok || def.Paths == nil {
				return nil
			}
			var args map[string]any
			if json.Unmarshal([]byte(arguments), &args) != nil || args == nil {
				return nil
			}
			paths, _ := def.Paths(env, args)
			shown := make([]string, 0, len(paths))
			for _, path := range paths {
				if path = shortened(path, session.GetDirectory()); path != "" {
					shown = append(shown, path)
				}
			}
			return shown
		}
	}
	return sessions.Recapped(session.GetTitle(), messages, touched), nil
}

// shortened shows path relative to the session folder when it lies inside it, else under ~ when it lies in the home folder.
func shortened(path, folder string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) && folder != "" {
		path = filepath.Join(folder, path)
	}
	path = filepath.Clean(path)
	if folder != "" {
		folder = filepath.Clean(folder)
		if path == folder {
			return "."
		}
		if rel, err := filepath.Rel(folder, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return rel
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rel, err := filepath.Rel(home, path); err == nil && rel != "." && rel != ".." &&
			!strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "~" + string(filepath.Separator) + rel
		}
	}
	return path
}

// Recap summarizes a session's recent turns, tool use, and touched files without any model call.
func (s *service) Recap(ctx context.Context, request *sessionsv1.RecapRequest) (*sessionsv1.RecapResponse, error) {
	store, err := s.store()
	if err != nil {
		return nil, err
	}
	session, err := s.own(ctx, store, request.GetProfile(), request.GetId())
	if err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	recap, err := Recap(ctx, cfg, store, s.tools, session)
	if err != nil {
		return nil, err
	}
	response := &sessionsv1.RecapResponse{Text: recap.Text(session.GetId()), Title: session.GetTitle(), UserTurns: int32(recap.Users),
		AssistantTurns: int32(recap.Assistants), ToolResults: int32(recap.Results), RecentUserTurns: int32(recap.RecentUsers),
		RecentAssistantTurns: int32(recap.RecentAssistants), Files: recap.Files, LastAsk: recap.Ask, LastReply: recap.Reply}
	for _, tool := range recap.Tools {
		response.Tools = append(response.Tools, &sessionsv1.ToolCount{Name: tool.Name, Calls: int32(tool.Calls)})
	}
	return response, nil
}
