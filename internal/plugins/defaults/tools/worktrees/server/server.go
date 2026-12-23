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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	worktreesconfig "github.com/lotekrelay/icebath/v2/internal/worktrees/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	worktreesv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1/worktreesv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type service struct {
	config    *config.Config
	worktrees *worktrees.Worktrees
	sessions  *sessions.Registry
	// projects handles session directory moves when entering a worktree.
	projects *projects.Projects
	// roots caches recent git repository root lookups for status/audit reads.
	roots roots
	// Answers of the requests that carried a request ID
	prunes    server.Receipts[*worktreesv1.PruneResponse]
	restores  server.Receipts[*worktreesv1.RestoreResponse]
	creates   server.Receipts[*worktreesv1.CreateResponse]
	opens     server.Receipts[*worktreesv1.OpenResponse]
	entries   server.Receipts[*worktreesv1.EnterResponse]
	settles   server.Receipts[*worktreesv1.SettleResponse]
	finishes  server.Receipts[*worktreesv1.FinishResponse]
	recreates server.Receipts[*worktreesv1.RecreateResponse]
}

// Register adds WorktreeService to registry and returns the verbs /worktree runs through it.
func Register(registry *server.Registry, cfg *config.Config, host *worktrees.Worktrees, stores *sessions.Registry, folders *projects.Projects) *Verbs {
	s := &service{config: cfg, worktrees: host, sessions: stores, projects: folders}
	registry.Register(s)
	return &Verbs{service: s}
}

func (s *service) Mount(services *connect.Server) {
	worktreesv1connect.RegisterWorktreeServiceHandler(services, s)
}

// rootFresh caps how long cached git root lookups remain valid across back-to-back Status and Audit calls.
const rootFresh = 5 * time.Second

// roots caches git root paths keyed by directory.
type roots struct {
	mu   sync.Mutex
	kept map[string]root
}

// root records a cached git root lookup and its timestamp.
type root struct {
	repo string
	at   time.Time
}

// of returns a cached git root for dir within rootFresh, or queries git and prunes expired entries.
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

// notInRepository is the refusal for a folder outside any git repository.
const notInRepository = "This folder is not inside a git repository, so it has no worktrees."

// repository resolves the git root for dir (using the cache for read-only operations) or returns FailedPrecondition.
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
	return "", connect.NewError(connect.CodeFailedPrecondition, notInRepository)
}

// guardRemote refuses non-local callers before inspecting profile or repository state.
func guardRemote(ctx context.Context) error {
	return worktrees.Guard(ctx, nil)
}

// localProfile resolves the target profile configuration after verifying the caller is local and the profile is not hosted.
func (s *service) localProfile(ctx context.Context, name string) (*config.Config, error) {
	if err := guardRemote(ctx); err != nil {
		return nil, err
	}
	cfg, err := server.Profile(ctx, s.config, name)
	if err != nil {
		return nil, err
	}
	if err := worktrees.Guard(ctx, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// session resolves the profile and the session id names in it, after the checks every worktree verb makes, and returns the conversation
// the session belongs to. A session of another profile is not found.
func (s *service) session(ctx context.Context, profile, id string) (*config.Config, string, *sessionsv1.Session, error) {
	if err := guardRemote(ctx); err != nil {
		return nil, "", nil, err
	}
	if strings.TrimSpace(id) == "" {
		return nil, "", nil, connect.NewError(connect.CodeInvalidArgument, "Name the session the worktree work is for.")
	}
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return nil, "", nil, err
	}
	if err := worktrees.Guard(ctx, cfg); err != nil {
		return nil, "", nil, err
	}
	conversation, session, err := s.worktrees.Conversation(ctx, cfg, id)
	switch {
	case err != nil && !errors.Is(err, sessions.ErrNotFound):
		return nil, "", nil, err
	case err != nil || session.GetProfile() != cfg.Profile():
		return nil, "", nil, connect.NewError(connect.CodeNotFound, "Session "+id+" was not found in profile "+cfg.Profile()+". See /sessions.")
	}
	return cfg, conversation, session, nil
}

func tree(t worktrees.Tree) *worktreesv1.Tree {
	return &worktreesv1.Tree{Path: t.Path, Branch: t.Branch, Repo: t.Repo}
}

func from(t *worktreesv1.Tree) worktrees.Tree {
	return worktrees.Tree{Path: t.GetPath(), Branch: t.GetBranch(), Repo: t.GetRepo()}
}

// settled returns what settling a worktree did as a client reads it, or nil before it was settled.
func settled(said *worktrees.Settled) *worktreesv1.Settled {
	if said == nil {
		return nil
	}
	return &worktreesv1.Settled{Outcome: said.Outcome, Reason: said.Reason, Archive: said.Archive, At: timestamppb.New(said.At)}
}

// owned returns a worktree a session owns as a client reads it, with what it holds while it exists.
func owned(t worktrees.Owned) *worktreesv1.OwnedTree {
	out := &worktreesv1.OwnedTree{Tree: tree(t.Tree), Started: t.Started, Base: t.From, Present: t.Present(), Settled: settled(t.Settled)}
	if !t.Made.IsZero() {
		out.Made = timestamppb.New(t.Made)
	}
	if out.Present {
		out.State = worktrees.State(t.Tree)
	}
	return out
}

func (s *service) Status(ctx context.Context, request *worktreesv1.StatusRequest) (*worktreesv1.StatusResponse, error) {
	if _, err := s.localProfile(ctx, ""); err != nil {
		return nil, err
	}
	return &worktreesv1.StatusResponse{Repo: s.roots.of(ctx, request.GetDirectory())}, nil
}

func (s *service) List(ctx context.Context, request *worktreesv1.ListRequest) (*worktreesv1.ListResponse, error) {
	if _, err := s.localProfile(ctx, ""); err != nil {
		return nil, err
	}
	repo := s.roots.of(ctx, request.GetDirectory())
	return &worktreesv1.ListResponse{Repo: repo, Lines: listed(ctx, repo)}, nil
}

// listed returns the git worktrees of repo, one a line as git lists them, or nil when repo is empty or cannot be listed.
func listed(ctx context.Context, repo string) []string {
	var lines []string
	if repo == "" {
		return nil
	}
	if listing, ok := git.Output(ctx, repo, nil, 10*time.Second, "worktree", "list"); ok {
		for line := range strings.Lines(listing) {
			lines = append(lines, strings.TrimRight(line, "\r\n"))
		}
	}
	return lines
}

// olderThan validates that an optional age threshold is non-negative.
func olderThan(days *float64) error {
	if days != nil && *days < 0 {
		return connect.NewError(connect.CodeInvalidArgument, "Minimum age threshold must be 0 days or greater.")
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

// Audit concurrently inspects managed worktrees, external worktrees, branches, and archives for the repository.
func (s *service) Audit(ctx context.Context, request *worktreesv1.AuditRequest) (*worktreesv1.AuditResponse, error) {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	repo, err := s.repository(ctx, request.GetDirectory(), true)
	if err != nil {
		return nil, err
	}
	if err := olderThan(request.OlderThan); err != nil {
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

// preserved reports whether a kept worktree is preserved for user changes rather than kanban or active-process locks.
func preserved(r worktrees.TreeRecord) bool {
	return r.Verdict == "keep" && !strings.Contains(r.Reason, "kanban") && !strings.Contains(r.Reason, "in use")
}

// Prune reclaims safe worktrees and merged branches after deepening shallow clones, running to completion once started.
func (s *service) Prune(ctx context.Context, request *worktreesv1.PruneRequest) (*worktreesv1.PruneResponse, error) {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	repo, err := s.repository(ctx, request.GetDirectory(), false)
	if err != nil {
		return nil, err
	}
	if err := olderThan(request.OlderThan); err != nil {
		return nil, err
	}
	return s.prunes.Once(ctx, cfg.Profile()+"\x00"+repo, request.GetRequestId(), func() (*worktreesv1.PruneResponse, error) {
		return s.prune(ctx, cfg, repo, request)
	})
}

// prune reclaims what request asks of repo in cfg's profile, running to completion once started.
func (s *service) prune(ctx context.Context, cfg *config.Config, repo string,
	request *worktreesv1.PruneRequest) (*worktreesv1.PruneResponse, error) {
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
					response.Actions = append(response.Actions, "Deleted expired archive "+ref+".")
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
		response.Actions = append(response.Actions, worktrees.ReclaimBranches(repo, dry, branches)...)
	}
	return response, nil
}

// attended filters audited worktrees to exclude user-kept, sweep-handled, and live-process worktrees.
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
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	repo, err := s.repository(ctx, request.GetDirectory(), false)
	if err != nil {
		return nil, err
	}
	if request.GetName() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Specify the archived worktree name to restore.")
	}
	scope := cfg.Profile() + "\x00" + repo + "\x00" + request.GetName()
	return s.restores.Once(ctx, scope, request.GetRequestId(), func() (*worktreesv1.RestoreResponse, error) {
		// A restore once begun runs to its end, so a request sent again after a lost connection reads where the worktree went.
		restored, err := s.worktrees.Restore(context.WithoutCancel(ctx), cfg, repo, request.GetName(), request.GetPath())
		if failure, ok := errors.AsType[*worktrees.ArchiveError](err); ok {
			return &worktreesv1.RestoreResponse{Error: failure.Error()}, nil
		}
		if err != nil {
			return nil, err
		}
		return &worktreesv1.RestoreResponse{Path: restored.Path, Branch: restored.Branch, Detached: restored.Detached, Head: restored.Head,
			Ref: restored.Ref, Skipped: skipped(restored.Skipped)}, nil
	})
}

func (s *service) Create(ctx context.Context, request *worktreesv1.CreateRequest) (*worktreesv1.CreateResponse, error) {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	owner := ""
	if id := request.GetSessionId(); id != "" {
		if cfg, owner, _, err = s.session(ctx, request.GetProfile(), id); err != nil {
			return nil, err
		}
	}
	repo, err := s.repository(ctx, request.GetDirectory(), false)
	if err != nil {
		return nil, err
	}
	return s.creates.Once(ctx, cfg.Profile()+"\x00"+repo, request.GetRequestId(), func() (*worktreesv1.CreateResponse, error) {
		response := &worktreesv1.CreateResponse{Repo: repo}
		say := func(line string) { response.Lines = append(response.Lines, line) }
		// A worktree once begun is made to its end, so a request sent again after a lost connection reads where it is.
		made := s.worktrees.Create(context.WithoutCancel(ctx), cfg, repo, worktrees.Request{Name: request.GetName(), Session: owner,
			Started: request.GetStarted()}, cfg.GetBool(worktreesconfig.Sync), say)
		if made != nil {
			response.Tree = tree(*made)
		}
		return response, nil
	})
}

// Open makes a worktree from the folder of the session the request names, moves the session into it and gives the tree to the session,
// settling the tree again by the server's own rule when the move fails.
func (s *service) Open(ctx context.Context, request *worktreesv1.OpenRequest) (*worktreesv1.OpenResponse, error) {
	cfg, conversation, session, err := s.session(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	repo := git.Root(ctx, session.GetDirectory(), nil)
	if repo == "" {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "The session's folder is not inside a git repository, so it cannot have a "+
			"worktree.")
	}
	return s.opens.Once(ctx, cfg.Profile()+"\x00"+session.GetId(), request.GetRequestId(), func() (*worktreesv1.OpenResponse, error) {
		// The worktree and the move once begun run to their end, so a request sent again after a lost connection reads where the
		// session went.
		ctx := context.WithoutCancel(ctx)
		response := &worktreesv1.OpenResponse{}
		say := func(line string) { response.Lines = append(response.Lines, line) }
		made := s.worktrees.Create(ctx, cfg, repo, worktrees.Request{Name: request.GetName(), Session: conversation},
			cfg.GetBool(worktreesconfig.Sync), say)
		if made == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "The worktree could not be made. "+worktrees.Told(response.Lines))
		}
		moved, err := s.projects.Move(ctx, cfg, session.GetId(), made.Path, false)
		if err != nil {
			said := "Created the worktree " + made.Path + ", but could not move the session into it. " + strs.Full(err.Error())
			left, settleErr := s.worktrees.SettleTree(ctx, cfg, *made, "", conversation, say)
			switch {
			case settleErr != nil:
				said += " It could not be removed again: " + strs.Full(settleErr.Error())
			case left.Outcome == worktrees.OutcomeKept:
				said += " The worktree stays because of " + left.Reason + "."
			default:
				said += " The worktree was removed again."
			}
			return nil, connect.NewError(connect.CodeFailedPrecondition, said)
		}
		response.Tree = tree(*made)
		for _, line := range moved.Lines {
			if line != "" && !moved.Stayed {
				say(line)
			}
		}
		return response, nil
	})
}

func (s *service) Enter(ctx context.Context, request *worktreesv1.EnterRequest) (*worktreesv1.EnterResponse, error) {
	if err := guardRemote(ctx); err != nil {
		return nil, err
	}
	made := from(request.GetTree())
	cfg, _, session, err := s.session(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + session.GetId() + "\x00" + made.Path
	return s.entries.Once(ctx, scope, request.GetRequestId(), func() (*worktreesv1.EnterResponse, error) {
		if !fsx.IsDir(made.Path) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, "Worktree "+made.Path+" no longer exists.")
		}
		response := &worktreesv1.EnterResponse{Lines: []string{"✓ The worktree " + made.Path + " is ready.", "Branch: " + made.Branch}}
		// Move the session directory through projects.Move so the session's commands and its watchers follow it. The move once begun runs
		// to its end, so a request sent again after a lost connection reads where the session went.
		moved, err := s.projects.Move(context.WithoutCancel(ctx), cfg, session.GetId(), made.Path, false)
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		if s.worktrees.Adopt(cfg, made, session) {
			response.Lines = append(response.Lines, "The session owns the worktree now, and it is settled when the session ends.")
		}
		for _, line := range moved.Lines {
			if line != "" && !moved.Stayed {
				response.Lines = append(response.Lines, line)
			}
		}
		return response, nil
	})
}

func (s *service) State(ctx context.Context, request *worktreesv1.StateRequest) (*worktreesv1.StateResponse, error) {
	conversation := ""
	if id := request.GetSessionId(); id != "" {
		_, owner, _, err := s.session(ctx, request.GetProfile(), id)
		if err != nil {
			return nil, err
		}
		conversation = owner
	} else if _, err := s.localProfile(ctx, request.GetProfile()); err != nil {
		return nil, err
	}
	made := from(request.GetTree())
	response := &worktreesv1.StateResponse{State: worktrees.State(made)}
	if fsx.IsDir(made.Path) {
		response.InUse = s.worktrees.Busy(ctx, made, conversation) != ""
	}
	return response, nil
}

func (s *service) Owned(ctx context.Context, request *worktreesv1.OwnedRequest) (*worktreesv1.OwnedResponse, error) {
	cfg, conversation, _, err := s.session(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	response := &worktreesv1.OwnedResponse{}
	for _, t := range s.worktrees.Of(cfg, conversation) {
		response.Trees = append(response.Trees, owned(t))
	}
	return response, nil
}

func (s *service) Settle(ctx context.Context, request *worktreesv1.SettleRequest) (*worktreesv1.SettleResponse, error) {
	cfg, err := s.localProfile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := worktrees.Choice(request.GetChoice()); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	conversation := ""
	if id := request.GetSessionId(); id != "" {
		if cfg, conversation, _, err = s.session(ctx, request.GetProfile(), id); err != nil {
			return nil, err
		}
	}
	made := from(request.GetTree())
	return s.settles.Once(ctx, cfg.Profile()+"\x00"+made.Path, request.GetRequestId(), func() (*worktreesv1.SettleResponse, error) {
		response := &worktreesv1.SettleResponse{}
		// A settle once begun runs to its end, so a request sent again after a lost connection reads what became of the worktree.
		said, err := s.worktrees.SettleTree(context.WithoutCancel(ctx), cfg, made, request.GetChoice(), conversation, func(line string) {
			response.Lines = append(response.Lines, line)
		})
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		response.Gone, response.Settled = !fsx.IsDir(made.Path), settled(&said)
		return response, nil
	})
}

func (s *service) Finish(ctx context.Context, request *worktreesv1.FinishRequest) (*worktreesv1.FinishResponse, error) {
	cfg, _, session, err := s.session(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	return s.finishes.Once(ctx, cfg.Profile()+"\x00"+session.GetId(), request.GetRequestId(), func() (*worktreesv1.FinishResponse, error) {
		response := &worktreesv1.FinishResponse{}
		// The settles once begun run to their end, so a request sent again after a lost connection reads what became of the worktrees.
		finished, err := s.worktrees.Finish(context.WithoutCancel(ctx), cfg, session.GetId(), request.GetChoices(), request.GetChoice(),
			func(line string) {
				response.Lines = append(response.Lines, line)
			})
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		for _, done := range finished {
			response.Trees = append(response.Trees, &worktreesv1.Finished{Tree: owned(done.Owned), Pending: done.Pending != ""})
		}
		return response, nil
	})
}

func (s *service) Recreate(ctx context.Context, request *worktreesv1.RecreateRequest) (*worktreesv1.RecreateResponse, error) {
	cfg, _, session, err := s.session(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + session.GetId()
	return s.recreates.Once(ctx, scope, request.GetRequestId(), func() (*worktreesv1.RecreateResponse, error) {
		return &worktreesv1.RecreateResponse{Path: s.worktrees.Recreate(cfg, session.GetDirectory(), session.GetId())}, nil
	})
}
