package server

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	kanbanv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/kanban/v1"
)

// opened resolves the profile a request acts as and opens the board it names (the active board when slug is empty).
func (s *service) opened(ctx context.Context, profile, slug string) (*config.Config, *board.Store, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return nil, nil, err
	}
	store, err := s.store(slug)
	if err != nil {
		return nil, nil, err
	}
	return cfg, store, nil
}

func (s *service) Reclaim(ctx context.Context, request *kanbanv1.ReclaimRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.reclaim.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.TaskResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		said, err := s.verbs.reclaimed(ctx, store, cfg.Profile(), request.GetId(), request.GetReason())
		if err != nil {
			return nil, invalid(err)
		}
		return s.whole(ctx, store, request.GetId(), said)
	})
}

func (s *service) SetModel(ctx context.Context, request *kanbanv1.SetModelRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.setModel.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.TaskResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		said, err := s.verbs.modeled(ctx, store, cfg.Profile(), request.GetId(), request.Model, request.Provider, request.Effort)
		if err != nil {
			return nil, invalid(err)
		}
		return s.whole(ctx, store, request.GetId(), said)
	})
}

func (s *service) SetWorkspace(ctx context.Context, request *kanbanv1.SetWorkspaceRequest) (*kanbanv1.TaskResponse, error) {
	cfg, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(request.GetWorkspace())
	if text == "" {
		return nil, invalid(misuse("Name the workspace: scratch, worktree, worktree:<path>, dir, or dir:<path>."))
	}
	var branch *string
	if named := strings.TrimSpace(request.GetBranch()); named != "" {
		branch = &named
	}
	workspace, err := workspaceOf(text, "workspace", branch, absolute)
	if err != nil {
		return nil, invalid(err)
	}
	said, err := s.verbs.rehomed(ctx, store, cfg.Profile(), request.GetId(), workspace)
	if err != nil {
		return nil, invalid(err)
	}
	return s.whole(ctx, store, request.GetId(), said)
}

func (s *service) Claim(ctx context.Context, request *kanbanv1.ClaimRequest) (*kanbanv1.ClaimResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.claim.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.ClaimResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		holder := cmp.Or(strings.TrimSpace(request.GetAuthor()), cfg.Profile())
		run, workspace, err := s.verbs.claimed(ctx, store, holder, request.GetId(), time.Duration(request.GetTtlSeconds())*time.Second)
		if err != nil {
			return nil, invalid(err)
		}
		if read, err := store.Run(ctx, run.ID); err == nil {
			run = read
		}
		return &kanbanv1.ClaimResponse{Run: runOf(run), Workspace: workspace.Path, Message: claimText(request.GetId(), run, workspace)}, nil
	})
}

func (s *service) Heartbeat(ctx context.Context, request *kanbanv1.HeartbeatRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.heartbeat.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.TaskResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		said, err := s.verbs.beat(ctx, store, request.GetId(), request.GetNote())
		if err != nil {
			return nil, invalid(err)
		}
		return s.whole(ctx, store, request.GetId(), said)
	})
}

func (s *service) Attach(ctx context.Context, request *kanbanv1.AttachRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.attach.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.TaskResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		name := request.GetName()
		var data io.Reader
		switch {
		case len(request.GetContent()) > 0:
			data = bytes.NewReader(request.GetContent())
		case strings.TrimSpace(request.GetPath()) != "":
			path, err := absolute(request.GetPath())
			if err != nil {
				return nil, invalid(err)
			}
			file, err := s.verbs.readable(cfg.Profile(), path)
			if err != nil {
				return nil, invalid(err)
			}
			defer file.Close()
			data, name = file, cmp.Or(strings.TrimSpace(name), filepath.Base(path))
		default:
			return nil, invalid(misuse("Send the file bytes in content, or the absolute path of a file on the server's computer in path."))
		}
		if name, err = fileName(name); err != nil {
			return nil, invalid(err)
		}
		kept, err := s.verbs.attached(ctx, store, request.GetId(), name, request.GetContentType(), data,
			cmp.Or(strings.TrimSpace(request.GetAuthor()), cfg.Profile()))
		if err != nil {
			return nil, invalid(err)
		}
		return s.whole(ctx, store, request.GetId(), attachedText(request.GetId(), kept))
	})
}

func (s *service) Detach(ctx context.Context, request *kanbanv1.DetachRequest) (*kanbanv1.TaskResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	scope := scoped(cfg.Profile(), request.GetBoard(), strconv.FormatInt(request.GetAttachment(), 10))
	return s.kept.detach.Once(ctx, scope, key, func() (*kanbanv1.TaskResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		kept, said, err := s.verbs.detached(ctx, store, request.GetAttachment())
		if err != nil {
			return nil, invalid(err)
		}
		return s.whole(ctx, store, kept.Task, said)
	})
}

func (s *service) Download(ctx context.Context, request *kanbanv1.DownloadRequest) (*kanbanv1.DownloadResponse, error) {
	if _, err := server.Profile(ctx, s.config, request.GetProfile()); err != nil {
		return nil, err
	}
	kept, content, err := s.verbs.downloaded(ctx, request.GetBoard(), request.GetAttachment())
	if err != nil {
		return nil, invalid(err)
	}
	return &kanbanv1.DownloadResponse{Attachment: attachmentOf(kept), Content: content}, nil
}

func (s *service) Link(ctx context.Context, request *kanbanv1.LinkRequest) (*kanbanv1.LinkResponse, error) {
	change := func(ctx context.Context, store *board.Store, actor, parent, child string) (*kanbanv1.LinkResponse, error) {
		linked, said, err := s.verbs.linking(ctx, store, actor, parent, child)
		if err != nil {
			return nil, err
		}
		return &kanbanv1.LinkResponse{Parent: parent, Child: child, Demoted: linked.Demoted, Gated: linked.Gated, Message: said}, nil
	}
	return s.depended(ctx, request, &s.kept.link, change)
}

func (s *service) Unlink(ctx context.Context, request *kanbanv1.LinkRequest) (*kanbanv1.LinkResponse, error) {
	change := func(ctx context.Context, store *board.Store, actor, parent, child string) (*kanbanv1.LinkResponse, error) {
		said, err := s.verbs.unlinking(ctx, store, actor, parent, child)
		if err != nil {
			return nil, err
		}
		return &kanbanv1.LinkResponse{Parent: parent, Child: child, Message: said}, nil
	}
	return s.depended(ctx, request, &s.kept.unlink, change)
}

// dependencyChange adds or removes the dependency of child on parent on store for actor and answers with what it did.
type dependencyChange func(ctx context.Context, store *board.Store, actor, parent, child string) (*kanbanv1.LinkResponse, error)

// depended runs change on the dependency a LinkRequest names, once for the request ID in kept.
func (s *service) depended(ctx context.Context, request *kanbanv1.LinkRequest, kept *server.Receipts[*kanbanv1.LinkResponse],
	change dependencyChange) (*kanbanv1.LinkResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	parent, child := strings.TrimSpace(request.GetParent()), strings.TrimSpace(request.GetChild())
	return kept.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), parent, child), key, func() (*kanbanv1.LinkResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		answer, err := change(ctx, store, cfg.Profile(), parent, child)
		if err != nil {
			return nil, invalid(err)
		}
		return answer, nil
	})
}

func (s *service) Specify(ctx context.Context, request *kanbanv1.PlanRequest) (*kanbanv1.PlanResponse, error) {
	return s.planned(ctx, request, "specify", &s.kept.specify)
}

func (s *service) Decompose(ctx context.Context, request *kanbanv1.PlanRequest) (*kanbanv1.PlanResponse, error) {
	return s.planned(ctx, request, "decompose", &s.kept.decompose)
}

// planned runs work (specify or decompose) for a PlanRequest, once for the request ID in kept.
func (s *service) planned(ctx context.Context, request *kanbanv1.PlanRequest, work string,
	kept *server.Receipts[*kanbanv1.PlanResponse]) (*kanbanv1.PlanResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return kept.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), request.GetId()), key, func() (*kanbanv1.PlanResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		var ids []string
		if id := strings.TrimSpace(request.GetId()); id != "" {
			ids = []string{id}
		}
		tenant := strings.TrimSpace(request.GetTenant())
		out, err := s.verbs.sweep(ctx, From{Profile: cfg.Profile(), Session: request.GetSession()}, store, work, ids, request.GetAll(),
			tenant, cmp.Or(strings.TrimSpace(request.GetAuthor()), cfg.Profile()), !request.GetBackground())
		if err != nil {
			return nil, invalid(err)
		}
		response := &kanbanv1.PlanResponse{Parked: out.parked, Pending: out.pending, Message: sweepText(work, tenant, request.GetAll(), out)}
		for _, outcome := range out.outcomes {
			title := ""
			if outcome.Title != out.before[outcome.Task] {
				title = outcome.Title
			}
			response.Outcomes = append(response.Outcomes, &kanbanv1.PlanOutcome{Task: outcome.Task, Ok: outcome.OK, Reason: outcome.Reason,
				Title: title, Children: outcome.Children})
		}
		return response, nil
	})
}

// trimmed returns ids trimmed, without empty entries or repeats.
func trimmed(ids []string) []string {
	var out []string
	for _, id := range ids {
		if id = strings.TrimSpace(id); id != "" && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

func (s *service) Bulk(ctx context.Context, request *kanbanv1.BulkRequest) (*kanbanv1.BulkResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.bulk.Once(ctx, scoped(cfg.Profile(), request.GetBoard()), key, func() (*kanbanv1.BulkResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		change := bulking{ids: trimmed(request.GetIds()), status: request.Status, assignee: request.Assignee, result: request.Result,
			summary: request.Summary, model: request.Model, provider: request.Provider, effort: request.Effort, archive: request.GetArchive(),
			reclaim: request.GetReclaim()}
		if request.Priority != nil {
			priority := int(request.GetPriority())
			change.priority = &priority
		}
		if request.Metadata != nil {
			if change.metadata, err = metadataOf(request.GetMetadata(), "Metadata"); err != nil {
				return nil, invalid(err)
			}
		}
		results, err := s.verbs.bulkedOf(ctx, From{Profile: cfg.Profile()}, store, change)
		if err != nil {
			return nil, invalid(err)
		}
		response := &kanbanv1.BulkResponse{Message: bulkText(results)}
		for _, result := range results {
			response.Results = append(response.Results, &kanbanv1.BulkOutcome{Id: result.ID, Ok: result.OK, Error: result.Error})
		}
		return response, nil
	})
}

func (s *service) Swarm(ctx context.Context, request *kanbanv1.SwarmRequest) (*kanbanv1.SwarmResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.kept.swarm.Once(ctx, scoped(cfg.Profile(), request.GetBoard()), key, func() (*kanbanv1.SwarmResponse, error) {
		return s.swarmOf(lasting(ctx, key), cfg.Profile(), request)
	})
}

// swarmOf lays out the swarm a SwarmRequest describes on the board it names, created by profile unless the request names its creator.
func (s *service) swarmOf(ctx context.Context, profile string, request *kanbanv1.SwarmRequest) (*kanbanv1.SwarmResponse, error) {
	store, err := s.store(request.GetBoard())
	if err != nil {
		return nil, err
	}
	var workers []board.SwarmWorker
	for _, worker := range request.GetWorkers() {
		title := strings.TrimSpace(worker.GetTitle())
		if worker.GetMaxRuntimeSeconds() < 0 {
			return nil, invalid(misuse("max_runtime_seconds of a swarm worker must be 0 (no limit) or more."))
		}
		workers = append(workers, board.SwarmWorker{Profile: strings.TrimSpace(worker.GetProfile()), Title: title,
			Body: cmp.Or(strings.TrimSpace(worker.GetBody()), title), Skills: append([]string{}, worker.GetSkills()...),
			Priority: int(worker.GetPriority()), MaxRuntime: time.Duration(worker.GetMaxRuntimeSeconds()) * time.Second})
	}
	effort, err := effortOf(request.GetEffort())
	if err != nil {
		return nil, invalid(err)
	}
	var workspace board.Workspace
	if text := strings.TrimSpace(request.GetWorkspace()); text != "" || request.GetBranch() != "" {
		var branch *string
		if named := strings.TrimSpace(request.GetBranch()); named != "" {
			branch = &named
		}
		if workspace, err = workspaceOf(text, "workspace", branch, absolute); err != nil {
			return nil, invalid(err)
		}
	}
	project := strings.TrimSpace(request.GetProject())
	unlinked := board.NoProject(project)
	if unlinked {
		project = ""
	}
	laid, err := s.verbs.swarmed(ctx, store, board.SwarmSpec{Goal: strings.TrimSpace(request.GetGoal()),
		Title: strings.TrimSpace(request.GetTitle()), Workers: workers, Verifier: nobody(request.GetVerifier()),
		Synthesizer: nobody(request.GetSynthesizer()), Tenant: strings.TrimSpace(request.GetTenant()), Key: strings.TrimSpace(request.GetKey()),
		CreatedBy: cmp.Or(strings.TrimSpace(request.GetCreatedBy()), profile), Priority: int(request.GetPriority()),
		Workspace: workspace, Effort: effort, Project: project, Unlinked: unlinked, By: tools.AuthorOf(ctx), Guard: tools.GuardOf(ctx)})
	if err != nil {
		return nil, invalid(err)
	}
	return &kanbanv1.SwarmResponse{Root: laid.Root, Workers: laid.Workers, Verifier: laid.Verifier, Synthesizer: laid.Synthesizer,
		Message: swarmText(laid)}, nil
}

// blackboardOf lists the blackboard of the swarm whose root task is root, with message.
func (s *service) blackboardOf(ctx context.Context, store *board.Store, root, message string) (*kanbanv1.BlackboardResponse, error) {
	found, err := s.verbs.postings(ctx, store, root)
	if err != nil {
		return nil, invalid(err)
	}
	response := &kanbanv1.BlackboardResponse{Message: message}
	for _, entry := range found {
		response.Entries = append(response.Entries, &kanbanv1.BlackboardEntry{Key: entry.key, Value: entry.value, Author: entry.author})
	}
	return response, nil
}

func (s *service) Blackboard(ctx context.Context, request *kanbanv1.BlackboardRequest) (*kanbanv1.BlackboardResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	return s.blackboardOf(ctx, store, strings.TrimSpace(request.GetRoot()), "")
}

func (s *service) Post(ctx context.Context, request *kanbanv1.PostRequest) (*kanbanv1.BlackboardResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	root := strings.TrimSpace(request.GetRoot())
	return s.kept.post.Once(ctx, scoped(cfg.Profile(), request.GetBoard(), root), key, func() (*kanbanv1.BlackboardResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		said, err := s.verbs.posted(ctx, store, root, cmp.Or(strings.TrimSpace(request.GetAuthor()), cfg.Profile()), request.GetKey(),
			request.GetValue())
		if err != nil {
			return nil, invalid(err)
		}
		return s.blackboardOf(ctx, store, root, said)
	})
}

func (s *service) Estimate(ctx context.Context, request *kanbanv1.EstimateRequest) (*kanbanv1.EstimateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	scope := scoped(cfg.Profile(), request.GetBoard(), request.GetId())
	return s.kept.estimate.Once(ctx, scope, key, func() (*kanbanv1.EstimateResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		read, err := s.verbs.estimated(ctx, From{Profile: cfg.Profile()}, store, strings.TrimSpace(request.GetId()), request.GetTitle(),
			request.GetBody())
		if err != nil {
			return nil, invalid(err)
		}
		return &kanbanv1.EstimateResponse{Ok: read.ok, Reason: read.reason, Task: read.task, Tokens: int64(read.tokens),
			Complexity: read.complexity, Rationale: read.about}, nil
	})
}

func (s *service) Context(ctx context.Context, request *kanbanv1.ContextRequest) (*kanbanv1.TextResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	text, err := s.verbs.contextOf(ctx, store, request.GetId())
	if err != nil {
		return nil, invalid(err)
	}
	return &kanbanv1.TextResponse{Text: text}, nil
}

func (s *service) Log(ctx context.Context, request *kanbanv1.LogRequest) (*kanbanv1.LogResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	read, err := s.verbs.logOf(ctx, store, request.GetId(), int(request.GetTail()))
	if err != nil {
		return nil, invalid(err)
	}
	return &kanbanv1.LogResponse{Text: read.text, Size: read.size, Truncated: read.truncated}, nil
}

func (s *service) Runs(ctx context.Context, request *kanbanv1.RunsRequest) (*kanbanv1.RunsResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	_, kept, err := s.verbs.runsOf(ctx, store, request.GetId(), request.GetOutcome(), "Outcome")
	if err != nil {
		return nil, invalid(err)
	}
	response := &kanbanv1.RunsResponse{}
	for _, run := range kept {
		response.Runs = append(response.Runs, runOf(run))
	}
	return response, nil
}

func (s *service) Run(ctx context.Context, request *kanbanv1.RunRequest) (*kanbanv1.RunResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	found, err := store.Run(ctx, request.GetRun())
	if err != nil {
		return nil, invalid(err)
	}
	return &kanbanv1.RunResponse{Run: runOf(found)}, nil
}

func (s *service) Inspect(ctx context.Context, request *kanbanv1.RunRequest) (*kanbanv1.InspectResponse, error) {
	_, store, err := s.opened(ctx, request.GetProfile(), request.GetBoard())
	if err != nil {
		return nil, err
	}
	found, err := store.Run(ctx, request.GetRun())
	if err != nil {
		return nil, invalid(err)
	}
	read := s.verbs.inspected(store, found)
	response := &kanbanv1.InspectResponse{Run: found.ID, Task: found.Task, Alive: read.alive, Reason: read.reason}
	if read.alive {
		response.Session, response.Profile, response.Turns, response.Resumes = found.Session, found.Profile, int32(found.Turns),
			int32(found.Resumes)
		response.RuntimeSeconds = int64(time.Since(found.Started) / time.Second)
		response.MaxRuntimeSeconds = int64(found.MaxRuntime / time.Second)
		response.Heartbeat = stamp(found.Heartbeat)
		if !found.Heartbeat.IsZero() {
			response.HeartbeatAgeSeconds = int64(time.Since(found.Heartbeat) / time.Second)
		}
	}
	return response, nil
}

func (s *service) Terminate(ctx context.Context, request *kanbanv1.TerminateRequest) (*kanbanv1.TerminateResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	scope := scoped(cfg.Profile(), request.GetBoard(), strconv.FormatInt(request.GetRun(), 10))
	return s.kept.terminate.Once(ctx, scope, key, func() (*kanbanv1.TerminateResponse, error) {
		ctx := lasting(ctx, key)
		store, err := s.store(request.GetBoard())
		if err != nil {
			return nil, err
		}
		found, err := store.Run(ctx, request.GetRun())
		if err != nil {
			return nil, invalid(err)
		}
		said, err := s.verbs.terminated(ctx, store, cfg.Profile(), found, request.GetReason())
		if err != nil {
			return nil, invalid(err)
		}
		return &kanbanv1.TerminateResponse{Run: found.ID, Task: found.Task, Message: said}, nil
	})
}
