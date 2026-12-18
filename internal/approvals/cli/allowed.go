package cli

import (
	"errors"
	"fmt"
	"strings"
	"sync"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/config"
	approvalsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1/approvalsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Display headings for allowlist entry kinds in listing order.
var headings = sync.OnceValue(func() map[string]string {
	return map[string]string{"kind": "Action kinds", "pattern": "Patterns", "command": "Exact commands"}
})

func list(service approvalsv1connect.ApprovalsServiceClient) *cobra.Command {
	return &cobra.Command{Use: "list", Short: "List commands allowed without approval", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		out := cmd.OutOrStdout()
		response, err := service.List(cmd.Context(), &approvalsv1.ListRequest{})
		if err != nil {
			return err
		}
		if winning := response.GetWinning(); winning != "" {
			fmt.Fprintf(out, "⚠ %s\n\n", winning)
		}
		if len(response.GetEntries()) == 0 {
			fmt.Fprintln(out, "No commands are allowed without approval yet. Add a command or pattern with `icebath approvals allow`.")
			return nil
		}
		kind := ""
		titled := headings()
		for _, entry := range response.GetEntries() {
			if entry.GetKind() != kind {
				if kind != "" {
					fmt.Fprintln(out)
				}
				kind = entry.GetKind()
				fmt.Fprintln(out, titled[kind])
			}
			fmt.Fprintf(out, "  %s  %s\n", entry.GetTitle(), entry.GetThrough())
			// Entries referencing variables display any unset variables.
			if about := entry.GetAbout(); about != "" && config.Referencing(entry.GetValue()) {
				fmt.Fprintf(out, "    %s\n", about)
			}
		}
		return nil
	}}
}

func allow(service approvalsv1connect.ApprovalsServiceClient) *cobra.Command {
	return &cobra.Command{Use: "allow <command or pattern>", Short: "Allow a command or pattern without approval",
		Long:    "Allow a command or pattern to run without approval prompts (for example, \"npm run *\" where * matches any text).",
		Example: "  icebath approvals allow \"git status\"\n  icebath approvals allow \"npm run *\"",
		Args:    cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			entry := strings.Join(args, " ")
			response, err := service.Allow(cmd.Context(), &approvalsv1.AllowRequest{Patterns: []string{entry}})
			if err != nil {
				return err
			}
			if len(response.GetAdded()) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%s is already allowed.\n", entry)
				return nil
			}
			runs := "run"
			if response.GetSize() == 1 {
				runs = "runs"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s now runs without asking. %s %s without asking now.\n", entry,
				strs.Count(int(response.GetSize()), "command or pattern"), runs)
			return nil
		}}
}

func remove(service approvalsv1connect.ApprovalsServiceClient) *cobra.Command {
	return &cobra.Command{Use: "remove <command or pattern>", Short: "Require approval for a command or pattern again",
		Example: "  icebath approvals remove \"npm run *\"", Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			entry := strings.Join(args, " ")
			// Match either the literal entry or its resolved value when removing variable references.
			request := &approvalsv1.DisallowRequest{Patterns: []string{entry}}
			_, err := service.Disallow(cmd.Context(), request)
			if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() == connect.CodeFailedPrecondition {
				fmt.Fprintf(cmd.OutOrStdout(), "✗ %s Run `icebath approvals list` to inspect entries.\n", failure.Message())
				return exit(1)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ The agent asks again before %s.\n", entry)
			return nil
		}}
}

func mode(service approvalsv1connect.ApprovalsServiceClient) *cobra.Command {
	return &cobra.Command{Use: "mode <manual|smart|off>", Short: "Set the approval policy",
		Long: "Set when the agent requests approval before risky commands across all profile sessions (manual always asks, smart lets a " +
			"helper model approve clearly safe commands, and off never asks).",
		Args: cobra.ExactArgs(1), ValidArgs: []string{"manual", "smart", "off"}, RunE: func(cmd *cobra.Command, args []string) error {
			response, err := service.Mode(cmd.Context(), &approvalsv1.ModeRequest{Mode: args[0]})
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "✓ %s\n", response.GetNote())
			return nil
		}}
}
