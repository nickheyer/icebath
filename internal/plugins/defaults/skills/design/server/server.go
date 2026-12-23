package server

import (
	"context"
	"errors"
	"strconv"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	designconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	designv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/design/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/design/v1/designv1connect"
)

type service struct {
	config *config.Config
	packs  *packs.Packs
	verbs  *Verbs
	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	engines   server.Receipts[*designv1.EngineResponse]
	commanded server.Receipts[*designv1.CommandResponse]
}

// lasting returns ctx without its cancellation when the request carries a request ID, so a request whose caller went away still
// finishes what it started and a repeat of it reads the answer.
func lasting(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// Register mounts the design skills Connect service and returns Verbs for slash commands.
func Register(registry *server.Registry, cfg *config.Config, p *packs.Packs) *Verbs {
	verbs := &Verbs{config: cfg, packs: p}
	registry.Register(&service{config: cfg, packs: p, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	designv1connect.RegisterDesignServiceHandler(services, s)
}

func (s *service) Status(ctx context.Context, request *designv1.StatusRequest) (*designv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	served := map[string][]string{}
	for _, p := range s.packs.Skills().Scope(cfg, "").Plugins() {
		served[p.Namespace] = append(served[p.Namespace], p.Qualified())
	}
	response := &designv1.StatusResponse{Checks: packs.On(cfg, packs.Impeccable) && !packs.HooksOff(cfg), Overrides: packs.Overrides(cfg),
		LintEverywhere: cfg.GetBool(designconfig.HallmarkLint), LintProjects: cfg.GetStringSlice(designconfig.HallmarkLintProjects)}
	manifests := s.packs.Manifests(cfg)
	for _, pack := range packs.List() {
		manifest := manifests[pack.Name]
		response.Packs = append(response.Packs, &designv1.Pack{Name: pack.Name, Title: pack.Title, About: pack.About,
			Version: manifest.Version, License: manifest.License, Homepage: manifest.Homepage, Author: manifest.Author.Name,
			On: cfg.GetBool(pack.Key), Skills: served[pack.Name]})
	}
	if tree, err := s.packs.Tree(cfg); err == nil {
		response.Folder = tree.Root
	}
	if node, ok := s.packs.Node(); ok {
		response.Node = node
	}
	if report, err := s.verbs.Engine(ctx, cfg, false); err == nil {
		response.Engine = engineMessage(report)
	}
	titles, words := packs.CheckTitles(), packs.OutcomeWords()
	for _, t := range s.packs.Tallies() {
		response.Tallies = append(response.Tallies, &designv1.Tally{Check: t.Check, Outcome: t.Outcome, Count: int32(t.Count),
			Said: titles[t.Check] + ": " + strconv.Itoa(t.Count) + " " + words[t.Outcome]})
	}
	return response, nil
}

func engineMessage(report EngineReport) *designv1.Engine {
	out := &designv1.Engine{Program: report.Engine.Program, Version: report.Engine.Version, Source: report.Engine.Source,
		Pinned: report.Pinned, Asset: report.Asset, Cache: report.Cache, Passed: report.Passed}
	if report.Err != nil {
		out.Error = report.Err.Error()
	}
	return out
}

func (s *service) Pack(ctx context.Context, request *designv1.PackRequest) (*designv1.PackResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetOn() {
		if err := lowers(ctx, "Turning a design pack on"); err != nil {
			return nil, err
		}
	}
	if err := s.verbs.Pack(cfg, request.GetName(), request.GetOn()); err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	return &designv1.PackResponse{}, nil
}

func (s *service) Engine(ctx context.Context, request *designv1.EngineRequest) (*designv1.EngineResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.engines.Once(ctx, cfg.Profile(), id, func() (*designv1.EngineResponse, error) {
		report, err := s.verbs.Engine(lasting(ctx, id), cfg, request.GetInstall())
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		return &designv1.EngineResponse{Engine: engineMessage(report)}, nil
	})
}

func (s *service) Lint(ctx context.Context, request *designv1.LintRequest) (*designv1.LintResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := cfg.Set(designconfig.HallmarkLint, request.GetEverywhere()); err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	projects := request.GetProjects()
	if projects == nil {
		projects = []string{}
	}
	if err := cfg.Set(designconfig.HallmarkLintProjects, projects); err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	return &designv1.LintResponse{}, nil
}

// Command runs a /design or Hallmark install command from the UI with full permissions.
func (s *service) Command(ctx context.Context, request *designv1.CommandRequest) (*designv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	id := request.GetRequestId()
	return s.commanded.Once(ctx, cfg.Profile(), id, func() (*designv1.CommandResponse, error) {
		said, err := slash.Answered(s.verbs.Line(lasting(ctx, id), From{Profile: cfg.Profile()}, request.GetLine()))
		if _, refused := errors.AsType[*connect.Error](err); refused {
			// A refusal of the caller's standing (server.Demand) keeps its own code and words.
			return nil, err
		}
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		return &designv1.CommandResponse{Said: said}, nil
	})
}
