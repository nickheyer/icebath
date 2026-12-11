package server

import (
	"cmp"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// branchWait bounds the git lookup of a session folder's branch.
const branchWait = 3 * time.Second

// Inventory returns the banner inventory of a session, or of a new session in a folder on a surface. The stable part is cached briefly and
// shared between concurrent callers; the release, branch, project, and update fields are read fresh every time.
func (s *service) Inventory(ctx context.Context, request *sessionsv1.InventoryRequest) (*sessionsv1.InventoryResponse, error) {
	if s.prompts == nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, prompt.ErrNoKeeper)
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	ask := prompt.InventoryAsk{Config: cfg, Directory: strings.TrimSpace(request.GetDirectory()), Platform: strings.TrimSpace(request.GetPlatform()),
		Reconnect: request.GetReconnect()}
	if id := strings.TrimSpace(request.GetId()); id != "" {
		store, err := s.store()
		if err != nil {
			return nil, err
		}
		session, err := s.own(ctx, store, request.GetProfile(), id)
		if err != nil {
			return nil, err
		}
		ask.Config = sessions.Settings(cfg, session)
		ask.Session, ask.Provider, ask.Model = session.GetId(), session.GetProvider(), session.GetModel()
		ask.Directory = cmp.Or(ask.Directory, session.GetDirectory())
		ask.Platform = cmp.Or(ask.Platform, session.GetSurface(), session.GetSource())
		ask.Stamp = session.GetModelConfig()
	}
	if ask.Directory == "" {
		if ask.Directory, err = s.sessions.Folder(cfg); err != nil {
			return nil, err
		}
	}
	ask.Directory = filepath.Clean(ask.Directory)
	ask.Platform = cmp.Or(ask.Platform, prompt.Surfaces[0].Name)
	if s.tools != nil {
		ask.Generation = s.tools.Generation()
		ask.Extra = func(_ context.Context, env *prompt.Env, into *prompt.Inventory) { s.availability(env, into) }
	}
	ask.Fresh = fresh
	inventory, err := s.prompts.Inventory(ctx, ask)
	if err != nil {
		return nil, failure(err)
	}
	return inventoryResponse(inventory), nil
}

// availability adds the configured toolset names nothing provides, the toolset problems of the surface, and a warning for each selected
// tool the session cannot run, with the tool's own explanation.
func (s *service) availability(env *prompt.Env, into *prompt.Inventory) {
	selection := s.tools.Select(env.Config, env.Platform)
	known := map[string]bool{"all": true, "*": true}
	for _, toolset := range s.tools.Toolsets() {
		known[toolset.Name] = true
	}
	for _, def := range s.tools.Tools() {
		known[def.Name] = true
	}
	for _, name := range slices.Concat([]string{selection.Base}, selection.Held, selection.On, selection.Off) {
		if name = strings.TrimSpace(name); name != "" && !known[name] && !slices.Contains(into.Unknown, name) {
			into.Unknown = append(into.Unknown, name)
		}
	}
	into.Warnings = append(into.Warnings, selection.Problems...)
	offered := map[string]bool{}
	for _, group := range into.Tools {
		for _, name := range group.Items {
			offered[name] = true
		}
	}
	toolEnv := &tools.Env{Cwd: env.Cwd, Config: env.Config, Platform: env.Platform}
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range selection.Tools {
			if !yield(name) {
				return
			}
		}
	}) {
		if offered[name] {
			continue
		}
		def, ok := s.tools.Def(name)
		if !ok || def.Check == nil || def.Check(toolEnv) {
			continue
		}
		why := "it is not available in this setup."
		if def.Lacks != nil {
			if lacks := strings.TrimSpace(def.Lacks(toolEnv)); lacks != "" {
				why = lacks
			}
		}
		into.Warnings = append(into.Warnings, def.Label()+" is turned off: "+why)
	}
}

// fresh adds the running release and the session folder's git branch.
func fresh(ctx context.Context, env *prompt.Env, into *prompt.Inventory) {
	build := install.Running()
	into.Version = build.Version
	if !build.Time.IsZero() {
		into.Released = build.Time.UTC().Format(time.DateOnly)
	}
	if env.Cwd != "" {
		if branch, ok := git.Output(ctx, env.Cwd, nil, branchWait, "rev-parse", "--abbrev-ref", "HEAD"); ok && branch != "HEAD" {
			into.Branch = strings.TrimSpace(branch)
		}
	}
}

// inventoryResponse converts an inventory to its wire form.
func inventoryResponse(inventory prompt.Inventory) *sessionsv1.InventoryResponse {
	response := &sessionsv1.InventoryResponse{Tools: inventoryGroups(inventory.Tools), Skills: inventoryGroups(inventory.Skills),
		EnabledToolsets: inventory.Enabled, UnknownToolsets: inventory.Unknown, Warnings: inventory.Warnings, Version: inventory.Version,
		ReleaseDate: inventory.Released, UpdateCommand: inventory.UpdateCommand, Branch: inventory.Branch, Provider: inventory.Provider,
		Model: inventory.Model, ContextLength: inventory.ContextLength, ToolCount: int32(inventory.ToolCount), SystemPrompt: inventory.SystemPrompt,
		Platform: inventory.Platform, Directory: inventory.Directory, Cached: inventory.Cached}
	if inventory.Behind != nil {
		behind := int32(*inventory.Behind)
		response.UpdateBehind = &behind
	}
	if project := inventory.Project; project != nil {
		response.Project = &sessionsv1.InventoryProject{Id: project.ID, Name: project.Name, Path: project.Path}
	}
	for _, mcp := range inventory.Servers {
		response.McpServers = append(response.McpServers, &sessionsv1.InventoryServer{Name: mcp.Name, Status: mcp.Status,
			Tools: int32(mcp.Tools), Error: mcp.Error})
	}
	return response
}

func inventoryGroups(groups []prompt.InventoryGroup) []*sessionsv1.InventoryGroup {
	out := make([]*sessionsv1.InventoryGroup, 0, len(groups))
	for _, group := range groups {
		out = append(out, &sessionsv1.InventoryGroup{Name: group.Name, Items: group.Items})
	}
	return out
}
