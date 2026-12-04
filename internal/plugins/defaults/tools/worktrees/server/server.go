package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	worktreesconfig "github.com/nickheyer/icebath/v2/internal/worktrees/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	worktreesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1/worktreesv1connect"
)

type service struct {
	config    *config.Config
	worktrees *worktrees.Worktrees
	sessions  *sessions.Registry
	// Projects whose one move of a session's folder a session entering a worktree goes through
	projects *projects.Projects
	// Tops of the checkouts folders lie in as the reads of the Worktrees page found them lately
	roots roots
}

func Register(registry *server.Registry, cfg *config.Config, host *worktrees.Worktrees, stores *sessions.Registry, folders *projects.Projects) {
	registry.Register(&service{config: cfg, worktrees: host, sessions: stores, projects: folders})
}

func (s *service) Mount(services *connect.Server) {
	worktreesv1connect.RegisterWorktreeServiceHandler(services, s)
}

// How long the top of the checkout a folder lies in answers the reads of the Worktrees page before git is asked again: long enough for one
// opening of the page, its status and then its audit, to ask git once. A folder made a repository, or one no longer, shows within it
const rootFresh = 5 * time.Second

// Tops of the checkouts folders lie in as the reads of the Worktrees page found them lately, by folder
type roots struct {
	mu   sync.Mutex
	kept map[string]root
}

// Top of the checkout a folder lies in, empty outside one, and when git was asked for it
type root struct {
	repo string
	at   time.Time
}

// Top of the checkout the folder lies in as git found it within rootFresh, otherwise as git finds it on being asked. One asked as the
// context ended is not kept, and the folders not asked of within rootFresh are let go of as each is kept
func (r *roots) of(ctx context.Context, dir string) string {
	asked := time.Now()
	r.mu.Lock()
	kept, ok := r.kept[dir]
	r.mu.Unlock()
	if ok && asked.Sub(kept.at) < rootFresh {
		return kept.repo
	}
	repo := git.Root(ctx, dir, nil)
	if ctx.Err() != nil {
		return repo
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.kept == nil {
		r.kept = map[string]root{}
	}
	for folder, other := range r.kept {
		if asked.Sub(other.at) >= rootFresh {
			delete(r.kept, folder)
		}
	}
	r.kept[dir] = root{repo: repo, at: asked}
	return repo
}

// Repository a folder is in, a refusal the user reads outside one: as the reads of the page found it within rootFresh for a read, otherwise
// as git finds it on being asked, such as for a change
func (s *service) repository(ctx context.Context, dir string, read bool) (string, error) {
	repo := ""
	if read {
		repo = s.roots.of(ctx, dir)
	} else {
		repo = git.Root(ctx, dir, nil)
	}
	if repo != "" {
		return repo, nil
	}
	return "", connect.NewError(connect.CodeFailedPrecondition, "This folder is not inside a git repository.")
}

// Settings of the profile a request names, otherwise of the terminal it came from, otherwise the one in use, whose worktree settings and
// records the request works on
func (s *service) profile(ctx context.Context, name string) (*config.Config, error) {
	return server.Profile(ctx, s.config, name)
}

func tree(t worktrees.Tree) *worktreesv1.Tree {
	return &worktreesv1.Tree{Path: t.Path, Branch: t.Branch, Repo: t.Repo}
}

func from(t *worktreesv1.Tree) worktrees.Tree {
	return worktrees.Tree{Path: t.GetPath(), Branch: t.GetBranch(), Repo: t.GetRepo()}
}

func (s *service) Status(ctx context.Context, request *worktreesv1.StatusRequest) (*worktreesv1.StatusResponse, error) {
	return &worktreesv1.StatusResponse{Repo: s.roots.of(ctx, request.GetDirectory())}, nil
}

func (s *service) List(ctx context.Context, request *worktreesv1.ListRequest) (*worktreesv1.ListResponse, error) {
	response := &worktreesv1.ListResponse{Repo: s.roots.of(ctx, request.GetDirectory())}
	if response.Repo == "" {
		return response, nil
	}
	if listing, ok := git.Output(ctx, response.Repo, nil, 10*time.Second, "worktree", "list"); ok {
		for line := range strings.Lines(listing) {
			response.Lines = append(response.Lines, strings.TrimRight(line, "\r\n"))
		}
	}
	return response, nil
}

// Days a request holds back young trees by, refused below zero
func olderThan(days *float64) error {
	if days != nil && *days < 0 {
		return connect.NewError(connect.CodeInvalidArgument, "The age a worktree is kept until must be 0 days or more.")
	}
	return nil
}

func record(r worktrees.TreeRecord) *worktreesv1.TreeRecord {
	out := &worktreesv1.TreeRecord{Name: r.Name, Path: r.Path, Branch: r.Branch, AgeDays: r.AgeDays, Verdict: r.Verdict, Reason: r.Reason,
		Untracked: r.Untracked}
	if r.SizeMB != nil {
		mb := int32(*r.SizeMB)
		out.SizeMb = &mb
	}
	return out
}

func skipped(list []worktrees.Skipped) []*worktreesv1.Skipped {
	var out []*worktreesv1.Skipped
	for _, s := range list {
		out = append(out, &worktreesv1.Skipped{Path: s.Path, Bytes: s.Bytes})
	}
	return out
}

// The trees, the worktrees outside .worktrees, the branches and the archives of the repository, read side by side and answered as they
// stand: a shallow clone is left as it is, and git's config is read once for all of them
func (s *service) Audit(ctx context.Context, request *worktreesv1.AuditRequest) (*worktreesv1.AuditResponse, error) {
	repo, err := s.repository(ctx, request.GetDirectory(), true)
	if err != nil {
		return nil, err
	}
	if err := olderThan(request.OlderThan); err != nil {
		return nil, err
	}
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	ctx = git.Remembering(ctx)
	var (
		records  []worktrees.TreeRecord
		external []worktrees.ExternalTree
		branches []worktrees.BranchRecord
		archives []worktrees.Archive
		errs     [3]error
		wg       sync.WaitGroup
	)
	wg.Go(func() { records, errs[0] = s.worktrees.Audit(ctx, cfg, repo, true, request.OlderThan, false) })
	wg.Go(func() { external, errs[1] = worktrees.External(ctx, repo) })
	wg.Go(func() { branches, errs[2] = s.worktrees.Branches(ctx, cfg, repo, false) })
	wg.Go(func() { archives = worktrees.Archives(ctx, repo) })
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	response := &worktreesv1.AuditResponse{Repo: repo}
	for _, r := range records {
		response.Trees = append(response.Trees, record(r))
	}
	for _, e := range external {
		response.External = append(response.External, &worktreesv1.ExternalTree{Path: e.Path, Branch: e.Branch, Locked: e.Locked, Missing: e.Missing})
	}
	for _, b := range branches {
		response.Branches = append(response.Branches, &worktreesv1.Branch{Name: b.Name, Verdict: b.Verdict, Reason: b.Reason})
	}
	for _, a := range archives {
		archive := &worktreesv1.Archive{Ref: a.Ref, Name: a.Name, Sha: a.Sha, Branch: a.Meta.Branch, Reason: a.Meta.Reason, Skipped: skipped(a.Meta.Skipped),
			Path: a.Meta.Path}
		if !a.Created.IsZero() {
			archive.Created = timestamppb.New(a.Created)
		}
		response.Archives = append(response.Archives, archive)
	}
	return response, nil
}

func decision(d *worktrees.Decision) *worktreesv1.Decision {
	out := &worktreesv1.Decision{Name: d.Name, Path: d.Path, Action: d.Action, Reason: d.Reason, AgeHours: d.AgeHours, Mtime: d.Mtime, Force: d.Force,
		Verdict: d.Verdict, LockState: d.Lock, TierHours: d.Tier, PlannedAt: d.Planned}
	if d.SizeMB != nil {
		mb := int32(*d.SizeMB)
		out.SizeMb = &mb
	}
	return out
}

// Whether an audit verdict keeps a tree for the work it holds, rather than for being a kanban tree or in use
func preserved(r worktrees.TreeRecord) bool {
	return r.Verdict == "keep" && !strings.Contains(r.Reason, "kanban") && !strings.Contains(r.Reason, "in use")
}

// Reclaims the trees and branches that hold no work, deepening a shallow clone first so every verdict it acts on is told from the whole
// history. Once it starts it runs to its end however the request fares, git's config read once for its audits
func (s *service) Prune(ctx context.Context, request *worktreesv1.PruneRequest) (*worktreesv1.PruneResponse, error) {
	repo, err := s.repository(ctx, request.GetDirectory(), false)
	if err != nil {
		return nil, err
	}
	if err := olderThan(request.OlderThan); err != nil {
		return nil, err
	}
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	steps := git.Remembering(context.WithoutCancel(ctx))
	dry := request.GetDryRun()
	response := &worktreesv1.PruneResponse{Repo: repo}
	if !request.GetBranchesOnly() {
		var plan []*worktrees.Decision
		if request.GetSweep() {
			settings := s.worktrees.Settings(cfg)
			plan = s.worktrees.Plan(cfg, repo, 24, request.OlderThan)
			for _, d := range plan {
				response.Sweep = append(response.Sweep, decision(d))
			}
			if !dry && !settings.Classic() {
				_, _, archived := s.worktrees.Execute(cfg, repo, plan)
				expired, err := worktrees.Expire(repo, settings.ArchiveRetentionDays, false)
				if err != nil {
					return nil, err
				}
				for _, a := range archived {
					switch {
					case a.Removed:
						response.Actions = append(response.Actions, "Archived a worktree to "+a.Ref+" and removed it.")
					case a.WhyKept != "":
						response.Actions = append(response.Actions, fmt.Sprintf("Archived a worktree to %s but kept it: %s", a.Ref, a.WhyKept))
					default:
						response.Actions = append(response.Actions, "Archived a worktree to "+a.Ref+" but kept it.")
					}
				}
				for _, ref := range expired {
					response.Actions = append(response.Actions, "Deleted the old archive "+ref+".")
				}
			}
			missing, err := worktrees.PruneMissing(repo, dry)
			if err != nil {
				return nil, err
			}
			response.Actions = append(response.Actions, missing...)
		}
		audited, err := s.worktrees.Audit(steps, cfg, repo, false, request.OlderThan, true)
		if err != nil {
			return nil, err
		}
		records := s.attended(cfg, audited, plan, request.GetKeep(), request.GetSweep())
		response.Actions = append(response.Actions, s.worktrees.Reclaim(cfg, repo, dry, records)...)
		for _, r := range records {
			if preserved(r) {
				response.Preserved = append(response.Preserved, record(r))
			}
		}
	}
	if !request.GetTreesOnly() {
		branches, err := s.worktrees.Branches(steps, cfg, repo, true)
		if err != nil {
			return nil, err
		}
		actions, err := worktrees.ReclaimBranches(repo, dry, branches)
		if err != nil {
			return nil, err
		}
		response.Actions = append(response.Actions, actions...)
	}
	return response, nil
}

// Trees of an audit the attended reclaim may take: none the user keeps. After a sweep, none it decided on and none a process works in
func (s *service) attended(cfg *config.Config, records []worktrees.TreeRecord, plan []*worktrees.Decision, keep string, sweep bool) []worktrees.TreeRecord {
	var free []worktrees.TreeRecord
	owned := map[string]bool{}
	if sweep && !s.worktrees.Settings(cfg).Classic() {
		for _, d := range plan {
			if d.Action != "skip-young" {
				owned[d.Path] = true
			}
		}
	}
	var paths []string
	for _, r := range records {
		if !owned[r.Path] && (keep == "" || r.Path != keep) {
			free = append(free, r)
			paths = append(paths, r.Path)
		}
	}
	if !sweep || s.worktrees.Settings(cfg).Classic() {
		return free
	}
	live := worktrees.Live(paths)
	var out []worktrees.TreeRecord
	for _, r := range free {
		if len(live[r.Path]) == 0 {
			out = append(out, r)
		}
	}
	return out
}

func (s *service) Restore(ctx context.Context, request *worktreesv1.RestoreRequest) (*worktreesv1.RestoreResponse, error) {
	repo, err := s.repository(ctx, request.GetDirectory(), false)
	if err != nil {
		return nil, err
	}
	if request.GetName() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Give the archived worktree to restore.")
	}
	restored, err := s.worktrees.Restore(ctx, repo, request.GetName(), request.GetPath())
	if failure, ok := errors.AsType[*worktrees.ArchiveError](err); ok {
		return &worktreesv1.RestoreResponse{Error: failure.Error()}, nil
	}
	if err != nil {
		return nil, err
	}
	return &worktreesv1.RestoreResponse{Path: restored.Path, Branch: restored.Branch, Detached: restored.Detached, Head: restored.Head, Ref: restored.Ref,
		Skipped: skipped(restored.Skipped)}, nil
}

func (s *service) Create(ctx context.Context, request *worktreesv1.CreateRequest) (*worktreesv1.CreateResponse, error) {
	response := &worktreesv1.CreateResponse{Repo: git.Root(ctx, request.GetDirectory(), nil)}
	say := func(line string) { response.Lines = append(response.Lines, line) }
	if response.Repo == "" && !request.GetLaunch() {
		return response, nil
	}
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetLaunch() && response.Repo != "" {
		if err := s.worktrees.PruneStale(ctx, cfg, response.Repo, 24); err != nil {
			say("✗ Could not make the worktree: " + err.Error() + ".")
			return response, nil
		}
		go git.Maintain(context.WithoutCancel(ctx), response.Repo, nil)
	}
	made := s.worktrees.Create(ctx, cfg, response.Repo, worktrees.Request{Name: request.GetName(), Owner: int(request.GetPid()),
		Launch: request.GetLaunch()}, cfg.GetBool(worktreesconfig.Sync), say)
	if made != nil {
		response.Tree = tree(*made)
	}
	return response, nil
}

// Settings of the profile named, otherwise of the terminal's, the store and the folder of the session of the id, which must be of that
// profile so a terminal never moves the sessions of another
func (s *service) session(ctx context.Context, profile, id string) (*config.Config, sessions.Store, string, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return nil, nil, "", err
	}
	store, err := s.sessions.Of(cfg)
	if err != nil {
		return nil, nil, "", err
	}
	session, err := store.Get(ctx, id)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return nil, nil, "", err
	case err != nil || session.GetProfile() != cfg.Profile():
		return nil, nil, "", connect.NewError(connect.CodeNotFound, "There is no session "+id+" of "+cfg.Profile()+". Your sessions are in /sessions.")
	}
	return cfg, store, session.GetDirectory(), nil
}

func (s *service) Enter(ctx context.Context, request *worktreesv1.EnterRequest) (*worktreesv1.EnterResponse, error) {
	made := from(request.GetTree())
	if !fsx.IsDir(made.Path) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The worktree "+made.Path+" is gone.")
	}
	response := &worktreesv1.EnterResponse{Lines: []string{"✓ The worktree " + made.Path + " is ready.", "Branch: " + made.Branch}}
	if request.GetSessionId() == "" {
		cfg, err := s.profile(ctx, request.GetProfile())
		if err != nil {
			return nil, err
		}
		s.worktrees.Record(cfg, made)
		response.Lines = append(response.Lines, "New sessions in this terminal start in the worktree.")
		return response, nil
	}
	cfg, _, _, err := s.session(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	// The session moves the one way every move of a session's folder goes: its commands follow where the place they run in reaches the
	// worktree, the user is told where they start, and every feature hears of it
	moved, err := s.projects.Move(ctx, cfg, request.GetSessionId(), made.Path, false)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
	}
	s.worktrees.Record(cfg, made)
	for _, line := range moved.Lines {
		if line != "" && !moved.Stayed {
			response.Lines = append(response.Lines, line)
		}
	}
	return response, nil
}

func (s *service) State(_ context.Context, request *worktreesv1.StateRequest) (*worktreesv1.StateResponse, error) {
	made := from(request.GetTree())
	state := worktrees.State(made)
	return &worktreesv1.StateResponse{State: state, InUse: state != "" && worktrees.StillInUse(made.Path, 5*time.Second, int(request.GetPid()))}, nil
}

func (s *service) Settle(ctx context.Context, request *worktreesv1.SettleRequest) (*worktreesv1.SettleResponse, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	made := from(request.GetTree())
	response := &worktreesv1.SettleResponse{}
	say := func(line string) { response.Lines = append(response.Lines, line) }
	if request.GetLaunch() {
		response.Gone = s.worktrees.Leave(cfg, made, request.GetChoice(), say, int(request.GetPid()))
		return response, nil
	}
	s.worktrees.Settle(cfg, made, request.GetChoice(), say, int(request.GetPid()))
	response.Gone = !fsx.IsDir(made.Path)
	return response, nil
}

func (s *service) Recreate(ctx context.Context, request *worktreesv1.RecreateRequest) (*worktreesv1.RecreateResponse, error) {
	cfg, _, dir, err := s.session(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return &worktreesv1.RecreateResponse{Path: s.worktrees.Recreate(cfg, dir, request.GetSessionId())}, nil
}
