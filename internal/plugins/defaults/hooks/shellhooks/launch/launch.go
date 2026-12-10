// Package launch handles shell hook approval during startup.
package launch

import (
	"context"
	"fmt"
	"os"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	hooksv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/hooks/v1/hooksv1connect"
)

type flags struct{}

func Register(registry *launch.Registry) {
	registry.Register(flags{})
}

func (flags) Flags() []launch.Flag {
	return []launch.Flag{{Names: []string{"--accept-hooks"}, Help: "Approve new shell hooks automatically for non-interactive runs"}}
}

// Around prompts for hook approvals before launching unless running in safe mode or ignoring user config.
func (flags) Around(ctx context.Context, conn *connect.Client, given launch.Given, run launch.Run) error {
	bare := given.Has("--safe-mode") || given.Has("--ignore-user-config") || config.Yes(os.Getenv("ICEBATH_SAFE_MODE")) ||
		config.Yes(os.Getenv("ICEBATH_IGNORE_USER_CONFIG"))
	if !bare {
		if err := consent(ctx, hooksv1connect.NewHooksServiceClient(conn), given.Has("--accept-hooks")); err != nil {
			log.Debug().Err(err).Msg("Failed to collect shell hook approvals at startup")
		}
	}
	return run(ctx)
}

// consent applies auto-approval or prompts interactively for unapproved shell hooks and hook folders.
func consent(ctx context.Context, service hooksv1connect.HooksServiceClient, accept bool) error {
	listing, err := service.List(ctx, &hooksv1.ListRequest{})
	if err != nil {
		return err
	}
	if accept || listing.GetAcceptAll() {
		if len(listing.GetHooks()) == 0 && len(listing.GetFolders()) == 0 {
			return nil
		}
		_, err := service.Accept(ctx, &hooksv1.AcceptRequest{})
		return err
	}
	console := cli.Terminal(ctx)
	for _, hook := range listing.GetHooks() {
		if hook.GetAllowed() || !console.Interactive() {
			continue
		}
		fmt.Fprintf(console.Out(), "\n⚠ A shell hook is configured to run whenever its event fires.\n\n    Event:   %s\n    Command: %s\n\n"+
			"  The command runs with your user account privileges. Approve only commands you trust.\n", hook.GetEvent(), hook.GetCommand())
		line, ok := console.Input(fmt.Sprintf("Approve %s to run on %s? [y/N]: ", hook.GetCommand(), hook.GetEvent()))
		if !ok {
			fmt.Fprintln(console.Out())
			continue
		}
		if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
			continue
		}
		if _, err := service.Allow(ctx, &hooksv1.AllowRequest{Event: hook.GetEvent(), Command: hook.GetCommand()}); err != nil {
			return err
		}
	}
	for _, folder := range listing.GetFolders() {
		if folder.GetProblem() != "" || folder.GetAllowed() || folder.GetOff() || !console.Interactive() {
			continue
		}
		said := "is configured to run when its events fire"
		if folder.GetChanged() {
			said = "changed after approval and is configured to run when its events fire"
		}
		fmt.Fprintf(console.Out(), "\n⚠ Hook folder %s.\n\n    Folder:  %s\n    Events:  %s\n    Command: %s\n\n"+
			"  The command runs with your user account privileges. Approve only commands you trust.\n", said, folder.GetPath(),
			strings.Join(folder.GetEvents(), ", "), folder.GetCommand())
		line, ok := console.Input(fmt.Sprintf("Approve hook folder %s to run? [y/N]: ", folder.GetName()))
		if !ok {
			fmt.Fprintln(console.Out())
			continue
		}
		if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
			continue
		}
		if _, err := service.AllowFolder(ctx, &hooksv1.FolderRequest{Name: folder.GetName()}); err != nil {
			return err
		}
	}
	return nil
}
