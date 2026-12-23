package server

import (
	"context"
	"errors"
	"path/filepath"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
)

func (s *service) ShowPack(ctx context.Context, request *extensionsv1.ShowPackRequest) (*extensionsv1.PackReview, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.shown.Once(ctx, whose(cfg, request.GetSource()), id, func() (*extensionsv1.PackReview, error) {
		r, err := s.host.Pack(lasting(ctx, id), cfg, request.GetSource())
		if err != nil {
			return nil, failed(err)
		}
		return packReview(r), nil
	})
}

// packReview converts an internal pack review into the protobuf response.
func packReview(r *extensions.PackReview) *extensionsv1.PackReview {
	out := &extensionsv1.PackReview{Token: r.Token, Name: r.Pack.Name, Description: r.Pack.Description, Author: r.Pack.Author,
		Version: r.Pack.Version, Source: r.Source}
	for _, part := range r.Parts {
		shown := &extensionsv1.PackPart{Shown: part.Entry.Shown(), Ref: part.Entry.Ref, Name: part.Name(), Title: part.Title(),
			Installed: part.Installed != nil, Problem: part.Problem, Asks: part.Asks}
		if part.Review != nil {
			shown.Review = review(part.Review)
		}
		out.Parts = append(out.Parts, shown)
	}
	for _, setting := range r.Settings {
		out.Settings = append(out.Settings, &extensionsv1.PackSetting{Extension: setting.Extension, Key: setting.Key, Title: setting.Title,
			From: setting.From, To: setting.To, Kept: setting.Kept, Problem: setting.Problem})
	}
	for _, skill := range r.Skills {
		out.Skills = append(out.Skills, &extensionsv1.PackSkill{Id: skill.ID, Name: skill.Name, Source: skill.Source, Trust: skill.Trust,
			Installed: skill.Installed, Problem: skill.Problem})
	}
	return out
}

func (s *service) InstallPack(ctx context.Context, request *extensionsv1.InstallPackRequest) (*extensionsv1.InstallPackResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	answer := extensions.PackAnswer{Values: map[string]map[string]string{}, Agreed: request.GetAgreed(), Anyway: request.GetAnyway()}
	for name, values := range request.GetValues() {
		answer.Values[name] = values.GetValues()
	}
	id := request.GetRequestId()
	return s.packed.Once(ctx, whose(cfg, request.GetToken()), id, func() (*extensionsv1.InstallPackResponse, error) {
		steps, err := s.host.InstallPack(lasting(ctx, id), cfg, request.GetToken(), answer)
		if err != nil {
			return nil, failed(err)
		}
		return &extensionsv1.InstallPackResponse{Steps: packSteps(steps)}, nil
	})
}

func packSteps(steps []extensions.PackStep) []*extensionsv1.PackStep {
	out := make([]*extensionsv1.PackStep, 0, len(steps))
	for _, step := range steps {
		out = append(out, &extensionsv1.PackStep{Part: step.Part, Done: step.Done, Said: step.Said})
	}
	return out
}

func (s *service) CancelPack(ctx context.Context, request *extensionsv1.CancelPackRequest) (*extensionsv1.CancelPackResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	s.host.CancelPack(cfg, request.GetToken())
	return &extensionsv1.CancelPackResponse{}, nil
}

func (s *service) ExportPack(ctx context.Context, request *extensionsv1.ExportPackRequest) (*extensionsv1.ExportPackResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	text, left, err := s.host.ExportPack(cfg, request.GetName(), request.GetOn())
	if err != nil {
		return nil, failed(err)
	}
	response := &extensionsv1.ExportPackResponse{Text: string(text), Left: left}
	if path := strings.TrimSpace(request.GetPath()); path != "" {
		if response.Path, err = writePack(path, text); err != nil {
			return nil, failed(err)
		}
	}
	return response, nil
}

// writePack writes an exported pack to an absolute or ~/ path and returns the cleaned destination path.
func writePack(path string, text []byte) (string, error) {
	path = fsx.ExpandHome(path)
	if !filepath.IsAbs(path) {
		// Require an absolute path because the server working directory may differ from the client working directory.
		return "", errors.New("Provide an absolute path for the pack file, such as ~/packs/mine.yaml.")
	}
	path = filepath.Clean(path)
	if err := fsx.Write(path, text, 0o644); err != nil {
		return "", connect.NewError(connect.CodeFailedPrecondition, "Cannot write pack to "+path+": "+err.Error())
	}
	return path, nil
}

func (s *service) Packs(ctx context.Context, request *extensionsv1.PacksRequest) (*extensionsv1.PacksResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return &extensionsv1.PacksResponse{Packs: s.installedPacks(cfg)}, nil
}

// installedPacks builds the protobuf list of installed packs, including missing components and exclusive dependencies.
func (s *service) installedPacks(cfg *config.Config) []*extensionsv1.Pack {
	var out []*extensionsv1.Pack
	for _, record := range s.host.Packs(cfg) {
		pack := &extensionsv1.Pack{Name: record.Name, Version: record.Version, Author: record.Author, Source: record.Source,
			Installed: stamp(record.Installed), Parts: record.Parts, Brought: record.Brought, Skills: record.Skills, Seeded: record.Seeded,
			Gaps: s.host.PackGaps(cfg, record)}
		pack.Only, pack.OnlySkills, _ = s.host.Brought(cfg, record.Name)
		out = append(out, pack)
	}
	return out
}

func (s *service) RemovePack(ctx context.Context, request *extensionsv1.RemovePackRequest) (*extensionsv1.RemovePackResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.unpacked.Once(ctx, whose(cfg, request.GetName()), id, func() (*extensionsv1.RemovePackResponse, error) {
		steps, err := s.host.RemovePack(lasting(ctx, id), cfg, request.GetName(), request.GetTake())
		if err != nil {
			return nil, failed(err)
		}
		return &extensionsv1.RemovePackResponse{Steps: packSteps(steps)}, nil
	})
}
