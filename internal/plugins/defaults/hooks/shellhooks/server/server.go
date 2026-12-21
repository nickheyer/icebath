// Package server implements the Connect RPC service for managing shell hooks, hook folders, and outbound webhooks.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	shellconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/config"
	shellhooks "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/shellhooks/hooks"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/tools"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type service struct {
	config *config.Config
	shell  *shellhooks.Registrant
	// Hook host receiving --accept-hooks approvals for consent-requiring registrants.
	hooks *hooks.Hooks
	// catalog lists the registered tools a hook matcher can name, nil when there are none to list.
	catalog *tools.Registry
}

func Register(registry *server.Registry, cfg *config.Config, shell *shellhooks.Registrant, host *hooks.Hooks, catalog *tools.Registry) {
	shell.Guard(cfg)
	registry.Register(&service{config: cfg, shell: shell, hooks: host, catalog: catalog})
}

func (s *service) Mount(services *connect.Server) {
	hooksv1connect.RegisterHooksServiceHandler(services, s)
}

// Guards keeps to the user, as writing the hook settings through ConfigService.Set is, what lets a command run or agent events leave
// this computer: adding and editing hooks and webhooks, approving hooks and hook folders, turning a folder on, and running a hook or a
// folder on demand whether or not it is approved (Test, TestFolder). An agent process never calls them, and a program nothing shows to be
// the user's waits for the user's word. Removing and revoking only take away, and Check runs only the hooks already approved, as an event
// would and as CronService runs a job now, so they are not guarded.
func (s *service) Guards() map[string]string {
	return map[string]string{
		hooksv1connect.HooksServiceAddProcedure:          server.CanLower,
		hooksv1connect.HooksServiceEditProcedure:         server.CanLower,
		hooksv1connect.HooksServiceAllowProcedure:        server.CanLower,
		hooksv1connect.HooksServiceAcceptProcedure:       server.CanLower,
		hooksv1connect.HooksServiceTestProcedure:         server.CanLower,
		hooksv1connect.HooksServiceAddWebhookProcedure:   server.CanLower,
		hooksv1connect.HooksServiceEditWebhookProcedure:  server.CanLower,
		hooksv1connect.HooksServiceAllowFolderProcedure:  server.CanLower,
		hooksv1connect.HooksServiceSwitchFolderProcedure: server.CanLower,
		hooksv1connect.HooksServiceTestFolderProcedure:   server.CanLower,
	}
}

// refused maps *shellhooks.Refusal errors to Connect FailedPrecondition errors.
func refused(err error) error {
	if refusal, ok := errors.AsType[*shellhooks.Refusal](err); ok {
		return connect.NewError(connect.CodeFailedPrecondition, refusal.Message)
	}
	return err
}

func (s *service) List(ctx context.Context, request *hooksv1.ListRequest) (*hooksv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.listing(cfg)
}

// listing builds the full hooks, hook folders, and webhooks state for cfg, preserving unexpanded config values.
func (s *service) listing(cfg *config.Config) (*hooksv1.ListResponse, error) {
	views, targets, err := s.shell.Overview(cfg)
	if err != nil {
		return nil, err
	}
	accept := cfg.GetBool(shellconfig.AutoAccept)
	runs := s.shell.Runs(cfg)
	out := &hooksv1.ListResponse{Hooks: []*hooksv1.Hook{}, Webhooks: []*hooksv1.Webhook{}, Events: shellhooks.Events(), Points: hooks.Points(),
		AcceptAll: accept, Ignored: shellhooks.Ignored(cfg), Folders: []*hooksv1.Folder{}, FoldersOn: cfg.GetBool(shellconfig.Folders),
		Roots: shellhooks.Roots(cfg)}
	for _, name := range out.Points {
		out.Described = append(out.Described, s.described(cfg, name))
	}
	for _, view := range views {
		point, _ := hooks.PointOf(view.Event)
		ran, ok := runs[shellhooks.HookKey(view.Spec)]
		out.Hooks = append(out.Hooks, &hooksv1.Hook{Event: view.Event, Command: view.Written, Matcher: view.Matcher.Written,
			Timeout: int32(view.Timeout), FailClosed: view.FailClosed, Allowed: view.Allowed, ApprovedAt: instant(view.ApprovedAt),
			Changed: view.Drift == 1, ChangedWas: instant(view.DriftWas), ChangedNow: instant(view.DriftNow), State: view.State(accept),
			Tool: point.Tool, Blocking: point.Blocking, Unasked: accept && !view.Allowed, Last: lastRun(ran, ok),
			Unfired: s.shell.Unfired(view.Event)})
	}
	for _, f := range s.shell.Folders(cfg) {
		ran, ok := runs[shellhooks.FolderKey(f.Dir)]
		folder := &hooksv1.Folder{Name: f.Base, Title: f.Folder.Name, Description: f.Folder.Description, Path: f.Dir, From: f.From,
			Command: f.Folder.Command, Timeout: int32(f.Folder.Timeout), Off: f.Off, Allowed: f.Allowed, Changed: f.Changed, Unasked: f.Unasked,
			ApprovedAt: instant(f.ApprovedAt), State: f.State(), Notes: f.Folder.Notes, Last: lastRun(ran, ok)}
		if f.Err != nil {
			folder.Title, folder.Problem = f.Base, f.Err.Error()
		}
		for _, event := range f.Folder.Events {
			folder.Events = append(folder.Events, event.Name)
		}
		folder.Unfired = s.shell.Idle(f)
		out.Folders = append(out.Folders, folder)
	}
	for _, target := range targets {
		webhook := &hooksv1.Webhook{Label: target.Label(), Url: target.Address, Events: target.Events, Matcher: target.Matcher.Written,
			Timeout: int32(target.Timeout), Signed: target.Secret != "", Key: target.Key, Name: target.Name, SecretEnv: target.Variable,
			State: target.State()}
		for _, event := range target.Events {
			if point, _ := hooks.PointOf(event); point.Tool {
				webhook.Tool = true
			}
		}
		webhook.Unfired = s.shell.Unposted(target)
		if target.Missing {
			webhook.Unsigned = target.Variable + " is not set"
		}
		out.Webhooks = append(out.Webhooks, webhook)
	}
	return out, nil
}

// described builds metadata, sample payload JSON, and emission sites for hook point name.
func (s *service) described(cfg *config.Config, name string) *hooksv1.Point {
	point := &hooksv1.Point{Name: name, Answers: hooks.Answers(name)}
	if known, _ := hooks.PointOf(name); known.NoShell {
		if example, ok := hooks.Example(name); ok {
			if text, err := json.MarshalIndent(example, "", "  "); err == nil {
				point.Example = string(text)
			}
		}
	} else if text, err := shellhooks.Input(context.Background(), cfg, name); err == nil {
		point.Example = text
	}
	for _, site := range s.hooks.Fired(name) {
		point.Sites = append(point.Sites, &hooksv1.Site{By: site.By, When: site.When})
	}
	return point
}

// lastRun converts a shellhooks.Ran summary into its proto representation, or nil if never executed.
func lastRun(ran shellhooks.Ran, ok bool) *hooksv1.LastRun {
	if !ok {
		return nil
	}
	out := &hooksv1.LastRun{At: timestamppb.New(ran.At), Took: durationpb.New(ran.Took), Outcome: ran.Outcome, Failure: ran.Failure,
		Failures: int32(ran.Failures), Lates: int32(ran.Lates), Runs: int32(ran.Runs)}
	if !ran.FailedAt.IsZero() {
		out.FailedAt = timestamppb.New(ran.FailedAt)
	}
	return out
}

// instant parses an RFC3339Nano timestamp string into a proto Timestamp, returning nil on error.
func instant(text string) *timestamppb.Timestamp {
	at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(text))
	if err != nil {
		return nil
	}
	return timestamppb.New(at)
}

// fields maps EditRequest fields to raw config keys and values.
func fields(request *hooksv1.EditRequest) map[string]any {
	out := map[string]any{}
	for _, field := range request.GetFields() {
		switch field {
		case shellconfig.Command:
			out[field] = request.GetTo()
		case shellconfig.Matcher:
			out[field] = request.GetMatcher()
		case shellconfig.Timeout:
			if request.GetTimeout() > 0 {
				out[field] = int(request.GetTimeout())
			} else {
				out[field] = nil
			}
		case shellconfig.Block:
			if request.GetFailClosed() {
				out[field] = true
			} else {
				out[field] = nil
			}
		default:
			out[field] = nil
		}
	}
	return out
}

// changed returns the updated hooks listing after a mutation, translating refusal errors.
func (s *service) changed(cfg *config.Config, removed int, said, key string, err error) (*hooksv1.ChangeResponse, error) {
	if err != nil {
		return nil, refused(err)
	}
	listing, err := s.listing(cfg)
	if err != nil {
		return nil, err
	}
	return &hooksv1.ChangeResponse{Hooks: listing, Removed: int32(removed), Said: said, Key: key}, nil
}

// existing resolves the profile config and raw configured hook command matching command.
func (s *service) existing(ctx context.Context, profile, event, command string) (*config.Config, string, error) {
	cfg, err := server.Profile(ctx, s.config, profile)
	if err != nil {
		return nil, "", err
	}
	return cfg, s.shell.Stored(cfg, event, strings.TrimSpace(command)), nil
}

func (s *service) Add(ctx context.Context, request *hooksv1.AddRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.shell.AddHook(cfg, shellhooks.Hook{Event: request.GetEvent(), Command: strings.TrimSpace(request.GetCommand()),
		Matcher: request.GetMatcher(), Timeout: int(request.GetTimeout()), Block: request.GetFailClosed()}, request.GetAllow())
	return s.changed(cfg, 0, said, "", err)
}

func (s *service) Edit(ctx context.Context, request *hooksv1.EditRequest) (*hooksv1.ChangeResponse, error) {
	cfg, command, err := s.existing(ctx, request.GetProfile(), request.GetEvent(), request.GetCommand())
	if err != nil {
		return nil, err
	}
	said, err := s.shell.EditHook(cfg, request.GetEvent(), command, fields(request))
	return s.changed(cfg, 0, said, "", err)
}

func (s *service) Remove(ctx context.Context, request *hooksv1.RemoveRequest) (*hooksv1.ChangeResponse, error) {
	cfg, command, err := s.existing(ctx, request.GetProfile(), request.GetEvent(), request.GetCommand())
	if err != nil {
		return nil, err
	}
	title := shellconfig.PointOf(request.GetEvent()).Title
	removed, err := s.shell.Remove(cfg, request.GetEvent(), command)
	if err == nil && removed == 0 {
		err = &shellhooks.Refusal{Message: "Hook " + command + " was not found on " + title + "."}
	}
	return s.changed(cfg, removed, "Removed "+command+" from "+title+".", "", err)
}

func (s *service) Allow(ctx context.Context, request *hooksv1.AllowRequest) (*hooksv1.ChangeResponse, error) {
	cfg, command, err := s.existing(ctx, request.GetProfile(), request.GetEvent(), request.GetCommand())
	if err != nil {
		return nil, err
	}
	return s.changed(cfg, 0, "Approved "+command+".", "", s.shell.Approve(cfg, request.GetEvent(), command))
}

func (s *service) Revoke(ctx context.Context, request *hooksv1.RevokeRequest) (*hooksv1.ChangeResponse, error) {
	cfg, command, err := s.existing(ctx, request.GetProfile(), request.GetEvent(), request.GetCommand())
	if err != nil {
		return nil, err
	}
	removed, err := s.shell.Revoke(cfg, command)
	said := "Revoked approval for " + command + "; the hook remains in settings."
	if removed == 0 {
		said = command + " was not approved; no changes made."
	}
	return s.changed(cfg, removed, said, "", err)
}

func (s *service) AddWebhook(ctx context.Context, request *hooksv1.AddWebhookRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key, said, err := s.shell.AddWebhook(cfg, request.GetUrl(), request.GetEvents())
	return s.changed(cfg, 0, said, key, err)
}

func (s *service) EditWebhook(ctx context.Context, request *hooksv1.EditWebhookRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	var value any
	if err := yaml.Unmarshal([]byte(request.GetValue()), &value); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Invalid YAML value: "+err.Error())
	}
	said, err := s.shell.EditWebhook(cfg, request.GetKey(), request.GetField(), value)
	return s.changed(cfg, 0, said, request.GetKey(), err)
}

func (s *service) RemoveWebhook(ctx context.Context, request *hooksv1.RemoveWebhookRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.shell.RemoveWebhook(cfg, request.GetKey())
	return s.changed(cfg, 0, said, request.GetKey(), err)
}

func (s *service) TestWebhook(ctx context.Context, request *hooksv1.TestWebhookRequest) (*hooksv1.TestWebhookResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	ok, status, said, err := s.shell.TestWebhook(ctx, cfg, request.GetKey())
	if err != nil {
		return nil, refused(err)
	}
	return &hooksv1.TestWebhookResponse{Ok: ok, Status: int32(status), Said: said}, nil
}

// run converts a shellhooks.Run result into its proto representation.
func run(r *shellhooks.Run) *hooksv1.Run {
	if r == nil {
		return nil
	}
	out := &hooksv1.Run{Error: r.Error, TimedOut: r.TimedOut, Truncated: r.Truncated, Took: durationpb.New(r.Took), Stdout: r.Stdout,
		Stderr: r.Stderr, Directive: shellhooks.Wire(r.Directive)}
	if r.Code != nil {
		out.Exited, out.ExitCode = true, int32(*r.Code)
	}
	return out
}

func (s *service) Test(ctx context.Context, request *hooksv1.TestRequest) (*hooksv1.TestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetCommand() != "" {
		command := s.shell.Stored(cfg, request.GetEvent(), request.GetCommand())
		r, err := s.shell.TestOne(ctx, cfg, request.GetEvent(), command, request.GetTool())
		if err != nil {
			return nil, refused(err)
		}
		return &hooksv1.TestResponse{Runs: []*hooksv1.Tested{{Command: command, Run: run(r)}}}, nil
	}
	var fields map[string]any
	if payload := request.GetPayload(); payload != "" {
		if err := json.Unmarshal([]byte(payload), &fields); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, "Sample event payload must be a JSON object: "+strs.Sentence(err.Error()))
		}
	}
	specs, runs, err := s.shell.Test(ctx, cfg, request.GetEvent(), request.GetTool(), fields)
	if err != nil {
		return nil, err
	}
	out := &hooksv1.TestResponse{}
	for i, spec := range specs {
		out.Runs = append(out.Runs, &hooksv1.Tested{Command: spec.Written, Run: run(runs[i])})
	}
	return out, nil
}

func (s *service) Check(ctx context.Context, request *hooksv1.CheckRequest) (*hooksv1.CheckResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	var specs []shellhooks.Spec
	if request.GetEvent() == "" && request.GetCommand() == "" {
		specs = s.shell.Configured(cfg)
	} else {
		spec, ok := s.shell.Find(cfg, request.GetEvent(), s.shell.Stored(cfg, request.GetEvent(), request.GetCommand()))
		if !ok {
			return nil, refused(&shellhooks.Refusal{Message: "Hook " + request.GetCommand() + " was not found on " + shellconfig.PointOf(request.GetEvent()).Title + "."})
		}
		specs = []shellhooks.Spec{spec}
	}
	out := &hooksv1.CheckResponse{}
	for _, spec := range specs {
		check, err := s.shell.Check(ctx, cfg, spec)
		if err != nil {
			return nil, err
		}
		out.Checks = append(out.Checks, &hooksv1.Checked{Event: spec.Event, Command: spec.Written, Timeout: int32(spec.Timeout),
			Runnable: check.Runnable, Allowed: check.Allowed, ApprovedAt: instant(check.ApprovedAt), Compared: check.Compared,
			Changed: check.Compared && check.Drift == 1, ChangedWas: instant(check.DriftWas), ChangedNow: instant(check.DriftNow),
			Run: run(check.Run), Output: check.Output, Problems: int32(check.Problems), Listed: check.Listed})
	}
	return out, nil
}

func (s *service) Accept(ctx context.Context, request *hooksv1.AcceptRequest) (*hooksv1.AcceptResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	waiting := func() int {
		views, _, _ := s.shell.Overview(cfg)
		n := 0
		for _, view := range views {
			if !view.Allowed {
				n++
			}
		}
		for _, f := range s.shell.Folders(cfg) {
			if f.Err == nil && !f.Allowed {
				n++
			}
		}
		return n
	}
	before := waiting()
	if err := s.hooks.Accept(ctx, cfg); err != nil {
		return nil, err
	}
	return &hooksv1.AcceptResponse{Allowed: int32(before - waiting())}, nil
}

func (s *service) AllowFolder(ctx context.Context, request *hooksv1.FolderRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	err = s.shell.AllowFolder(cfg, request.GetName())
	return s.changed(cfg, 0, "Approved hook folder "+request.GetName()+". Re-approval will be required if HOOK.yaml or its command changes.",
		"", err)
}

func (s *service) RevokeFolder(ctx context.Context, request *hooksv1.FolderRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	was, err := s.shell.RevokeFolder(cfg, request.GetName())
	said := "Revoked approval for hook folder " + request.GetName() + "; its files remain on disk."
	removed := 1
	if !was {
		said, removed = "Hook folder "+request.GetName()+" was not approved; no changes made.", 0
	}
	return s.changed(cfg, removed, said, "", err)
}

func (s *service) SwitchFolder(ctx context.Context, request *hooksv1.SwitchFolderRequest) (*hooksv1.ChangeResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := s.shell.SwitchFolder(cfg, request.GetName(), request.GetOn())
	return s.changed(cfg, 0, said, "", err)
}

func (s *service) TestFolder(ctx context.Context, request *hooksv1.TestFolderRequest) (*hooksv1.TestResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	r, err := s.shell.TestFolder(ctx, cfg, request.GetName(), request.GetEvent())
	if err != nil {
		return nil, refused(err)
	}
	return &hooksv1.TestResponse{Runs: []*hooksv1.Tested{{Command: request.GetName(), Run: run(r)}}}, nil
}
