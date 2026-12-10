package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

type commands struct{}

func Register(host *cli.CLI) {
	host.Register(commands{})
}

// Usage text and examples for commands missing required arguments.
type usage struct {
	line     string
	examples []string
}

var (
	usageGet = usage{"Usage: icebath config get <key> [--json] [--raw]",
		[]string{"icebath config get agent.model", "icebath config get terminal.backend", "icebath config get skills.config --json"}}
	usageSet = usage{"Usage: icebath config set <key> <value>",
		[]string{"icebath config set agent.model vendor/model-a", "icebath config set terminal.backend docker",
			"icebath config set OPENROUTER_API_KEY sk-or-..."}}
	usageUnset = usage{"Usage: icebath config unset <key>",
		[]string{"icebath config unset agent.model", "icebath config unset terminal.backend", "icebath config unset OPENROUTER_API_KEY"}}
)

// exit prints usage and examples, then exits with status 1.
func (u usage) exit(c *cli.Console) error {
	c.Say(u.line)
	c.Blank()
	c.Say("Examples")
	for _, example := range u.examples {
		c.Say("  " + example)
	}
	return cli.Exit(1)
}

// refused prints a sanitized error message to stderr and exits with status 1.
func refused(cmd *cobra.Command, err error) error {
	fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+strs.Sentence(safe(rpcerr.Reason(cmd.Context(), err))))
	return cli.Exit(1)
}

// safe strips terminal escape sequences, control characters (except tabs and newlines),
// and invisible Unicode TAG characters from server-supplied strings.
func safe(text string) string {
	return term.StripTags(term.SanitizeDisplay(text))
}

// Subcommand summary printed for unknown subcommands.
const usageText = `Available commands:
  icebath config                     Show all settings and file locations
  icebath config edit                Open the settings file in your editor
  icebath config get <key>           Print the current effective value of a setting
  icebath config set <key> <value>   Change a setting or save an API key
  icebath config unset <key>         Reset a setting or remove a saved API key
  icebath config check               Validate settings and check API key status
  icebath config path                Print the settings file path
  icebath config env-path            Print the keys file path`

// managed reports whether a package manager controls settings and prints a notice on stderr.
// It returns true without an error because the installation itself is working.
func managed(cmd *cobra.Command, service configv1connect.ConfigServiceClient, profile string) (bool, error) {
	files, err := service.Files(cmd.Context(), &configv1.FilesRequest{Profile: profile})
	if err != nil {
		return false, refused(cmd, err)
	}
	system := files.GetManagedSystem()
	if system == "" {
		return false, nil
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "✗ Settings cannot be changed here. This copy of icebath is managed by %s. Update settings through "+
		"%s.\n", system, system)
	return true, nil
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := configv1connect.NewConfigServiceClient(conn)
	// Leave profile empty so the server uses the active window's profile (or -p if specified).
	const profile = ""
	show := func(cmd *cobra.Command, _ []string) error { return showConfig(cmd, service, profile) }
	root := &cobra.Command{
		Use:     "config",
		Short:   "Show and change settings",
		GroupID: cli.GroupApp,
		Long: "Settings are stored in config.yaml and API keys in .env, one per profile. Without a subcommand, config lists all " +
			"settings. The /settings screen in the app edits the same settings.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "✗ Unknown config command %s.\n\n%s\n", args[0], usageText)
				return cli.Exit(1)
			}
			return show(cmd, args)
		},
	}
	var asJSON, raw, shared bool
	get := &cobra.Command{
		Use:     "get [key]",
		Short:   "Print a setting's effective value",
		Long:    "Prints the effective value, using environment variables first, then saved settings, then defaults. Preserves ${NAME} references and reports missing variables. Uppercase keys refer to credentials in the keys file, hidden by default. Use --raw to reveal credentials and expand variable references.",
		Example: "  icebath config get agent.model\n  icebath config get skills.config --json",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if len(args) == 0 {
				return usageGet.exit(c)
			}
			response, err := service.Value(cmd.Context(), &configv1.ValueRequest{Key: args[0], Profile: profile, Raw: raw})
			if err != nil {
				return refused(cmd, err)
			}
			if !response.GetFound() {
				fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+args[0]+" is not set.")
				return cli.Exit(1)
			}
			if note := safe(response.GetNote()); note != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), note)
			}
			if asJSON {
				fmt.Fprintln(cmd.OutOrStdout(), response.GetJson())
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), response.GetYaml())
			}
			return nil
		},
	}
	get.Flags().BoolVar(&asJSON, "json", false, "Print the value as JSON")
	get.Flags().BoolVar(&raw, "raw", false, "Reveal credentials and expand variable references")
	path := &cobra.Command{
		Use:   "path",
		Short: "Print the settings file path",
		Long:  "Prints this profile's config.yaml path. Use --shared for the shared settings file.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			files, err := service.Files(cmd.Context(), &configv1.FilesRequest{Profile: profile})
			if err != nil {
				return refused(cmd, err)
			}
			target := files.GetOwn()
			if shared || target == "" {
				target = files.GetShared()
			}
			fmt.Fprintln(cmd.OutOrStdout(), target)
			return nil
		},
	}
	path.Flags().BoolVar(&shared, "shared", false, "Use the shared settings file instead of the profile's own file")
	var editShared bool
	edit := &cobra.Command{
		Use:   "edit",
		Short: "Open the settings file in your editor",
		Long: "Opens config.yaml in $EDITOR. Creates the file with all defaults commented out if missing, then validates the " +
			"file after editing.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return editConfig(cmd, service, profile, editShared) },
	}
	edit.Flags().BoolVar(&editShared, "shared", false, "Edit the shared settings file instead of the profile's own file")
	root.AddCommand(
		&cobra.Command{Use: "show", Short: "List settings and configuration file locations", Args: cobra.NoArgs, RunE: show,
			Long: "Prints the settings file and keys file paths, configured API keys, and all settings with their values."},
		edit,
		get,
		&cobra.Command{
			Use:   "set [key] [value]",
			Short: "Change a setting or save an API key",
			Long: "Saves a setting value to the settings file, or saves uppercase keys such as OPENROUTER_API_KEY to the keys file. " +
				"Durations accept formats like 30s, 5m, or 2h.",
			Example: "  icebath config set terminal.backend docker\n  icebath config set terminal.timeout 5m\n  icebath config set OPENROUTER_API_KEY sk-or-...",
			Args:    cobra.MaximumNArgs(2),
			RunE: func(cmd *cobra.Command, args []string) error {
				c := cli.NewConsole(cmd)
				if len(args) < 2 {
					return usageSet.exit(c)
				}
				if stop, err := managed(cmd, service, profile); stop || err != nil {
					return err
				}
				response, err := service.Put(cmd.Context(), &configv1.PutRequest{Key: args[0], Value: args[1], Profile: profile})
				if err != nil {
					return refused(cmd, err)
				}
				if warning := safe(response.GetWarning()); warning != "" {
					fmt.Fprintln(cmd.OutOrStdout(), warning)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "✓ Saved in %s.\n", response.GetDestination())
				return nil
			},
		},
		&cobra.Command{
			Use:     "unset [key]",
			Short:   "Reset a setting or remove a saved API key",
			Long:    "Removes a saved setting value to restore its default, or removes uppercase keys from the keys file.",
			Example: "  icebath config unset agent.model\n  icebath config unset OPENROUTER_API_KEY",
			Args:    cobra.MaximumNArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				c := cli.NewConsole(cmd)
				if len(args) == 0 {
					return usageUnset.exit(c)
				}
				if stop, err := managed(cmd, service, profile); stop || err != nil {
					return err
				}
				response, err := service.Unset(cmd.Context(), &configv1.UnsetRequest{Key: args[0], Profile: profile})
				if err != nil {
					return refused(cmd, err)
				}
				if !response.GetFound() {
					fmt.Fprintln(cmd.ErrOrStderr(), "✗ No saved value found for "+args[0]+".")
					return cli.Exit(1)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "✓ Removed %s from %s.\n", args[0], response.GetDestination())
				return nil
			},
		},
		path,
		&cobra.Command{
			Use:   "env-path",
			Short: "Print the keys file path",
			Long:  "Prints the path to this profile's .env file containing API keys.",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				files, err := service.Files(cmd.Context(), &configv1.FilesRequest{Profile: profile})
				if err != nil {
					return refused(cmd, err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), files.GetEnv())
				return nil
			},
		},
		&cobra.Command{
			Use:   "check",
			Short: "Check settings and configured API keys",
			Long:  "Reports syntax or schema issues in the settings file, ineffective settings, and configured or missing API keys.",
			Args:  cobra.NoArgs,
			RunE:  func(cmd *cobra.Command, _ []string) error { return checkConfig(cmd, service, profile) },
		},
	)
	return []*cobra.Command{root}
}

// checkConfig prints saved setting diagnostics followed by missing, set, and optional API keys.
func checkConfig(cmd *cobra.Command, service configv1connect.ConfigServiceClient, profile string) error {
	response, err := service.Check(cmd.Context(), &configv1.CheckRequest{Profile: profile})
	if err != nil {
		return refused(cmd, err)
	}
	c := cli.NewConsole(cmd)
	heading := func(title string) {
		c.Blank()
		c.Say(title, cli.Cyan, cli.Bold)
	}
	heading("Saved settings")
	if diagnostics := response.GetDiagnostics(); len(diagnostics) > 0 {
		for _, line := range diagnostics {
			c.Warning(safe(line))
		}
	} else {
		c.Success("No problems found.")
	}
	var missing, set, open []*configv1.Variable
	for _, variable := range response.GetRequired() {
		if variable.GetSet() {
			set = append(set, variable)
		} else {
			missing = append(missing, variable)
		}
	}
	for _, variable := range response.GetOptional() {
		if variable.GetSet() {
			set = append(set, variable)
		} else {
			open = append(open, variable)
		}
	}
	if len(missing) > 0 {
		heading("Missing required keys")
		for _, variable := range missing {
			c.Failure(named(variable))
		}
	}
	if len(set) > 0 {
		heading("Set keys")
		for _, variable := range set {
			c.Success(named(variable))
		}
	}
	if len(open) > 0 {
		heading(strs.Count(len(open), "optional key") + " not set")
		for _, variable := range open {
			c.Info(named(variable))
		}
	}
	c.Blank()
	return nil
}

// named returns the variable name with its description when available.
func named(variable *configv1.Variable) string {
	if about := variable.GetAbout(); about != "" {
		return variable.GetName() + ", " + about
	}
	return variable.GetName()
}

// runEditor launches the terminal editor on path. Non-zero editor exit codes are ignored.
func runEditor(ctx context.Context, editor, path string) error {
	run := term.EditorCommand(ctx, editor, path)
	run.Stdin, run.Stdout, run.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := run.Run(); err != nil {
		if _, exited := errors.AsType[*exec.ExitError](err); !exited {
			return err
		}
	}
	return nil
}

// editConfig opens config.yaml (or the shared file) in an editor, using a temporary local copy when the file is remote, then writes and reloads it.
func editConfig(cmd *cobra.Command, service configv1connect.ConfigServiceClient, profile string, shared bool) error {
	ctx := cmd.Context()
	files, err := service.Files(ctx, &configv1.FilesRequest{Profile: profile})
	if err != nil {
		return refused(cmd, err)
	}
	out := cmd.OutOrStdout()
	if system := files.GetManagedSystem(); system != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "✗ Settings cannot be changed here. This copy of icebath is managed by %s. Update settings through "+
			"%s.\n", system, system)
		return nil
	}
	target := files.GetOwn()
	if shared {
		target = files.GetShared()
	}
	if target == "" {
		fmt.Fprintln(cmd.ErrOrStderr(), "✗ No settings file exists to edit because this profile stores settings remotely. Use `icebath config "+
			"set <key> <value>`.")
		return cli.Exit(1)
	}
	host, _ := os.Hostname()
	local := host == files.GetHost() && fsx.IsDir(filepath.Dir(target))
	read, err := service.Read(ctx, &configv1.ReadRequest{Path: target, Profile: profile})
	if err != nil {
		return refused(cmd, err)
	}
	// Initialize missing files from the scope template with all defaults commented out.
	if !read.GetExists() {
		seeded, err := service.Seed(ctx, &configv1.SeedRequest{Path: target, Profile: profile})
		if err != nil {
			return refused(cmd, err)
		}
		if seeded.GetSeeded() {
			fmt.Fprintf(out, "Created %s with default settings.\n", target)
		}
		if read, err = service.Read(ctx, &configv1.ReadRequest{Path: target, Profile: profile}); err != nil {
			return refused(cmd, err)
		}
	}
	editing := target
	if !local {
		temp, err := os.MkdirTemp("", "icebath-config-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(temp)
		editing = filepath.Join(temp, filepath.Base(target))
		if err := os.WriteFile(editing, []byte(read.GetText()), 0o600); err != nil {
			return err
		}
	}
	chosen := term.Editor()
	if chosen == "" {
		fmt.Fprintln(out, "No editor configured. Set EDITOR or open the settings file directly:")
		fmt.Fprintf(out, "  %s\n", target)
		return nil
	}
	fmt.Fprintf(out, "Opening %s in %s.\n", target, chosen)
	if err := runEditor(ctx, chosen, editing); err != nil {
		return err
	}
	edited, err := os.ReadFile(editing)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !local && bytes.Equal(edited, []byte(read.GetText())) {
		fmt.Fprintln(out, "No changes made.")
		return nil
	}
	written, err := service.Write(ctx, &configv1.WriteRequest{Path: target, Text: string(edited), Profile: profile})
	if err != nil {
		return refused(cmd, err)
	}
	if problem := safe(written.GetProblem()); problem != "" {
		c := cli.NewConsole(cmd)
		c.Warning(fmt.Sprintf("%s has a syntax or validation error: %s. Until it is fixed, icebath will use the last valid settings. Run `icebath config "+
			"check` after fixing it.", target, problem))
	}
	return nil
}
