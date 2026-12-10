// Package cli implements the secrets CLI commands for status, toggling stores, and priority order.
package cli

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const about = "Secret stores load your API keys each time icebath starts, so you do not have to keep them in the keys file. icebath works " +
	"with Bitwarden Secrets Manager, 1Password and your own helper command. In the app, /secrets shows them."

// Commands aggregates CLI subcommands registered by secret stores.
type Commands struct {
	cli.Registry
}

func New() *Commands {
	return &Commands{}
}

func Register(host *cli.CLI, commands *Commands) {
	host.Register(commands)
}

func (c *Commands) Commands(conn *connect.Client) []*cobra.Command {
	service := secretsv1connect.NewSecretServiceClient(conn)
	root := &cobra.Command{Use: "secrets", GroupID: cli.GroupSecrets, Short: "Load API keys from Bitwarden, 1Password or a command", Long: about, Args: cobra.NoArgs}
	root.AddCommand(c.Registry.Commands(conn)...)
	root.AddCommand(status(service), turn(service, true), turn(service, false), order(service))
	return []*cobra.Command{root}
}

// References returns unexpanded ${NAME} strings for settings written as variable references.
func References(ctx context.Context, settings configv1connect.ConfigServiceClient, profile string, keys ...string) map[string]string {
	out := map[string]string{}
	for _, key := range keys {
		got, err := settings.Get(ctx, &configv1.GetRequest{Key: key, Profile: profile})
		if err != nil {
			continue
		}
		if shown := got.GetSetting().GetShown(); config.Referencing(shown) {
			out[key] = shown
		}
	}
	return out
}

// standing formats a store's current status summary.
func standing(source *secretsv1.Source) string {
	switch {
	case !source.GetEnabled():
		return "Off"
	case source.GetNeeds() != "":
		return source.GetNeeds()
	}
	return "On · " + strs.Count(int(source.GetFills()), "variable")
}

// status returns the command that prints each store's state and last fetch results.
func status(service secretsv1connect.SecretServiceClient) *cobra.Command {
	reload := false
	command := &cobra.Command{Use: "status", Short: "Show each secret store and what it loaded",
		Long: "Lists every secret store in lookup order, showing its status and the variables it set. Skipped variables include " +
			"the reason. Pass --reload to re-fetch all stores first.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			var response *secretsv1.SourcesResponse
			var err error
			if reload {
				response, err = service.Reload(cmd.Context(), &secretsv1.ReloadRequest{})
			} else {
				response, err = service.Sources(cmd.Context(), &secretsv1.SourcesRequest{})
			}
			if err != nil {
				return err
			}
			for _, source := range response.GetSources() {
				loads := "Every variable in the store"
				if source.GetShape() == secrets.Mapped {
					loads = "Each variable you set from it"
				}
				rows := [][2]string{{"State", standing(source)}, {"Loads", loads}, {"Command", "icebath secrets " + source.GetName()}}
				if lacks := source.GetLacks(); lacks != "" {
					rows = append(rows, [2]string{"Missing", c.Paint(strs.Sentence(lacks), cli.Yellow)})
				}
				if n := len(source.GetApplied()); n > 0 {
					rows = append(rows, [2]string{"Set", strs.Count(n, "variable") + ": " + strings.Join(source.GetApplied(), ", ")})
				}
				for _, kept := range []struct {
					label string
					names []string
				}{{"Left as you set them", source.GetExisting()}, {"Set by a store before it", source.GetClaimed()},
					{"Contain a store token", source.GetProtected()}, {"Not variable names", source.GetInvalid()}} {
					if len(kept.names) > 0 {
						rows = append(rows, [2]string{kept.label, strings.Join(kept.names, ", ")})
					}
				}
				if source.GetError() != "" {
					rows = append(rows, [2]string{"Last fetch failed", c.Paint(strs.Sentence(source.GetError()), cli.Red)})
					if source.GetRemedy() != "" {
						rows = append(rows, [2]string{"Fix", strs.Sentence(source.GetRemedy())})
					}
				}
				for _, warning := range source.GetWarnings() {
					rows = append(rows, [2]string{"Warning", c.Paint(strs.Sentence(warning), cli.Yellow)})
				}
				c.Pairs(source.GetLabel(), rows)
			}
			for _, conflict := range response.GetConflicts() {
				c.Say("⚠ "+conflict, cli.Yellow)
			}
			if len(response.GetSources()) == 0 {
				c.Say("No secret stores are installed in this build of icebath.", cli.Dim)
			}
			return nil
		}}
	command.Flags().BoolVar(&reload, "reload", false, "Load every store again first")
	return command
}

// turn returns a command that enables or disables a secret store.
func turn(service secretsv1connect.SecretServiceClient, on bool) *cobra.Command {
	use, short, long := "on <store>", "Turn a secret store on", "Turns a secret store on so it populates its variables immediately and on startup."
	if !on {
		use, short, long = "off <store>", "Turn a secret store off", "Turns a secret store off while preserving its settings and token."
	}
	return &cobra.Command{Use: use, Short: short, Long: long, Example: "  icebath secrets " + strings.Fields(use)[0] + " onepassword", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			done, err := service.Switch(cmd.Context(), &secretsv1.SwitchRequest{Name: args[0], On: on})
			if err != nil {
				return c.Fail("✗ " + strs.Sentence(rpcerr.Reason(cmd.Context(), err)))
			}
			c.Say(c.Tick() + " " + done.GetNote())
			return nil
		}}
}

// order returns a command that displays or updates secret store priority order.
func order(service secretsv1connect.SecretServiceClient) *cobra.Command {
	return &cobra.Command{Use: "order [store...]", Short: "Show or change secret store priority",
		Long: "Shows the secret store lookup order when called with no arguments. The first store to provide a variable wins. " +
			"Pass store names to place them first in that order.",
		Example: "  icebath secrets order bitwarden onepassword",
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if len(args) > 0 {
				done, err := service.Reorder(cmd.Context(), &secretsv1.ReorderRequest{Names: args})
				if err != nil {
					return c.Fail("✗ " + strs.Sentence(rpcerr.Reason(cmd.Context(), err)))
				}
				c.Say(c.Tick() + " " + done.GetNote())
				return nil
			}
			response, err := service.Sources(cmd.Context(), &secretsv1.SourcesRequest{})
			if err != nil {
				return err
			}
			var rows [][]string
			for i, source := range response.GetSources() {
				rows = append(rows, []string{strs.Number(float64(i + 1)), source.GetLabel(), source.GetName(), standing(source)})
			}
			c.Table([]string{"Place", "Store", "Name", "State"}, rows)
			return nil
		}}
}
