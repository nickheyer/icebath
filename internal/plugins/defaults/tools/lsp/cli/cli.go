// Package cli registers the icebath lsp subcommands.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	lspconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	lspv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lsp/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/lsp/v1/lspv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// Exit code error returned after output has already been printed.
type exit int

func (e exit) Error() string { return "" }

func (e exit) ExitCode() int { return int(e) }

type commands struct{}

func Register(registry *cli.Registry) {
	registry.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := lspv1connect.NewLspServiceClient(conn)
	root := &cobra.Command{
		Use:     "lsp",
		GroupID: cli.GroupAbilities,
		Short:   "Install and check language servers",
		Long: "Language servers check files edited by the agent and report diagnostics. Use these commands to inspect server status, " +
			"install servers, configure custom servers, enable or disable servers, and stop running servers. Running lsp without a subcommand shows status.",
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "✗ Unknown lsp command %q. Run icebath lsp --help for usage.\n", args[0])
				return exit(2)
			}
			return status(cmd, service, false)
		},
	}
	var asJSON, installedOnly bool
	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show language server status",
		Long:  "Shows whether code is checked, each language server's status, and folders blocked from server access.",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return status(cmd, service, asJSON) },
	}
	statusCmd.Flags().BoolVar(&asJSON, "json", false, "Print the result as JSON")
	list := &cobra.Command{
		Use:   "list",
		Short: "List supported language servers",
		Long:  "Lists built-in and custom language servers with their status and file extensions.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			response, err := service.Status(cmd.Context(), &lspv1.StatusRequest{})
			if err != nil {
				return err
			}
			var rows [][]string
			standing := false
			for _, srv := range response.GetServers() {
				if !installedOnly || srv.GetPath() != "" {
					rows = append(rows, []string{srv.GetId(), state(srv, response.GetDisabled()), types(srv.GetExtensions()), srv.GetStandsInFor()})
					standing = standing || srv.GetStandsInFor() != ""
				}
			}
			c := cli.NewConsole(cmd)
			if len(rows) == 0 {
				c.Say("No language servers are installed yet.")
				return nil
			}
			// Show the fallback column only if at least one listed server replaces another.
			headers := []string{"Server", "State", "Files it checks"}
			if standing {
				headers = append(headers, "Fallback for")
			}
			c.Table(headers, rows)
			return nil
		},
	}
	list.Flags().BoolVar(&installedOnly, "installed-only", false, "List only the language servers that are installed")
	install := &cobra.Command{
		Use:     "install <server>",
		Short:   "Install a language server",
		Long:    "Installs a language server by name from lsp list.",
		Example: "  icebath lsp install gopls",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return installed(cmd, service, &lspv1.InstallRequest{Server: args[0]})
		},
	}
	all := &cobra.Command{
		Use:   "install-all",
		Short: "Install available language servers and report missing dependencies",
		Long:  "Installs all supported missing language servers and reports prerequisites for remaining servers.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return installed(cmd, service, &lspv1.InstallRequest{All: true})
		},
	}
	stop := &cobra.Command{
		Use:     "stop",
		Aliases: []string{"restart"},
		Short:   "Stop the running language servers",
		Long:    "Stops the profile's running language servers. The next file edit starts them again.",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			// Standalone CLI invocations do not host running language servers.
			if cli.OwnServer(cmd.Context()) {
				return c.Fail("✗ Language servers run inside the process that started them; this standalone command cannot stop them. " +
					"Stop them in the app with /lsp or connect first via icebath connect.")
			}
			response, err := service.Stop(cmd.Context(), &lspv1.StopRequest{})
			if err != nil {
				return err
			}
			if response.GetStopped() == 0 {
				c.Say("No language server was running.")
				return nil
			}
			c.Success("Stopped " + strs.Count(int(response.GetStopped()), "language server") + ". The next edit starts them again.")
			return nil
		},
	}
	which := &cobra.Command{
		Use:     "which <server>",
		Short:   "Print where a language server is installed",
		Long:    "Prints the path to a language server binary, or exits with an error if not installed.",
		Example: "  icebath lsp which gopls",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			response, err := service.Which(cmd.Context(), &lspv1.WhichRequest{Server: args[0]})
			if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() == connect.CodeNotFound {
				fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+safe(failure.Message()))
				return exit(2)
			}
			if err != nil {
				return err
			}
			if response.GetPath() == "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "✗ %s is not installed. Install it with icebath lsp install %s.\n", args[0], args[0])
				return exit(1)
			}
			fmt.Fprintln(cmd.OutOrStdout(), response.GetPath())
			return nil
		},
	}
	var command, fileTypes string
	add := &cobra.Command{
		Use:     "add <name> --command <command> --types <file types>",
		Short:   "Add a custom language server",
		Long:    "Registers a custom language server with its name, startup command, and file extensions.",
		Example: `  icebath lsp add my-go --command "gopls serve" --types .go,.mod`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := service.Add(cmd.Context(), &lspv1.AddRequest{Name: args[0], Command: command, Types: fileTypes}); err != nil {
				return refused(cmd, err)
			}
			cli.NewConsole(cmd).Success("Added " + args[0] + ". It checks " + strings.Join(strings.FieldsFunc(fileTypes, separator), ", ") + " files.")
			return nil
		},
	}
	add.Flags().StringVar(&command, "command", "", "Command and arguments to start the server, such as gopls serve")
	add.Flags().StringVar(&fileTypes, "types", "", "Comma-separated file extensions to check, such as .go,.mod")
	remove := &cobra.Command{
		Use:     "remove <server>",
		Aliases: []string{"rm"},
		Short:   "Remove a custom language server",
		Long:    "Removes a custom language server, or resets overrides for a built-in server.",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := service.Remove(cmd.Context(), &lspv1.RemoveRequest{Server: args[0]}); err != nil {
				return refused(cmd, err)
			}
			cli.NewConsole(cmd).Success("Removed " + args[0] + ".")
			return nil
		},
	}
	turn := func(on bool) *cobra.Command {
		use, short, long, done := "off <server>", "Turn a language server off", "Disables a language server so it will not start.", "Turned off "
		if on {
			use, short, long, done = "on <server>", "Turn a language server on", "Re-enables a disabled language server.", "Turned on "
		}
		return &cobra.Command{Use: use, Short: short, Long: long, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			if _, err := service.Turn(cmd.Context(), &lspv1.TurnRequest{Server: args[0], On: on}); err != nil {
				return refused(cmd, err)
			}
			cli.NewConsole(cmd).Success(done + args[0] + ".")
			return nil
		}}
	}
	trust := &cobra.Command{
		Use:   "trust",
		Short: "Trust folders blocked from language server access",
		Long:  "Trusts untrusted folders skipped by language servers so servers can run project tools there.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Untrusted skipped folders are tracked in-memory by the running instance.
			if cli.OwnServer(cmd.Context()) {
				return cli.NewConsole(cmd).Fail("✗ Standalone commands cannot inspect blocked folders in another process. Trust " +
					"them in the app with /lsp or connect first via icebath connect.")
			}
			response, err := service.Trust(cmd.Context(), &lspv1.TrustRequest{})
			if err != nil {
				return refused(cmd, err)
			}
			cli.NewConsole(cmd).Success("Trusted " + safe(strings.Join(response.GetFolders(), ", ")) + ". Servers will start on the next edit.")
			return nil
		},
	}
	root.AddCommand(statusCmd, list, install, all, stop, which, add, remove, turn(true), turn(false), trust)
	for _, c := range append([]*cobra.Command{root}, root.Commands()...) {
		c.RunE = interruptible(c.RunE)
	}
	return []*cobra.Command{root}
}

// Reports whether r separates file extension entries.
func separator(r rune) bool { return r == ',' || r == ' ' || r == '\t' }

// Prints Connect RPC validation errors and exits with status 1.
func refused(cmd *cobra.Command, err error) error {
	if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() != connect.CodeUnavailable {
		fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+safe(failure.Message()))
		return exit(1)
	}
	return err
}

// Sanitizes server output for terminal display by stripping ANSI escapes, control chars, and Unicode TAG characters.
func safe(text string) string {
	return term.StripTags(term.SanitizeDisplay(text))
}

// Returns exit code 130 when the command context is canceled by user interrupt.
func interruptible(run func(cmd *cobra.Command, args []string) error) func(cmd *cobra.Command, args []string) error {
	return func(cmd *cobra.Command, args []string) error {
		err := run(cmd, args)
		if err != nil && cmd.Context().Err() != nil {
			return exit(130)
		}
		return err
	}
}

// Streams installation progress output and exits with the reported status code.
func installed(cmd *cobra.Command, service lspv1connect.LspServiceClient, request *lspv1.InstallRequest) error {
	stream, err := service.Install(cmd.Context(), request)
	if err != nil {
		return err
	}
	defer stream.Close()
	for {
		event, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			return errors.New("Installation stream ended without a completion status.")
		}
		if err != nil {
			return err
		}
		switch kind := event.GetKind().(type) {
		case *lspv1.InstallEvent_Out:
			fmt.Fprint(cmd.OutOrStdout(), kind.Out)
		case *lspv1.InstallEvent_Err:
			fmt.Fprintln(cmd.ErrOrStderr(), "✗ "+safe(kind.Err))
		case *lspv1.InstallEvent_Outcome:
			outcome(cli.NewConsole(cmd), kind.Outcome)
		case *lspv1.InstallEvent_ExitCode:
			if kind.ExitCode != 0 {
				return exit(kind.ExitCode)
			}
			return nil
		}
	}
}

// Prints installed server paths and missing prerequisites after installation.
func outcome(c *cli.Console, told *lspv1.Outcome) {
	c.Blank()
	if done := told.GetDone(); done != "" {
		c.Success(done)
	}
	// Print binary paths for newly installed servers.
	for _, done := range told.GetInstalled() {
		if !done.GetAlready() && done.GetPath() != "" {
			c.Say("  " + done.GetServer() + " runs from " + done.GetPath() + ".")
		}
	}
	for _, need := range told.GetNeeds() {
		// Manual install instructions are informational rather than warnings.
		if need.GetByHand() {
			c.Say(safe(need.GetText()))
			continue
		}
		c.Warning(safe(need.GetText()))
		if setting := need.GetSetting(); setting != "" {
			c.Say("  icebath config set " + setting + " " + need.GetValue())
		}
	}
}

// Formats up to five file extensions with a summary count for any remainder.
func types(extensions []string) string {
	summary := strings.Join(extensions[:min(len(extensions), 5)], ", ")
	if len(extensions) > 5 {
		summary += " and " + strs.Number(float64(len(extensions)-5)) + " more"
	}
	return summary
}

// Returns the display title for a wait mode value.
func choice(value string) string {
	switch value {
	case lspconfig.WaitDocument:
		return lspconfig.WaitDocumentTitle
	case lspconfig.WaitFull:
		return lspconfig.WaitFullTitle
	}
	return value
}

// Returns the display state for srv, noting if disabled by a fallback server.
func state(srv *lspv1.Server, disabled []string) string {
	by := srv.GetStandsInFor()
	if srv.GetState() == lspconfig.Off && by != "" && slices.Contains(disabled, by) && !slices.Contains(disabled, srv.GetId()) {
		return "Off while " + by + " is off"
	}
	return srv.GetState()
}

// Maps a running client state to its display label.
func running(state string) string {
	switch state {
	case "running", "starting":
		return "Running"
	case "stopped":
		return "Stopped"
	case "error":
		return "Failed"
	}
	return state
}

func status(cmd *cobra.Command, service lspv1connect.LspServiceClient, asJSON bool) error {
	response, err := service.Status(cmd.Context(), &lspv1.StatusRequest{})
	if err != nil {
		return err
	}
	if asJSON {
		return statusJSON(cmd.OutOrStdout(), response)
	}
	c := cli.NewConsole(cmd)
	c.Pairs("Language servers", [][2]string{
		{"Checks", c.OnOff(response.GetChecking())},
		{"Autoinstall", c.OnOff(response.GetInstallWhenNeeded())},
		{"Wait", choice(response.GetWaitMode())},
		{"Timeout", strs.Span(time.Duration(response.GetWaitTimeout() * float64(time.Second)))},
	})
	if !response.GetChecking() {
		c.Say("No language server runs while Checks is off. Turn it on in /lsp.")
	}
	if clients := response.GetClients(); len(clients) > 0 {
		var rows [][]string
		for _, client := range clients {
			rows = append(rows, []string{client.GetServer(), running(client.GetState()), safe(client.GetRoot())})
		}
		c.Blank()
		c.Table([]string{"Server", "State", "Folder"}, rows)
	}
	if broken := response.GetBroken(); len(broken) > 0 {
		c.Blank()
		c.Warning(strs.Count(len(broken), "server") + " failed to start. Stop servers in /lsp to retry on the next edit.")
		var rows [][]string
		for _, b := range broken {
			rows = append(rows, []string{b.GetServer(), safe(b.GetRoot())})
		}
		c.Table([]string{"Server", "Folder"}, rows)
	}
	if skipped := response.GetUntrustedSkipped(); len(skipped) > 0 {
		c.Blank()
		c.Warning(strs.Count(len(skipped), "server") + " skipped because the folder is not trusted. Trust it in /lsp.")
		var rows [][]string
		for _, u := range skipped {
			rows = append(rows, []string{u.GetServer(), safe(u.GetRoot())})
		}
		c.Table([]string{"Server", "Folder"}, rows)
	}
	var handed [][]string
	for _, srv := range response.GetServers() {
		for _, root := range srv.GetDeclined() {
			handed = append(handed, []string{srv.GetId(), srv.GetStandsInFor(), safe(root)})
		}
	}
	if len(handed) > 0 {
		c.Blank()
		c.Info("These folders use project settings requiring the primary server, so fallback servers delegated to it.")
		c.Table([]string{"Server", "Delegated to", "Folder"}, handed)
	}
	if response.GetExcludeRootsInvalid() {
		c.Blank()
		c.Warning("Skipped in /lsp contains invalid folder patterns; code checks are paused until fixed.")
	}
	for _, w := range response.GetWarnings() {
		c.Blank()
		c.Warning(safe(w))
	}
	var rows [][]string
	for _, srv := range response.GetServers() {
		var about []string
		if desc := strings.TrimSuffix(strings.TrimSpace(safe(srv.GetDescription())), "."); desc != "" {
			about = append(about, desc)
		}
		if by := srv.GetStandsInFor(); by != "" {
			about = append(about, "Fallback for "+by)
		}
		if !srv.GetUntrustedSafe() {
			about = append(about, "Starts only in trusted folders")
		}
		rows = append(rows, []string{srv.GetId(), state(srv, response.GetDisabled()), types(srv.GetExtensions()), strings.Join(about, ". ")})
	}
	c.Blank()
	c.Table([]string{"Server", "State", "Files it checks", "About"}, rows)
	// Standalone CLI commands cannot observe servers running in other processes.
	if cli.OwnServer(cmd.Context()) {
		c.Blank()
		c.Info("This command runs separately, so it shows installed servers but not servers started by a running icebath.")
	}
	return nil
}

// Encodes the language server status response as indented JSON.
func statusJSON(w io.Writer, response *lspv1.StatusResponse) error {
	type client struct {
		Server  string   `json:"server_id"`
		Root    string   `json:"workspace_root"`
		Folders []string `json:"workspace_folders"`
		State   string   `json:"state"`
		Running bool     `json:"running"`
	}
	type service struct {
		Enabled           bool        `json:"enabled"`
		WaitMode          string      `json:"wait_mode"`
		WaitTimeout       float64     `json:"wait_timeout"`
		InstallWhenNeeded bool        `json:"install_when_needed"`
		Clients           []client    `json:"clients"`
		Broken            [][2]string `json:"broken"`
		Disabled          []string    `json:"disabled_servers"`
		RetrySeconds      float64     `json:"broken_retry_seconds"`
		WarmupTimeout     float64     `json:"warmup_timeout"`
		ExcludeRoots      any         `json:"exclude_roots"`
		Trusted           []string    `json:"trusted_workspaces"`
		UntrustedSkipped  [][2]string `json:"untrusted_skipped"`
	}
	type server struct {
		ID          string   `json:"server_id"`
		Extensions  []string `json:"extensions"`
		Description string   `json:"description"`
		State       string   `json:"state"`
		Path        string   `json:"path"`
		Added       bool     `json:"added"`
		Command     string   `json:"command,omitempty"`
		StandsInFor string   `json:"stands_in_for,omitempty"`
		Declined    []string `json:"declined,omitempty"`
	}
	pairs := func(in []*lspv1.Pair) [][2]string {
		out := [][2]string{}
		for _, p := range in {
			out = append(out, [2]string{p.GetServer(), p.GetRoot()})
		}
		return out
	}
	texts := func(in []string) []string {
		if in == nil {
			return []string{}
		}
		return in
	}
	s := service{Enabled: response.GetChecking(), WaitMode: response.GetWaitMode(), WaitTimeout: response.GetWaitTimeout(),
		InstallWhenNeeded: response.GetInstallWhenNeeded(), Clients: []client{}, Broken: pairs(response.GetBroken()),
		Disabled: texts(response.GetDisabled()), RetrySeconds: response.GetBrokenRetrySeconds(), WarmupTimeout: response.GetWarmupTimeout(),
		ExcludeRoots: texts(response.GetExcludeRoots()), Trusted: texts(response.GetTrustedWorkspaces()), UntrustedSkipped: pairs(response.GetUntrustedSkipped())}
	if response.GetExcludeRootsInvalid() {
		s.ExcludeRoots = "INVALID"
	}
	for _, c := range response.GetClients() {
		s.Clients = append(s.Clients, client{Server: c.GetServer(), Root: c.GetRoot(), Folders: texts(c.GetFolders()), State: c.GetState(), Running: c.GetRunning()})
	}
	registry := []server{}
	for _, srv := range response.GetServers() {
		registry = append(registry, server{ID: srv.GetId(), Extensions: texts(srv.GetExtensions()), Description: srv.GetDescription(), State: srv.GetState(),
			Path: srv.GetPath(), Added: srv.GetAdded(), Command: srv.GetCommand(), StandsInFor: srv.GetStandsInFor(),
			Declined: srv.GetDeclined()})
	}
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	return encoder.Encode(struct {
		Service  service  `json:"service"`
		Registry []server `json:"registry"`
	}{s, registry})
}
