package launch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cast"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	worktreesconfig "github.com/nickheyer/icebath/v2/internal/worktrees/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	worktreesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/worktrees/v1/worktreesv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Trees tracks the launch worktree and any worktrees created via /worktree new for cleanup on exit.
type Trees struct {
	mu      sync.Mutex
	launch  *worktreesv1.Tree
	created []*worktreesv1.Tree
}

// Made records a worktree created via /worktree new as the active worktree.
func (t *Trees) Made(tree *worktreesv1.Tree) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.created = append(t.created, tree)
}

// Active returns the most recently created worktree, or the launch worktree if none were created.
func (t *Trees) Active() *worktreesv1.Tree {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.created) > 0 {
		return t.created[len(t.created)-1]
	}
	return t.launch
}

// launcher creates or restores a session worktree around launch and settles created worktrees on exit.
type launcher struct {
	trees *Trees
}

func Register(registry *launch.Registry, trees *Trees) {
	registry.Register(&launcher{trees: trees})
}

func (l *launcher) Flags() []launch.Flag {
	return []launch.Flag{{Names: []string{"-w", "--worktree"}, Help: "Run the session in its own git worktree"}}
}

// own reports whether the active profile is configured to launch sessions in their own worktrees.
func own(ctx context.Context, settings configv1connect.ConfigServiceClient) bool {
	setting, err := settings.Value(ctx, &configv1.ValueRequest{Key: worktreesconfig.Own, Raw: true})
	if err != nil || !setting.GetFound() {
		return false
	}
	var held any
	yaml.Unmarshal([]byte(setting.GetJson()), &held)
	return cast.ToBool(held)
}

// say prints server output lines after stripping ANSI escapes, control chars, and Unicode TAG characters.
func say(lines []string) {
	for _, line := range lines {
		fmt.Println(term.StripTags(term.SanitizeDisplay(line)))
	}
}

// reason extracts and sanitizes a terminal-safe RPC error message.
func reason(ctx context.Context, err error) string {
	return strs.Full(term.StripTags(term.SanitizeDisplay(rpcerr.Reason(ctx, err))))
}

// Around creates or recreates a worktree for the launched session and settles worktrees on exit.
func (l *launcher) Around(ctx context.Context, conn *connect.Client, given launch.Given, run launch.Run) error {
	service := worktreesv1connect.NewWorktreeServiceClient(conn)
	want := given.Has("-w") || own(ctx, configv1connect.NewConfigServiceClient(conn))
	start := launch.Folder(ctx)
	if start == "" {
		return errors.New("Could not determine the launch working folder.")
	}
	if id := sessions.Resumed(ctx); id != "" && !want && !sessions.KeepCwd(ctx) {
		if recreated, err := service.Recreate(ctx, &worktreesv1.RecreateRequest{SessionId: id}); err == nil && recreated.GetPath() != "" {
			fmt.Println("Recreated this session's worktree at " + recreated.GetPath() + ".")
			ctx = launch.WithFolder(ctx, recreated.GetPath())
		}
	}
	if want {
		created, err := service.Create(ctx, &worktreesv1.CreateRequest{Directory: start, Pid: int64(os.Getpid()), Launch: true})
		if err != nil {
			fmt.Fprintln(os.Stderr, "✗ Could not create worktree. "+reason(ctx, err))
			return cli.Exit(1)
		}
		say(created.GetLines())
		if created.GetTree() == nil {
			return cli.Exit(1)
		}
		ctx = launch.WithFolder(ctx, created.GetTree().GetPath())
		l.trees.mu.Lock()
		l.trees.launch = created.GetTree()
		l.trees.mu.Unlock()
	}
	err := run(ctx)
	ctx = context.WithoutCancel(ctx)
	l.settleMade(ctx, service)
	l.trees.mu.Lock()
	tree := l.trees.launch
	l.trees.launch = nil
	l.trees.mu.Unlock()
	if tree != nil {
		choice := ""
		if err == nil {
			choice = ask(ctx, service, tree)
		}
		if settled, settleErr := service.Settle(ctx, &worktreesv1.SettleRequest{Tree: tree, Choice: choice, Launch: true,
			Pid: int64(os.Getpid())}); settleErr == nil {
			say(settled.GetLines())
		} else {
			fmt.Fprintln(os.Stderr, "✗ Could not clean up worktree "+tree.GetPath()+". "+reason(ctx, settleErr))
		}
	}
	return err
}

// settleMade settles worktrees created via /worktree new in reverse order, prompting for the most recent.
func (l *launcher) settleMade(ctx context.Context, service worktreesv1connect.WorktreeServiceClient) {
	l.trees.mu.Lock()
	created := slices.Clone(l.trees.created)
	l.trees.created = nil
	l.trees.mu.Unlock()
	for i, tree := range slices.Backward(created) {
		choice := ""
		if i == len(created)-1 {
			choice = ask(ctx, service, tree)
		}
		if settled, err := service.Settle(ctx, &worktreesv1.SettleRequest{Tree: tree, Choice: choice, Pid: int64(os.Getpid())}); err == nil {
			say(settled.GetLines())
		} else {
			fmt.Fprintln(os.Stderr, "✗ Could not clean up worktree "+tree.GetPath()+". "+reason(ctx, err))
		}
	}
}

// ask prompts the user in an attended terminal how to handle a dirty or unpushed worktree, defaulting to keep.
func ask(ctx context.Context, service worktreesv1connect.WorktreeServiceClient, tree *worktreesv1.Tree) string {
	c := cli.Terminal(ctx)
	if !c.Attended() {
		return worktrees.ExitKeep
	}
	state, err := service.State(ctx, &worktreesv1.StateRequest{Tree: tree, Pid: int64(os.Getpid())})
	if err != nil || state.GetState() == "" || state.GetInUse() {
		return worktrees.ExitKeep
	}
	question := "The worktree " + tree.GetPath() + " has changes that are not committed. What should happen to it?"
	if state.GetState() == "unpushed" {
		question = "The worktree " + tree.GetPath() + " has commits that are not pushed. What should happen to it?"
	}
	c.Blank()
	c.Say(question)
	c.Say("  1  Keep the worktree")
	c.Say("  2  Archive and remove it (restore later via /worktree)")
	c.Say("  3  Remove it and throw away its changes")
	answer, _ := c.Answer("Type a number from 1 to 3, or press enter to keep it: ")
	switch answer {
	case "2":
		return worktrees.ExitArchive
	case "3":
		return worktrees.ExitDiscard
	}
	return worktrees.ExitKeep
}
