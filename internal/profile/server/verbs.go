package server

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/profile/describe"
	"github.com/nickheyer/icebath/v2/internal/server"
	profilev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/profile/v1"
)

// invalid refuses a request whose fields contradict each other.
func invalid(text string) error {
	return connect.NewError(connect.CodeInvalidArgument, text)
}

// Describe shows, writes, generates, or clears profile descriptions, which orchestrators read to route work between profiles.
func (s *service) Describe(ctx context.Context, request *profilev1.DescribeRequest) (*profilev1.DescribeResponse, error) {
	text := strings.TrimSpace(request.GetText())
	switch {
	case request.GetAll() && !request.GetAuto():
		return nil, invalid("Describing every profile needs automatic descriptions turned on.")
	case request.GetAll() && (text != "" || strings.TrimSpace(request.GetName()) != ""):
		return nil, invalid("Describing every profile takes no profile name and no text.")
	case text != "" && request.GetAuto():
		return nil, invalid("Send either a written description or a request to generate one, not both.")
	case request.GetClear() && (text != "" || request.GetAuto()):
		return nil, invalid("Clearing a description takes no text and generates nothing.")
	}
	if request.GetAll() {
		names, err := s.describer.Missing()
		if err != nil {
			return nil, err
		}
		asker, err := server.Profile(ctx, s.profiles.Config(), "")
		if err != nil {
			return nil, refusal(err)
		}
		response := &profilev1.DescribeResponse{}
		for _, name := range s.profiles.Scoped(names) {
			if !server.Reaches(ctx, name) {
				continue
			}
			response.Profiles = append(response.Profiles, outcome(s.describer.Describe(ctx, asker, name, request.GetOverwrite())))
		}
		return response, nil
	}
	name := s.named(ctx, request.GetName())
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	switch {
	case request.GetAuto():
		asker, err := server.Profile(ctx, s.profiles.Config(), "")
		if err != nil {
			return nil, refusal(err)
		}
		return &profilev1.DescribeResponse{Profiles: []*profilev1.Described{outcome(s.describer.Describe(ctx, asker, name,
			request.GetOverwrite()))}}, nil
	case request.GetClear(), text != "":
		if err := s.profiles.SetDescription(name, text, false); err != nil {
			return nil, refusal(err)
		}
	}
	info, err := s.profiles.Info(name)
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.DescribeResponse{Profiles: []*profilev1.Described{{Name: info.Name, Ok: true, Description: info.Description,
		Auto: info.Generated}}}, nil
}

// outcome converts a describer result to its message.
func outcome(o describe.Outcome) *profilev1.Described {
	return &profilev1.Described{Name: o.Profile, Ok: o.OK, Description: o.Description, Auto: o.OK, Reason: o.Reason}
}

// SetAsset stores or clears a profile image asset such as the avatar.
func (s *service) SetAsset(ctx context.Context, request *profilev1.SetAssetRequest) (*profilev1.SetAssetResponse, error) {
	name := s.named(ctx, request.GetName())
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	kind := strings.TrimSpace(request.GetAsset())
	if kind == "" {
		kind = profile.Avatar
	}
	if request.GetClear() {
		removed, err := s.profiles.ClearAsset(name, kind)
		if err != nil {
			return nil, refusal(err)
		}
		return &profilev1.SetAssetResponse{Asset: kind, Removed: int32(removed)}, nil
	}
	mime, err := s.profiles.SetAsset(name, kind, request.GetData())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.SetAssetResponse{Asset: kind, Size: int64(len(request.GetData())), Mime: mime}, nil
}

// Asset returns a profile image asset; a missing asset is reported as not found rather than as an error.
func (s *service) Asset(ctx context.Context, request *profilev1.AssetRequest) (*profilev1.AssetResponse, error) {
	name := s.named(ctx, request.GetName())
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	asset, found, err := s.profiles.AssetOf(name, request.GetAsset())
	if err != nil {
		return nil, refusal(err)
	}
	if !found {
		return &profilev1.AssetResponse{}, nil
	}
	return &profilev1.AssetResponse{Found: true, Mime: asset.Mime, Data: asset.Data}, nil
}

// CollapsePaste saves a long paste in the profile's pastes folder and returns the placeholder that names the file.
func (s *service) CollapsePaste(ctx context.Context, request *profilev1.CollapsePasteRequest) (*profilev1.CollapsePasteResponse, error) {
	collapsed, err := s.profiles.CollapsePaste(s.named(ctx, request.GetProfile()), request.GetText())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.CollapsePasteResponse{Placeholder: collapsed.Placeholder, Path: collapsed.Path, Lines: int32(collapsed.Lines)}, nil
}

// Alias creates or removes a shell command that opens a profile.
func (s *service) Alias(ctx context.Context, request *profilev1.AliasRequest) (*profilev1.AliasResponse, error) {
	name := s.named(ctx, request.GetName())
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	var done profile.Aliased
	var err error
	if request.GetRemove() {
		done, err = s.profiles.RemoveShellAlias(name, request.GetAlias())
	} else {
		done, err = s.profiles.SetAlias(name, request.GetAlias())
	}
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.AliasResponse{Alias: done.Alias, Path: done.Path, Removed: done.Removed, OnPath: done.OnPath, Folder: done.Folder,
		Note: done.Note}, nil
}

// Aliases lists shell commands that open profiles in this data folder, including ones left by deleted profiles.
func (s *service) Aliases(ctx context.Context, _ *profilev1.AliasesRequest) (*profilev1.AliasesResponse, error) {
	aliases, folder, onPath, err := s.profiles.ShellAliases()
	if err != nil {
		return nil, err
	}
	scope := s.profiles.Scope()
	response := &profilev1.AliasesResponse{Folder: folder, OnPath: onPath}
	for _, alias := range aliases {
		if scope != "" && alias.Profile != scope || !server.Reaches(ctx, alias.Profile) {
			continue
		}
		response.Aliases = append(response.Aliases, &profilev1.ShellAlias{Alias: alias.Alias, Profile: alias.Profile, Path: alias.Path,
			Orphan: alias.Orphan})
	}
	return response, nil
}

// Settle runs unfinished delete or rename cleanup for a profile name again.
func (s *service) Settle(ctx context.Context, request *profilev1.SettleRequest) (*profilev1.SettleResponse, error) {
	name := s.named(ctx, request.GetName())
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	settled, err := s.profiles.Settle(name, profile.Asking{Window: server.WindowID(ctx)})
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.SettleResponse{Done: settled.Done, Failed: settled.Failed, Nothing: settled.Nothing}, nil
}

// Elsewhere marks or clears a profile as run elsewhere by a plugin, so this host stops running it.
func (s *service) Elsewhere(ctx context.Context, request *profilev1.ElsewhereRequest) (*profilev1.ElsewhereResponse, error) {
	name := s.named(ctx, request.GetName())
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	if request.GetClear() {
		cleared, err := s.profiles.ClearAway(name, request.GetPlugin())
		if err != nil {
			return nil, refusal(err)
		}
		response := &profilev1.ElsewhereResponse{Cleared: cleared}
		if canon, err := profile.Canon(name); err == nil {
			if away := profile.AwayFrom(s.profiles.Config().Dir(), canon); away != nil {
				response.Marked, response.Plugin, response.Since, response.Path = true, away.Plugin, away.Since, away.Path
			}
		}
		return response, nil
	}
	away, err := s.profiles.MarkAway(name, request.GetPlugin())
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.ElsewhereResponse{Marked: true, Plugin: away.Plugin, Since: away.Since, Path: away.Path}, nil
}

// Persona reads the profile's SOUL.md, or replaces it when the request carries text.
func (s *service) Persona(ctx context.Context, request *profilev1.PersonaRequest) (*profilev1.PersonaResponse, error) {
	name := s.named(ctx, request.GetName())
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	if request.Text != nil {
		path, err := s.profiles.SetPersona(name, request.GetText())
		if err != nil {
			return nil, refusal(err)
		}
		return &profilev1.PersonaResponse{Text: request.GetText(), Exists: true, Path: path, Written: true}, nil
	}
	text, path, exists, err := s.profiles.Persona(name)
	if err != nil {
		return nil, refusal(err)
	}
	return &profilev1.PersonaResponse{Text: text, Exists: exists, Path: path}, nil
}

// SetUiMeta writes client display metadata on a profile key by key; a stale expected revision refuses the whole write and is reported
// in the response rather than as an error, so the client can reload and retry.
func (s *service) SetUiMeta(ctx context.Context, request *profilev1.SetUiMetaRequest) (*profilev1.SetUiMetaResponse, error) {
	name := s.named(ctx, request.GetName())
	if err := reach(ctx, name); err != nil {
		return nil, err
	}
	written, err := s.profiles.SetUiMeta(name, profile.UiWrite{Set: request.GetSet(), Remove: request.GetRemove(), Compare: request.GetCompare(),
		Expected: request.GetExpected()})
	if err != nil {
		return nil, refusal(err)
	}
	response := &profilev1.SetUiMetaResponse{Applied: written.Applied, Revisions: written.Revisions}
	for key, conflict := range written.Conflicts {
		if response.Conflicts == nil {
			response.Conflicts = map[string]*profilev1.UiMetaConflict{}
		}
		response.Conflicts[key] = &profilev1.UiMetaConflict{Expected: conflict.Expected, Missing: conflict.Missing, Actual: conflict.Actual}
	}
	return response, nil
}
