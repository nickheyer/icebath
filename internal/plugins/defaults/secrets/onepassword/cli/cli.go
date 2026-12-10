// Package cli registers the CLI subcommands for managing the 1Password secret store.
package cli

import (
	"cmp"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	secretscli "github.com/nickheyer/icebath/v2/internal/secrets/cli"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	onepasswordv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1/onepasswordv1connect"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	o := onepassword{service: onepasswordv1connect.NewOnePasswordServiceClient(conn), stores: secretsv1connect.NewSecretServiceClient(conn),
		settings: configv1connect.NewConfigServiceClient(conn)}
	root := &cobra.Command{Use: onepasswordconfig.Name, Aliases: []string{"op", "1password"}, Short: "Load API keys from 1Password",
		Long: "Sets environment variables from op:// references to 1Password items on startup using the op CLI (signed in or with a " +
			"service account token). Use 'icebath secrets on' and 'icebath secrets off' to toggle it.",
		Args: cobra.NoArgs}
	root.AddCommand(o.setup(), o.status(), o.token(), o.set(), o.remove(), o.sync())
	return []*cobra.Command{root}
}

type onepassword struct {
	service onepasswordv1connect.OnePasswordServiceClient
	// stores manages shared secret store operations such as variable binding, previewing, and toggling.
	stores secretsv1connect.SecretServiceClient
	// settings reads raw unexpanded configuration values.
	settings configv1connect.ConfigServiceClient
}

func (o onepassword) setup() *cobra.Command {
	var account, tokenEnv, token, binaryPath string
	command := &cobra.Command{Use: "setup", Short: "Set up 1Password step by step",
		Long: "Checks that op is installed and authenticated (via service account token or local account), saves the configuration, " +
			"and enables 1Password. Nothing is saved if sign-in fails. Bind variables afterward with 'set'.",
		Example: "  icebath secrets onepassword setup --account my.1password.com",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			c.Panel("", c.Paint("Set up 1Password", cli.Bold), "", "icebath reads references such as "+c.Paint("op://vault/item/field", cli.Cyan)+
				" using op,", "the 1Password CLI, installed and signed in on this computer.", "",
				"To install op and sign in, see "+c.Paint(onepasswordconfig.Docs, cli.Cyan)+".")
			c.Step(1, "Find op")
			set, err := o.service.Setup(cmd.Context(), &onepasswordv1.SetupRequest{Account: account, TokenEnv: tokenEnv, Token: token, BinaryPath: binaryPath})
			if err != nil {
				return err
			}
			if set.GetBinaryMissing() {
				if set.GetBinaryPath() != "" {
					c.Failure(set.GetBinaryPath() + " is not an executable program.")
				} else {
					c.Failure("op is not installed or not on PATH.")
				}
				c.Info("Install the 1Password CLI from " + onepasswordconfig.Docs + ".")
				return cli.Exit(1)
			}
			if version := set.GetVersion(); version != "" && version != "version unknown" {
				c.Success("op " + strings.TrimPrefix(version, "op ") + " is installed at " + set.GetBinary() + ".")
			} else {
				c.Success("op is installed at " + set.GetBinary() + ".")
			}
			if account = strings.TrimSpace(account); account != "" {
				c.Info("Account: " + c.Paint(account, cli.Cyan))
			}
			c.Step(2, "Sign in")
			switch {
			case set.GetNotSignedIn() && (strings.TrimSpace(token) != "" || set.GetEnvToken()):
				c.Failure("1Password rejected the service account token; no changes were made.")
				return cli.Exit(1)
			case set.GetNotSignedIn():
				c.Failure("op is not signed in; no changes were made.")
				c.Info("Run " + c.Paint("op signin", cli.Cyan) + " to sign in, or pass a service account token with --token, then run setup again.")
				return cli.Exit(1)
			case set.GetSavedToken():
				c.Success("Saved service account token to " + set.GetEnvPath() + " as " + set.GetTokenEnv() + ", signed in as " + set.GetIdentity() + ".")
			case set.GetEnvToken():
				c.Success("Using service account token in " + set.GetTokenEnv() + ", signed in as " + set.GetIdentity() + ".")
			default:
				c.Success("Using op signed in as " + set.GetIdentity() + ".")
			}
			c.Blank()
			c.Say("✓ 1Password is enabled.", cli.Green)
			c.Say("  Set a variable from an item:    " + c.Paint(`icebath secrets onepassword set OPENAI_API_KEY "op://Private/OpenAI/api key"`, cli.Cyan) +
				"\n  Preview resolved secrets:       " + c.Paint("icebath secrets onepassword sync", cli.Cyan) +
				"\n  Check current status:           " + c.Paint("icebath secrets onepassword status", cli.Cyan))
			return nil
		}}
	command.Flags().StringVar(&account, "account", "", "1Password account shorthand or sign-in address (passed to op --account)")
	command.Flags().StringVar(&tokenEnv, "token-env", "", "Environment variable containing a service account token (defaults to "+onepasswordconfig.DefaultTokenEnv+")")
	command.Flags().StringVar(&token, "token", "", "Service account token to save in the keys file instead of prompting")
	command.Flags().StringVar(&binaryPath, "binary-path", "", "Path to the op binary instead of searching PATH")
	return command
}

func (o onepassword) status() *cobra.Command {
	return &cobra.Command{Use: "status", Short: "Show 1Password settings and secret references",
		Long: "Displays 1Password settings, op installation status, and all variables mapped to op:// references.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			state, err := o.service.State(cmd.Context(), &onepasswordv1.StateRequest{})
			if err != nil {
				return err
			}
			account := state.GetAccount()
			binary := c.Paint("Not found", cli.Yellow)
			if state.GetBinary() != "" {
				binary = state.GetBinary() + ", " + state.GetVersion()
			}
			reuse := strs.Span(time.Duration(state.GetCacheTtl()) * time.Second)
			// Show raw reference strings when configured as references; otherwise show resolved state values.
			written := secretscli.References(cmd.Context(), o.settings, "", onepasswordconfig.Enabled,
				onepasswordconfig.Override, onepasswordconfig.CacheTTL)
			c.Pairs("1Password", [][2]string{
				{"Load", cmp.Or(written[onepasswordconfig.Enabled], c.OnOff(state.GetEnabled()))},
				{"Account", account},
				{"Token", state.GetTokenEnv()},
				{"Token set", c.YesNo(state.GetTokenSet())},
				{"Replace", cmp.Or(written[onepasswordconfig.Override], c.OnOff(state.GetOverride()))},
				{"Cache", cmp.Or(written[onepasswordconfig.CacheTTL], reuse)},
				{"Program", binary},
				{"Variables", strs.Count(len(state.GetReferences()), "variable")},
			})
			if refs := state.GetReferences(); len(refs) > 0 {
				var rows [][]string
				for _, ref := range refs {
					rows = append(rows, []string{c.Paint(ref.GetEnv(), cli.Cyan), ref.GetReference()})
				}
				c.Table([]string{"Variable", "Reference"}, rows)
			}
			if !state.GetEnabled() {
				c.Say("\n  Run " + c.Paint("icebath secrets on onepassword", cli.Cyan) + " to enable 1Password, or " +
					c.Paint("icebath secrets onepassword setup", cli.Cyan) + " to configure it.")
				return nil
			}
			if state.GetBinary() != "" && !state.GetTokenSet() {
				if state.GetSession() != "" {
					c.Blank()
					c.Success("op is signed in as " + state.GetSession() + ".")
				} else {
					c.Blank()
					c.Warning("op is not signed in and " + state.GetTokenEnv() + " is not set; icebath will skip 1Password and warn on startup.")
				}
			}
			if len(state.GetReferences()) == 0 {
				c.Say("\n  " + c.Paint("No 1Password variables configured.", cli.Yellow))
			}
			return nil
		}}
}

func (o onepassword) token() *cobra.Command {
	var token string
	noVerify := false
	command := &cobra.Command{Use: "token", Short: "Replace the service account token",
		Long: "Prompts for a new service account token, verifies it with 1Password, and saves it to the keys file. Pass --no-verify to save " +
			"without verifying.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			ctx := cmd.Context()
			state, err := o.service.State(ctx, &onepasswordv1.StateRequest{})
			if err != nil {
				return err
			}
			token = strings.TrimSpace(token)
			if token == "" {
				if !c.Interactive() {
					return c.Fail("✗ No interactive terminal available. Pass the token with --token.")
				}
				c.Say("Create a service account token at https://my.1password.com under Developer › Service accounts.\n")
				typed, ok := c.Secret(fmt.Sprintf("Paste the new token to save as %s: ", state.GetTokenEnv()))
				if !ok {
					return cli.Exit(1)
				}
				token = strings.TrimSpace(typed)
			}
			if token == "" {
				return c.Fail("✗ No token provided; no changes were made.")
			}
			if !noVerify {
				c.Say("Verifying token with op...")
			}
			rotated, err := o.service.Token(ctx, &onepasswordv1.TokenRequest{Token: token, Verify: !noVerify})
			if err != nil {
				return err
			}
			switch {
			case rotated.GetBinaryMissing():
				return c.Fail("✗ op is not installed, so the token cannot be verified. Install it from " + onepasswordconfig.Docs +
					", or re-run with --no-verify to save it unchecked.")
			case rotated.GetRejected():
				return c.Fail("✗ 1Password rejected the token; no changes were made.")
			}
			if !noVerify {
				c.Success("1Password verified the token (signed in as " + rotated.GetIdentity() + ").")
			}
			c.Success("Saved token to " + rotated.GetEnvPath() + " as " + rotated.GetTokenEnv() + ".")
			if rotated.GetDisabled() {
				c.Warning("1Password is disabled. Run 'icebath secrets on onepassword' to enable it.")
			}
			return nil
		}}
	command.Flags().StringVar(&token, "token", "", "New service account token instead of prompting")
	command.Flags().BoolVar(&noVerify, "no-verify", false, "Save the token without verifying it with 1Password")
	return command
}

func (o onepassword) set() *cobra.Command {
	return &cobra.Command{Use: "set <env_var> <reference>", Short: "Set a variable from an op:// reference",
		Long:    "Sets the environment variable from a 1Password item on startup after validating the op:// reference.",
		Example: "  icebath secrets onepassword set OPENAI_API_KEY op://Private/OpenAI/credential",
		Args:    cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			bound, err := o.stores.Bind(cmd.Context(), &secretsv1.BindRequest{Name: onepasswordconfig.Name, Variable: args[0], Reference: args[1]})
			if err != nil {
				return c.Fail("✗ " + strs.Sentence(rpcerr.Reason(cmd.Context(), err)))
			}
			c.Say(c.Tick() + " " + bound.GetNote())
			return nil
		}}
}

func (o onepassword) remove() *cobra.Command {
	return &cobra.Command{Use: "remove <env_var>", Short: "Stop loading a variable from 1Password",
		Long: "Removes the op:// reference for the environment variable so icebath stops setting it from 1Password.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			removed, err := o.stores.Unbind(cmd.Context(), &secretsv1.UnbindRequest{Name: onepasswordconfig.Name, Variable: args[0]})
			if err != nil {
				return c.Fail("✗ " + strs.Sentence(rpcerr.Reason(cmd.Context(), err)))
			}
			c.Say(c.Tick() + " " + removed.GetNote())
			return nil
		}}
}

// action formats a human-readable sync outcome for a single variable.
func action(c *cli.Console, kind string) string {
	switch kind {
	case "exported":
		return c.Paint("Set", cli.Green)
	case "overrode":
		return c.Paint("Overrode existing value", cli.Green)
	case "unresolved":
		return c.Paint("Failed to read (see warnings)", cli.Red)
	case "skip_token":
		return c.Paint("Skipped (token variable)", cli.Dim)
	case "skip_protected":
		return c.Paint("Skipped (managed by icebath)", cli.Dim)
	case "skip_invalid":
		return c.Paint("Skipped (invalid variable name)", cli.Dim)
	case "skip_set":
		return c.Paint("Skipped (already set)", cli.Dim)
	case "override":
		return c.Paint("Would override existing value", cli.Green)
	}
	return c.Paint("Would set", cli.Green)
}

func (o onepassword) sync() *cobra.Command {
	apply := false
	command := &cobra.Command{Use: "sync", Short: "Preview resolved references and pending changes",
		Long: "Reads all op:// references and shows what each would do. Nothing changes unless --apply is passed to update the running profile.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			synced, err := o.stores.Preview(cmd.Context(), &secretsv1.PreviewRequest{Name: onepasswordconfig.Name, Apply: apply})
			if err != nil {
				return c.Fail("✗ " + strs.Sentence(rpcerr.Reason(cmd.Context(), err)))
			}
			if len(synced.GetOutcomes()) == 0 && len(synced.GetWarnings()) == 0 {
				c.Say("No 1Password variables configured.", cli.Yellow)
				return nil
			}
			var rows [][]string
			set := 0
			for _, row := range synced.GetOutcomes() {
				rows = append(rows, []string{c.Paint(row.GetName(), cli.Cyan), action(c, row.GetAction())})
				if row.GetAction() == "exported" || row.GetAction() == "overrode" {
					set++
				}
			}
			c.Table([]string{"Variable", "Action"}, rows)
			for _, warning := range synced.GetWarnings() {
				c.Warning(strs.Sentence(warning))
			}
			if apply {
				c.Blank()
				c.Success("Applied " + strs.Count(set, "secret") + " to this profile's running icebath instance.")
				return nil
			}
			c.Say("\n  Preview only; icebath resolves these references automatically on startup. Pass " + c.Paint("--apply", cli.Cyan) +
				" to apply them now.")
			return nil
		}}
	command.Flags().BoolVar(&apply, "apply", false, "Apply resolved values to this profile's running icebath instance")
	return command
}
