// Package cli implements the Bitwarden Secrets Manager subcommands (setup, status, token, sync).
package cli

import (
	"cmp"
	"fmt"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	packagescli "github.com/nickheyer/icebath/v2/internal/packages/cli"
	bitwardenconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardenpackages "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/bitwarden/packages"
	secretscli "github.com/nickheyer/icebath/v2/internal/secrets/cli"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/packages/v1/packagesv1connect"
	bitwardenv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1/bitwardenv1connect"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	oddToken = "The token does not start with “0.”, so it may not be a Bitwarden Secrets Manager access token."
	usCloud  = "https://vault.bitwarden.com"
)

// Region prompt entries: display label, displayed URL, and stored config value (empty for US default).
var regions = [][3]string{
	{"US cloud (default)", usCloud, ""},
	{"EU cloud", "https://vault.bitwarden.eu", "https://vault.bitwarden.eu"},
}

// hints returns the troubleshooting hint printed below a failed project list response for a failure cause, or an empty string for none.
func hints(cause string) string {
	switch cause {
	case "region":
		return "  This usually means the token is for another Bitwarden region. Run icebath secrets bitwarden setup and pick your region."
	case "token":
		return "  This usually means the access token is wrong or was revoked. Check it in the Bitwarden web app."
	}
	return ""
}

// installed prints the installed bws binary path and optional version.
func installed(c *cli.Console, binary, version string) {
	if version == "" || version == "version unknown" {
		c.Success("bws is installed at " + binary + ".")
		return
	}
	c.Success(version + " is installed at " + binary + ".")
}

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	b := bitwarden{service: bitwardenv1connect.NewBitwardenServiceClient(conn), stores: secretsv1connect.NewSecretServiceClient(conn),
		packages: packagesv1connect.NewPackageServiceClient(conn), settings: configv1connect.NewConfigServiceClient(conn)}
	root := &cobra.Command{Use: bitwardenconfig.Name, Aliases: []string{"bw"}, Short: "Load API keys from Bitwarden Secrets Manager",
		Long: "Loads secrets from a Bitwarden Secrets Manager project as environment variables on startup using bws and a machine account " +
			"access token. Use icebath secrets on and off to enable or disable it.",
		Args: cobra.NoArgs}
	root.AddCommand(b.setup(), b.status(), b.token(), b.sync())
	return []*cobra.Command{root}
}

type bitwarden struct {
	service bitwardenv1connect.BitwardenServiceClient
	// Shared secret service for syncing and toggling stores.
	stores secretsv1connect.SecretServiceClient
	// Package service used to download bws when missing.
	packages packagesv1connect.PackageServiceClient
	// Config service used to inspect unexpanded ${VAR} references.
	settings configv1connect.ConfigServiceClient
}

func (b bitwarden) setup() *cobra.Command {
	var project, token, server string
	command := &cobra.Command{Use: "setup", Short: "Set up Bitwarden step by step",
		Long: "Installs bws, saves your access token in the keys file, asks for your region, and lets you pick a project, then loads " +
			"project secrets once to verify the setup. Create an access token in the Bitwarden web app under Secrets Manager › Machine " +
			"accounts › Access tokens.\n\n" +
			"--server-url skips the region prompt: https://vault.bitwarden.com is the US cloud (default), " +
			"https://vault.bitwarden.eu is the EU cloud, or pass a self-hosted server URL.",
		Example: "  icebath secrets bitwarden setup\n  icebath secrets bitwarden setup --server-url https://vault.bitwarden.eu",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			ctx := cmd.Context()
			c.Panel("", c.Paint("Set up Bitwarden Secrets Manager", cli.Bold), "", "To create an access token, open the Bitwarden web app and go to",
				"Secrets Manager › Machine accounts › your account › Access tokens,", "then select Create access token.", "",
				"Copy the token now. It starts with “"+c.Paint("0.", cli.Cyan)+"”, and Bitwarden shows it only once.")
			c.Step(1, "Install bws")
			state, err := b.service.State(ctx, &bitwardenv1.StateRequest{})
			if err != nil {
				return err
			}
			binary, version := state.GetBinary(), state.GetVersion()
			if binary == "" {
				c.Info("bws is not installed; downloading it now...")
				if err := packagescli.Install(c, b.packages, "", bitwardenpackages.Bws); err != nil {
					c.Failure(strs.Sentence(rpcerr.Reason(ctx, err)))
					c.Info("To install bws yourself, download it from https://github.com/bitwarden/sdk-sm/releases.")
					return cli.Exit(1)
				}
				if state, err = b.service.State(ctx, &bitwardenv1.StateRequest{}); err != nil {
					return err
				}
				binary, version = state.GetBinary(), state.GetVersion()
			}
			installed(c, binary, version)
			if !c.Interactive() {
				var missing []string
				for _, given := range [][2]string{{"--access-token", token}, {"--server-url", cmp.Or(strings.TrimSpace(server), os.Getenv(bitwardenconfig.ServerURLEnv))},
					{"--project-id", project}} {
					if strings.TrimSpace(given[1]) == "" {
						missing = append(missing, given[0])
					}
				}
				if len(missing) > 0 {
					c.Failure("Non-interactive setup requires all flags. Add " + strings.Join(missing, ", ") + ".")
					c.Say("\n  For example:\n    icebath secrets bitwarden setup \\\n      --access-token '0.xxx' \\\n" +
						"      --server-url 'https://vault.bitwarden.com' \\\n      --project-id 'xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx'")
					return cli.Exit(1)
				}
			}
			c.Step(2, "Add your access token")
			token = strings.TrimSpace(token)
			if token == "" {
				typed, ok := c.Secret(fmt.Sprintf("  Paste your access token (stored as %s): ", state.GetTokenEnv()))
				if !ok {
					return cli.Exit(1)
				}
				token = strings.TrimSpace(typed)
			}
			if token == "" {
				return c.Fail("  ✗ No token entered; setup canceled.")
			}
			if !strings.HasPrefix(token, "0.") {
				c.Warning(oddToken + " Continuing anyway.")
			}
			saved, err := b.service.SaveToken(ctx, &bitwardenv1.SaveTokenRequest{Token: token})
			if err != nil {
				return err
			}
			c.Success("Saved token in " + saved.GetEnvPath() + " as " + saved.GetTokenEnv() + ".")
			c.Step(3, "Pick your Bitwarden region")
			url, chosen := b.region(c, strings.TrimSpace(server), state.GetServerUrl())
			if !chosen {
				return cli.Exit(1)
			}
			if url != "" {
				c.Success("Using Bitwarden server at " + url + ".")
			} else {
				c.Success("Using US cloud (" + usCloud + ", default).")
			}
			project = strings.TrimSpace(project)
			test := 4
			if project == "" {
				test = 5
				c.Step(4, "Pick a project")
				if project, err = b.project(c, cmd, token, url); err != nil || project == "" {
					return cli.Exit(1)
				}
			}
			c.Step(test, "Load the secrets once")
			preview, err := b.service.Setup(ctx, &bitwardenv1.SetupRequest{Token: token, ServerUrl: url, ProjectId: project})
			if err != nil {
				return c.Fail("  ✗ Failed to load secrets. " + strs.Sentence(rpcerr.Reason(ctx, err)))
			}
			if len(preview.GetRows()) == 0 {
				c.Warning("Bitwarden responded, but the project contains no secrets.")
			} else {
				var rows [][]string
				for _, row := range preview.GetRows() {
					rows = append(rows, []string{c.Paint(row.GetName(), cli.Cyan), status(c, row.GetAction())})
				}
				c.Table([]string{"Variable", "Action"}, rows)
			}
			for _, warning := range preview.GetWarnings() {
				c.Warning(strs.Sentence(warning))
			}
			c.Blank()
			c.Say(c.Paint("✓ Bitwarden Secrets Manager is enabled.", cli.Green) + " Secrets loaded now and will load on every startup.")
			c.Say("  Check status:   " + c.Paint("icebath secrets bitwarden status", cli.Cyan) + "\n  Sync now:       " +
				c.Paint("icebath secrets bitwarden sync", cli.Cyan) + "\n  Disable:        " + c.Paint("icebath secrets off bitwarden", cli.Cyan))
			return nil
		}}
	command.Flags().StringVar(&project, "project-id", "", "Project ID to use instead of prompting")
	command.Flags().StringVar(&token, "access-token", "", "Access token to store in the keys file instead of prompting")
	command.Flags().StringVar(&server, "server-url", "", "Bitwarden server URL instead of prompting for a region")
	return command
}

// status formats the action taken for one secret during setup preview.
func status(c *cli.Console, action string) string {
	switch action {
	case "skip_token":
		return c.Paint("Skipped (stores the access token)", cli.Dim)
	case "override":
		return c.Paint("Replaced existing value with Bitwarden secret", cli.Yellow)
	case "skip_protected":
		return c.Paint("Skipped (reserved by icebath)", cli.Dim)
	case "skip_invalid":
		return c.Paint("Skipped (invalid environment variable name)", cli.Dim)
	case "skip_set":
		return c.Paint("Skipped (already set)", cli.Dim)
	}
	return c.Paint("Set from Bitwarden", cli.Green)
}

// region resolves the server URL from the flag, BWS_SERVER_URL, existing config, or an interactive prompt.
func (b bitwarden) region(c *cli.Console, given, existing string) (string, bool) {
	if given != "" {
		return given, true
	}
	if env := strings.TrimSpace(os.Getenv(bitwardenconfig.ServerURLEnv)); env != "" {
		c.Info("Using " + env + " from " + c.Paint(bitwardenconfig.ServerURLEnv, cli.Cyan) + ".")
		return env, true
	}
	if existing != "" {
		c.Info("Current server URL: " + c.Paint(existing, cli.Cyan) + ". Press Enter to keep it, or select another below.")
	}
	var rows [][]string
	for i, region := range regions {
		rows = append(rows, []string{c.Paint(strs.Number(float64(i+1)), cli.Cyan), region[0], region[1]})
	}
	custom := len(regions) + 1
	rows = append(rows, []string{c.Paint(strs.Number(float64(custom)), cli.Cyan), "Self-hosted", "Enter a custom URL"})
	c.Table([]string{"Number", "Region", "Address"}, rows)
	prompt := "  Pick a region from 1 to " + strs.Number(float64(custom))
	if existing != "" {
		prompt += ", or press Enter to keep the current URL"
	}
	chosen, ok := c.Index(prompt+": ", custom, existing != "", "  Enter a number.")
	switch {
	case !ok:
		return "", false
	case chosen == 0:
		return existing, true
	case chosen <= len(regions):
		return regions[chosen-1][2], true
	}
	url, ok := c.Input("  Bitwarden server URL (e.g. https://vault.example.com): ")
	url = strings.TrimSpace(url)
	if !ok || url == "" {
		c.Failure("No server URL entered; setup canceled.")
		return "", false
	}
	if !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		c.Warning("Server URL does not start with http:// or https://, so bws may reject it.")
	}
	return url, true
}

// refused prints a project listing failure and its associated troubleshooting hint.
func refused(c *cli.Console, failure *bitwardenv1.Failure) {
	c.Failure(strs.Sentence(failure.GetText()))
	if hint := hints(failure.GetCause()); hint != "" {
		c.Say(hint, cli.Yellow)
	}
}

// project prompts the user to select an accessible Bitwarden project ID.
func (b bitwarden) project(c *cli.Console, cmd *cobra.Command, token, server string) (string, error) {
	listed, err := b.service.Projects(cmd.Context(), &bitwardenv1.ProjectsRequest{Token: token, ServerUrl: server})
	if err != nil {
		c.Failure(strs.Sentence(rpcerr.Reason(cmd.Context(), err)))
		return "", nil
	}
	if listed.GetFailure() != nil {
		refused(c, listed.GetFailure())
		return "", nil
	}
	projects := listed.GetProjects()
	if len(projects) == 0 {
		c.Warning("This machine account has access to no projects.")
		c.Info("In the Bitwarden web app, open the machine account's Projects tab and grant access to a project.")
		return "", nil
	}
	var rows [][]string
	for i, p := range projects {
		rows = append(rows, []string{c.Paint(strs.Number(float64(i+1)), cli.Cyan), p.GetName(), c.Paint(p.GetId(), cli.Dim)})
	}
	c.Table([]string{"Number", "Project", "ID"}, rows)
	chosen, ok := c.Index("  Pick a project from 1 to "+strs.Number(float64(len(projects)))+": ", len(projects), false, "")
	if !ok {
		return "", nil
	}
	return projects[chosen-1].GetId(), nil
}

func (b bitwarden) status() *cobra.Command {
	return &cobra.Command{Use: "status", Short: "Show the Bitwarden settings and check the token",
		Long: "Shows the Bitwarden settings, whether bws is installed and whether the access token works.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			state, err := b.service.State(cmd.Context(), &bitwardenv1.StateRequest{})
			if err != nil {
				return err
			}
			check, err := b.service.Validate(cmd.Context(), &bitwardenv1.ValidateRequest{})
			if err != nil {
				return err
			}
			validation := c.Paint("Not checked. "+check.GetSkipped(), cli.Dim)
			if check.GetSkipped() == "" {
				validation = c.Paint("Works", cli.Green)
				if !check.GetPassed() {
					validation = c.Paint("Refused", cli.Red)
				}
			}
			project, server := state.GetProjectId(), state.GetServerUrl()
			binary := c.Paint("Not installed", cli.Yellow)
			if state.GetBinary() != "" {
				binary = state.GetBinary() + ", " + state.GetVersion()
			}
			reuse := strs.Span(time.Duration(state.GetCacheTtl()) * time.Second)
			// Show raw ${VAR} references when configured as references, otherwise display resolved state values.
			written := secretscli.References(cmd.Context(), b.settings, "", bitwardenconfig.Enabled,
				bitwardenconfig.Override, bitwardenconfig.CacheTTL, bitwardenconfig.AutoInstall)
			c.Pairs("Bitwarden Secrets Manager", [][2]string{
				{"Load", cmp.Or(written[bitwardenconfig.Enabled], c.OnOff(state.GetEnabled()))},
				{"Token", state.GetTokenEnv()},
				{"Token set", c.YesNo(state.GetTokenSet())},
				{"Token check", validation},
				{"Project", project},
				{"Server", server},
				{"Replace", cmp.Or(written[bitwardenconfig.Override], c.OnOff(state.GetOverride()))},
				{"Cache", cmp.Or(written[bitwardenconfig.CacheTTL], reuse)},
				{"Autoinstall", cmp.Or(written[bitwardenconfig.AutoInstall], c.OnOff(state.GetAutoInstall()))},
				{"Program", binary},
			})
			if check.GetOddToken() {
				c.Warning(oddToken)
			}
			if check.GetFailure() != nil {
				refused(c, check.GetFailure())
			}
			if !state.GetEnabled() {
				c.Say("\n  Run " + c.Paint("icebath secrets on bitwarden", cli.Cyan) + " to enable Bitwarden, or " +
					c.Paint("icebath secrets bitwarden setup", cli.Cyan) + " to configure it.")
				return nil
			}
			if !state.GetTokenSet() {
				c.Blank()
				c.Warning("Bitwarden is enabled, but " + state.GetTokenEnv() + " is unset, so icebath skips Bitwarden and warns on startup.")
			}
			if state.GetProjectId() == "" {
				c.Blank()
				c.Warning("Bitwarden is enabled, but no project is selected, so no secrets will be loaded.")
			}
			return nil
		}}
}

func (b bitwarden) token() *cobra.Command {
	var token string
	noVerify := false
	command := &cobra.Command{Use: "token", Short: "Replace the access token",
		Long: "Prompts for a new access token, verifies it with Bitwarden, and saves it in the keys file. Pass --no-verify to skip " +
			"verification.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			ctx := cmd.Context()
			state, err := b.service.State(ctx, &bitwardenv1.StateRequest{})
			if err != nil {
				return err
			}
			token = strings.TrimSpace(token)
			if token == "" {
				if !c.Interactive() {
					return c.Fail("✗ No interactive terminal is available; pass --access-token.")
				}
				c.Say("Create a new token in the Bitwarden web app under Secrets Manager › Machine accounts › your account › Access tokens.\n")
				typed, ok := c.Secret(fmt.Sprintf("Paste the new access token (stored as %s): ", state.GetTokenEnv()))
				if !ok {
					return cli.Exit(1)
				}
				token = strings.TrimSpace(typed)
			}
			if token == "" {
				return c.Fail("✗ No token entered; nothing changed.")
			}
			if !strings.HasPrefix(token, "0.") {
				c.Warning(oddToken)
			}
			if !noVerify {
				c.Say("Verifying token with Bitwarden...")
			}
			rotated, err := b.service.Token(ctx, &bitwardenv1.TokenRequest{Token: token, Verify: !noVerify})
			if err != nil {
				return err
			}
			switch {
			case rotated.GetBinaryMissing():
				return c.Fail("✗ bws is not installed, so the token cannot be verified. Re-run with --no-verify to save it without verification.")
			case rotated.GetFailure() != nil:
				refused(c, rotated.GetFailure())
				return c.Fail("✗ Bitwarden rejected the new token; nothing changed.")
			}
			if !noVerify {
				c.Success("Bitwarden accepted the token (" + strs.Count(int(rotated.GetProjects()), "accessible project") + ").")
				if hidden := rotated.GetHiddenProject(); hidden != "" {
					c.Warning("The machine account cannot access project " + hidden + ". Grant access in the Bitwarden web app, or run icebath " +
						"secrets bitwarden setup to select another project.")
				}
			}
			c.Success("Saved token in " + rotated.GetEnvPath() + " as " + rotated.GetTokenEnv() + ".")
			if rotated.GetDisabled() {
				c.Warning("Bitwarden is disabled. Run icebath secrets on bitwarden to enable it.")
			}
			return nil
		}}
	command.Flags().StringVar(&token, "access-token", "", "New access token instead of prompting")
	command.Flags().BoolVar(&noVerify, "no-verify", false, "Save the token without verifying it with Bitwarden")
	return command
}

func (b bitwarden) sync() *cobra.Command {
	apply := false
	command := &cobra.Command{Use: "sync", Short: "Load the secrets now and show what would change",
		Long: "Loads project secrets and shows what would change. Nothing is applied unless --apply is passed to update the running " +
			"icebath instance for this profile.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			preview, err := b.stores.Preview(cmd.Context(), &secretsv1.PreviewRequest{Name: bitwardenconfig.Name, Apply: apply})
			if err != nil {
				return c.Fail("✗ " + strs.Sentence(rpcerr.Reason(cmd.Context(), err)))
			}
			if len(preview.GetOutcomes()) == 0 {
				c.Warning("The Bitwarden project contains no secrets.")
				return nil
			}
			var rows [][]string
			set := 0
			for _, row := range preview.GetOutcomes() {
				rows = append(rows, []string{c.Paint(row.GetName(), cli.Cyan), action(c, row.GetAction())})
				if row.GetAction() == "exported" || row.GetAction() == "overrode" {
					set++
				}
			}
			c.Table([]string{"Variable", "Action"}, rows)
			for _, warning := range preview.GetWarnings() {
				c.Warning(strs.Sentence(warning))
			}
			if !apply {
				c.Say("\n  Nothing changed; icebath loads these secrets automatically on startup. Pass " + c.Paint("--apply", cli.Cyan) +
					" to apply them to the running instance now.")
				return nil
			}
			c.Blank()
			c.Success("Applied " + strs.Count(set, "secret") + " to the running instance for this profile.")
			return nil
		}}
	command.Flags().BoolVar(&apply, "apply", false, "Apply secrets to the running instance for this profile")
	return command
}

// action formats the outcome label for one secret during sync.
func action(c *cli.Console, kind string) string {
	switch kind {
	case "skip_token":
		return c.Paint("Skipped (stores the access token)", cli.Dim)
	case "skip_protected":
		return c.Paint("Skipped (reserved by icebath)", cli.Dim)
	case "skip_invalid":
		return c.Paint("Skipped (invalid environment variable name)", cli.Dim)
	case "skip_set":
		return c.Paint("Skipped (already set)", cli.Dim)
	case "exported":
		return c.Paint("Set", cli.Green)
	case "overrode":
		return c.Paint("Overrode existing value", cli.Green)
	case "override":
		return c.Paint("Would override existing value", cli.Green)
	}
	return c.Paint("Would be set", cli.Green)
}
