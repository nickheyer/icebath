// Package cli provides the `icebath extensions` subcommands for managing extensions, catalogs, widgets, and styles.
package cli

import (
	"cmp"
	"strings"
	"time"
	"unicode"

	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/spf13/cobra"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct{}

func Register(host *cli.CLI) {
	host.Register(commands{})
}

func (commands) Commands(conn *connect.Client) []*cobra.Command {
	service := extensionsv1connect.NewExtensionServiceClient(conn)
	drawn := extensionsv1connect.NewWidgetServiceClient(conn)
	root := &cobra.Command{
		Use:     "extensions",
		GroupID: cli.GroupAbilities,
		Short:   "Find, install and manage extensions",
		Long: "Extensions add tools, commands, hooks, skills, widgets, styles, and scheduled jobs. Each profile installs extensions from " +
			"the catalog, GitHub, a git URL, or a local folder after permission review. Without a subcommand, lists installed extensions " +
			"and their status.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, service) },
	}
	root.AddCommand(&cobra.Command{Use: "list", Short: "List this profile's extensions and their status", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, service) }},
		show(service), catalog(service), install(service), updates(service), update(service), turn(service, true), turn(service, false),
		remove(service), verify(service), restart(service), widgets(drawn), widget(drawn), styles(service), watch(service))
	return []*cobra.Command{root}
}

// painted returns the extension status label colored by severity tone.
func painted(c *cli.Console, e *extensionsv1.Extension, safe bool) string {
	word, tone := extensions.Stands(e, safe)
	switch tone {
	case extensions.Idle:
		return c.Paint(word, cli.Dim)
	case extensions.Heed:
		return c.Paint(word, cli.Yellow)
	case extensions.Broken:
		return c.Paint(word, cli.Red)
	}
	return c.Paint(word, cli.Green)
}

// origin formats the extension source for display.
func origin(e *extensionsv1.Extension) string {
	switch e.GetSource() {
	case extensions.FromCatalog:
		return "Catalog"
	case extensions.FromGit:
		if ref := e.GetRef(); ref != "" {
			return e.GetUrl() + " (" + ref + ")"
		}
		return e.GetUrl()
	case extensions.FromFolder:
		return e.GetUrl()
	}
	return "Manual"
}

// plain normalizes extension-provided text onto a single line without ANSI sequences or control characters.
func plain(text string) string {
	return strs.Line(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.Strip(text)))
}

// find fetches the profile's extensions and returns the extension matching name, or nil if absent.
func find(cmd *cobra.Command, service extensionsv1connect.ExtensionServiceClient, name string) (*extensionsv1.ListResponse,
	*extensionsv1.Extension, error) {
	response, err := service.List(cmd.Context(), &extensionsv1.ListRequest{})
	if err != nil {
		return nil, nil, err
	}
	for _, e := range response.GetExtensions() {
		if e.GetName() == name {
			return response, e, nil
		}
	}
	return response, nil, nil
}

// list prints installed extensions and their status for the current profile.
func list(cmd *cobra.Command, service extensionsv1connect.ExtensionServiceClient) error {
	response, err := service.List(cmd.Context(), &extensionsv1.ListRequest{})
	if err != nil {
		return err
	}
	c := cli.NewConsole(cmd)
	if response.GetSafe() {
		c.Warning("Safe mode is enabled; extensions will not load.")
	}
	if len(response.GetExtensions()) == 0 {
		c.Say("No extensions installed.")
		return nil
	}
	var rows [][]string
	for _, e := range response.GetExtensions() {
		rows = append(rows, []string{e.GetName(), e.GetVersion(), painted(c, e, response.GetSafe()), origin(e)})
	}
	c.Table([]string{"Extension", "Version", "State", "From"}, rows)
	return nil
}

// kindLabel formats a capability category label as singular or plural based on n.
func kindLabel(noun string, n int) string {
	if n == 1 {
		return strs.Capital(noun)
	}
	return strs.Capital(strs.Plural(noun))
}

func show(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "show <extension>",
		Short: "Show extension details",
		Long: "Displays the extension's description, status and load errors, provided capabilities (tools, commands, widgets, " +
			"scheduled jobs), granted permissions, missing configuration keys, and install source.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			response, e, err := find(cmd, service, args[0])
			if err != nil {
				return err
			}
			if e == nil {
				return c.Fail("Extension " + args[0] + " not found.")
			}
			pairs := [][2]string{{"State", painted(c, e, response.GetSafe())}}
			add := func(label, value string) {
				if value != "" {
					pairs = append(pairs, [2]string{label, value})
				}
			}
			add("Version", e.GetVersion())
			add("About", strs.Full(e.GetDescription()))
			add("Author", e.GetAuthor())
			add("Homepage", e.GetHomepage())
			add("License", e.GetLicense())
			add("Tags", strings.Join(e.GetTags(), ", "))
			add("Works with", strings.Join(e.GetWorks(), ", "))
			if e.GetPortable() {
				add("Format", "Agent Plugins")
			}
			switch e.GetRuntime() {
			case extensions.Program:
				add("Runs", "Native executable")
			case extensions.Wasm:
				add("Runs", "WebAssembly inside icebath")
			}
			from := origin(e)
			if commit := e.GetCommit(); commit != "" {
				from += " at " + commit
			}
			add("From", from)
			if at := e.GetInstalled(); at != nil {
				add("Installed", strs.When(at.AsTime()))
			}
			if at := e.GetUpdated(); at != nil {
				add("Updated", strs.When(at.AsTime()))
			}
			if available := e.GetUpdate(); available != nil {
				add("Update", "Available ("+available.GetTo()+")")
			}
			for _, kind := range e.GetAdds() {
				names := kind.GetNames()
				if kind.GetSlash() {
					slashed := make([]string, len(names))
					for i, name := range names {
						slashed[i] = "/" + name
					}
					names = slashed
				}
				add(kindLabel(kind.GetNoun(), len(names)), strings.Join(names, ", "))
			}
			for i, grant := range e.GetGrants() {
				label := ""
				if i == 0 {
					label = "May"
				}
				pairs = append(pairs, [2]string{label, grant})
			}
			if missing := e.GetMissing(); len(missing) > 0 {
				add("Needs", c.Paint(strings.Join(missing, ", ")+" set", cli.Yellow))
			}
			add("Settings", e.GetSettings())
			c.Pairs(e.GetTitle(), pairs)
			for _, problem := range []string{e.GetProblem(), e.GetFailed()} {
				if problem != "" {
					c.Failure(strs.Full(problem))
				}
			}
			return nil
		},
	}
}

func catalog(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	var fresh bool
	command := &cobra.Command{
		Use:   "catalog",
		Short: "Browse available extensions",
		Long: "Lists catalog extensions by tier and name, showing installed status, compatibility errors, and any installed extensions " +
			"removed from the catalog. Uses the 24-hour cached copy unless --fresh is passed.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Catalog(cmd.Context(), &extensionsv1.CatalogRequest{Fresh: fresh})
			if err != nil {
				return err
			}
			if e := response.GetError(); e != "" {
				c.Warning(strs.Full(e))
			}
			if len(response.GetEntries()) == 0 {
				c.Say("The catalog is empty.")
				return nil
			}
			var rows [][]string
			for _, entry := range response.GetEntries() {
				stands := ""
				switch {
				case entry.GetInstalled():
					stands = c.Paint("Installed", cli.Green)
				case entry.GetProblem() != "":
					stands = c.Paint("Unavailable: "+strs.Full(entry.GetProblem()), cli.Red)
				}
				rows = append(rows, []string{entry.GetName(), entry.GetVersion(), strs.Capital(entry.GetTier()), strs.Capital(entry.GetCategory()),
					strs.Opening(entry.GetDescription()), stands})
			}
			c.Table([]string{"Extension", "Version", "Tier", "Shelf", "About", ""}, rows)
			for _, pulled := range response.GetRemoved() {
				when := ""
				if date := pulled.GetDate(); date != "" {
					when = " on " + date
				}
				c.Warning(pulled.GetName() + " was removed from the catalog" + when + ". " + strs.Full(pulled.GetReason()))
			}
			return nil
		},
	}
	command.Flags().BoolVar(&fresh, "fresh", false, "Fetch the latest catalog instead of using the 24-hour cache")
	return command
}

func install(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	var ref string
	var yes, anyway bool
	command := &cobra.Command{
		Use:   "install <source>",
		Short: "Review permissions and install an extension",
		Long: "Fetches an extension by catalog name, owner/repo, git URL, or absolute folder path, displays its metadata and " +
			"permissions, installs it after confirmation, and prompts for required secrets. Use #folder for a subdirectory and @ref " +
			"or --ref for a branch or tag. Dangerous scan findings abort installation unless --anyway is passed.",
		Example: "  icebath extensions install clock\n  icebath extensions install owner/repo#extensions/clock --ref v1.0",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// An empty profile tells the server to infer the active profile from the calling client window.
			const profile = ""
			r, err := service.Inspect(cmd.Context(), &extensionsv1.InspectRequest{Profile: profile, Source: args[0], Ref: ref})
			if err != nil {
				return err
			}
			return put(cli.NewConsole(cmd), service, profile, r, yes, anyway)
		},
	}
	command.Flags().StringVar(&ref, "ref", "", "Branch or tag to fetch, overriding any @ref in the source")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Install without confirmation prompt")
	command.Flags().BoolVar(&anyway, "anyway", false, "Install even if the scan reports dangerous findings")
	return command
}

// review displays an extension's metadata, grants, scan result, and warnings.
func review(c *cli.Console, r *extensionsv1.Review) {
	var pairs [][2]string
	add := func(label, value string) {
		if value != "" {
			pairs = append(pairs, [2]string{label, value})
		}
	}
	add("About", strs.Full(r.GetDescription()))
	add("Author", r.GetAuthor())
	add("License", r.GetLicense())
	add("Tags", strings.Join(r.GetTags(), ", "))
	add("Works with", strings.Join(r.GetWorks(), ", "))
	if r.GetPortable() {
		add("Format", "Agent Plugins")
	}
	from := r.GetUrl()
	if commit := r.GetCommit(); commit != "" {
		from = strings.TrimSpace(from + " at " + commit)
	}
	if r.GetSource() == extensions.FromCatalog && from != "" {
		from = "Catalog (" + from + ")"
	}
	add("From", from)
	if r.GetReplaces() {
		add("Replaces", cmp.Or(r.GetReplacedVersion(), "Installed version"))
	}
	for i, grant := range r.GetGrants() {
		label := ""
		if i == 0 {
			label = "May"
		}
		pairs = append(pairs, [2]string{label, grant})
	}
	if r.GetWidened() {
		add("Changed", c.Paint("Requests additional permissions compared to the installed version", cli.Yellow))
	}
	if r.GetBuilds() {
		add("Builds", "Built from Go source during installation")
	}
	for _, note := range r.GetNotes() {
		add("Note", c.Paint(note, cli.Yellow))
	}
	switch {
	case r.GetDangerous():
		add("Scan", c.Paint("Dangerous", cli.Red))
	case r.GetCaution():
		add("Scan", c.Paint("Caution", cli.Yellow))
	}
	c.Pairs(strings.TrimSpace(r.GetTitle()+" "+r.GetVersion()), pairs)
	if report := strings.TrimSpace(r.GetReport()); report != "" {
		for _, line := range strings.Split(report, "\n") {
			c.Info(line)
		}
	}
}

// put displays the review and completes installation once confirmed, or cancels on decline or dangerous scan results.
func put(c *cli.Console, service extensionsv1connect.ExtensionServiceClient, profile string, r *extensionsv1.Review, yes, anyway bool) error {
	ctx := c.Context()
	review(c, r)
	letGo := func() {
		service.Cancel(ctx, &extensionsv1.CancelRequest{Profile: profile, Token: r.GetToken()})
	}
	verb := "Install"
	if r.GetReplaces() {
		verb = "Update"
	}
	if r.GetDangerous() && !anyway {
		letGo()
		return c.Fail("Security scan found dangerous code in " + r.GetTitle() + "; installation aborted. Pass --anyway only if you " +
			"trust the source.")
	}
	if !yes && !c.Confirm(verb+" "+r.GetTitle()+"?", false) {
		letGo()
		c.Say("Installation canceled.")
		return cli.Exit(1)
	}
	values := map[string]string{}
	if missing := r.GetMissing(); len(missing) > 0 && c.Interactive() {
		c.Say("Required values are stored in your keys file. Leave blank to configure later.")
		for _, need := range missing {
			question := need.GetName()
			if about := strings.TrimSpace(need.GetDescription() + " " + need.GetUrl()); about != "" {
				question += " (" + about + ")"
			}
			if value := c.Prompt(question, "", need.GetSecret()); value != "" {
				values[need.GetName()] = value
			}
		}
	}
	response, err := service.Install(ctx, &extensionsv1.InstallRequest{Profile: profile, Token: r.GetToken(), Values: values, Anyway: anyway})
	if err != nil {
		return err
	}
	e := response.GetExtension()
	named := strings.TrimSpace(e.GetTitle() + " " + e.GetVersion())
	told := named + " installed and enabled."
	switch {
	case r.GetReplaces() && e.GetVersion() != "":
		told = e.GetTitle() + " updated to " + e.GetVersion() + "."
	case r.GetReplaces():
		told = e.GetTitle() + " updated."
	case !e.GetOn():
		told = named + " installed (disabled)."
	}
	c.Success(told)
	if missing := e.GetMissing(); len(missing) > 0 {
		c.Warning("Still requires " + strs.And(missing) + " in your keys file.")
	}
	return nil
}

func updates(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "updates",
		Short: "Check for extension updates",
		Long: "Checks each installed extension's source for newer versions and lists available updates. " +
			"Run `icebath extensions update <extension>` to review and apply one.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.CheckUpdates(cmd.Context(), &extensionsv1.CheckUpdatesRequest{})
			if err != nil {
				return err
			}
			if e := response.GetError(); e != "" {
				c.Warning(strs.Full(e) + " Extensions from other sources were still checked.")
			}
			if len(response.GetUpdates()) == 0 {
				c.Say("All extensions are up to date.")
				return nil
			}
			var rows [][]string
			for _, found := range response.GetUpdates() {
				available, checked := found.GetAvailable(), ""
				if at := available.GetChecked(); at != nil {
					checked = strs.When(at.AsTime())
				}
				rows = append(rows, []string{found.GetName(), available.GetFrom(), available.GetTo(), checked})
			}
			c.Table([]string{"Extension", "From", "To", "Checked"}, rows)
			c.Blank()
			c.Say("Run icebath extensions update <extension> to apply an update.")
			return nil
		},
	}
}

func update(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	var yes, anyway bool
	command := &cobra.Command{
		Use:   "update <extension>",
		Short: "Review and apply an extension update",
		Long: "Fetches the latest version from the extension's source, displays updated metadata and permissions, and replaces the " +
			"installed files after confirmation. Dangerous scan findings abort unless --anyway is passed.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// An empty profile tells the server to infer the active profile from the calling client window.
			const profile = ""
			r, err := service.Update(cmd.Context(), &extensionsv1.UpdateRequest{Profile: profile, Name: args[0]})
			if err != nil {
				return err
			}
			return put(cli.NewConsole(cmd), service, profile, r, yes, anyway)
		},
	}
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Update without confirmation prompt")
	command.Flags().BoolVar(&anyway, "anyway", false, "Update even if the scan reports dangerous findings")
	return command
}

// turn returns a command to enable or disable an extension based on on.
func turn(service extensionsv1connect.ExtensionServiceClient, on bool) *cobra.Command {
	use, short := "off <extension>", "Turn an extension off for the profile"
	if on {
		use, short = "on <extension>", "Turn an extension on for the profile"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			_, e, err := find(cmd, service, args[0])
			if err != nil {
				return err
			}
			if e == nil {
				return c.Fail("Extension " + args[0] + " not found.")
			}
			if _, err := service.Turn(cmd.Context(), &extensionsv1.TurnRequest{Name: args[0], On: on}); err != nil {
				return err
			}
			if on {
				c.Success(e.GetTitle() + " enabled. Active sessions pick up its additions on the next reply.")
			} else {
				c.Success(e.GetTitle() + " disabled. Active sessions will stop using its additions.")
			}
			return nil
		},
	}
}

func remove(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	var purge, yes bool
	command := &cobra.Command{
		Use:   "remove <extension>",
		Short: "Remove an extension from the profile",
		Long: "Removes the extension and all capabilities it provides from the profile. Settings and stored files are preserved for " +
			"reinstallation unless --purge is passed.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			_, e, err := find(cmd, service, args[0])
			if err != nil {
				return err
			}
			if e == nil {
				return c.Fail("Extension " + args[0] + " not found.")
			}
			question := "Remove " + e.GetTitle() + " and all capabilities it provides?"
			if purge {
				question = "Remove " + e.GetTitle() + ", including its settings and stored files?"
			}
			if !yes && !c.Confirm(question, false) {
				c.Say("Nothing changed.")
				return cli.Exit(1)
			}
			if _, err := service.Remove(cmd.Context(), &extensionsv1.RemoveRequest{Name: args[0],
				Purge: purge}); err != nil {
				return err
			}
			c.Success("Removed " + e.GetTitle() + ".")
			return nil
		},
	}
	command.Flags().BoolVar(&purge, "purge", false, "Also delete extension settings and stored data")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Remove without confirmation prompt")
	return command
}

func verify(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "verify <extension>",
		Short: "Compare extension files with the installed version",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Verify(cmd.Context(), &extensionsv1.VerifyRequest{Name: args[0]})
			if err != nil {
				return err
			}
			if !response.GetOk() {
				return c.Fail(args[0] + ": " + strs.Full(response.GetReason()) + " Update it to reinstall its files.")
			}
			c.Success(args[0] + " files match the installed version.")
			return nil
		},
	}
}

func restart(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "restart <extension>",
		Short: "Restart an extension",
		Long:  "Stops the extension process, clears recent crash counters, and starts it immediately.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if _, err := service.Restart(cmd.Context(), &extensionsv1.RestartRequest{Name: args[0]}); err != nil {
				return err
			}
			c.Success("Restarted " + args[0] + ".")
			return nil
		},
	}
}

// shows returns the display placement label for a widget.
func shows(spec *protocolv1.Widget) string {
	if spec.GetMode() == protocolv1.Mode_MODE_MODAL {
		return "Modal overlay"
	}
	return "Side panel"
}

func widgets(service extensionsv1connect.WidgetServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "widgets",
		Short: "List built-in and extension widgets",
		Long: "Lists built-in widgets (under extension name icebath) and widgets from enabled extensions, including each slash command, " +
			"widget key, and display placement.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.List(cmd.Context(), &extensionsv1.WidgetsRequest{})
			if err != nil {
				return err
			}
			if len(response.GetWidgets()) == 0 {
				c.Say("No widgets registered by built-in or enabled extensions.")
				return nil
			}
			var rows [][]string
			for _, w := range response.GetWidgets() {
				spec := w.GetSpec()
				rows = append(rows, []string{w.GetExtension(), "/" + spec.GetId(), w.GetKey(), shows(spec), plain(spec.GetHelp())})
			}
			c.Table([]string{"Extension", "Command", "Key", "Shows", "Description"}, rows)
			return nil
		},
	}
}

func widget(service extensionsv1connect.WidgetServiceClient) *cobra.Command {
	var cols, rows int
	var keys []string
	command := &cobra.Command{
		Use:   "widget <extension> <key> [argument]",
		Short: "Draw a widget once",
		Long: "Opens an extension widget by key and optional argument, sends any keys specified by --keys in sequence, triggers one " +
			"tick if auto-refreshing, and prints the rendered lines.",
		Example: "  icebath extensions widget clock clock\n  icebath extensions widget notes notes --keys down,enter",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			// An empty profile tells the server to infer the active profile from the calling client window.
			const profile = ""
			ctx, extension, key := cmd.Context(), args[0], args[1]
			listed, err := service.List(ctx, &extensionsv1.WidgetsRequest{Profile: profile})
			if err != nil {
				return err
			}
			var spec *protocolv1.Widget
			for _, w := range listed.GetWidgets() {
				if w.GetExtension() == extension && w.GetKey() == key {
					spec = w.GetSpec()
				}
			}
			if spec == nil {
				return c.Fail(extension + " has no widget " + key + ". Run icebath extensions widgets to list them.")
			}
			opened, err := service.Open(ctx, &extensionsv1.OpenWidgetRequest{Profile: profile, Extension: extension, Id: key,
				Argument: strings.Join(args[2:], " ")})
			if err != nil {
				return err
			}
			state := opened.GetState()
			for _, name := range keys {
				if !state.GetOpen() {
					break
				}
				pressed := &protocolv1.Key{Name: strings.TrimSpace(name)}
				if len([]rune(pressed.GetName())) == 1 {
					pressed.Text = pressed.GetName()
				}
				answer, err := service.Press(ctx, &extensionsv1.PressWidgetRequest{Profile: profile, Extension: extension, Id: key,
					State: state.GetState(), Key: pressed})
				if err != nil {
					return err
				}
				state = answer.GetState()
			}
			if state.GetOpen() && spec.GetTick() {
				ticked, err := service.Tick(ctx, &extensionsv1.TickWidgetRequest{Profile: profile, Extension: extension, Id: key,
					State: state.GetState()})
				if err != nil {
					return err
				}
				state = ticked.GetState()
			}
			if !state.GetOpen() {
				if usage := plain(spec.GetUsage()); usage != "" {
					c.Say("Usage: " + usage)
				}
				return nil
			}
			drawn, err := service.Render(ctx, &extensionsv1.RenderWidgetRequest{Profile: profile, Extension: extension, Id: key,
				State: state.GetState(), Cols: int32(cols), Rows: int32(rows)})
			if err != nil {
				return err
			}
			for _, line := range drawn.GetView().GetLines() {
				var b strings.Builder
				for _, span := range line.GetSpans() {
					b.WriteString(plain(span.GetText()))
				}
				c.Say(b.String())
			}
			return nil
		},
	}
	command.Flags().IntVar(&cols, "cols", 60, "Width in columns")
	command.Flags().IntVar(&rows, "rows", 20, "Height in rows")
	command.Flags().StringSliceVar(&keys, "keys", nil, "Comma-separated key names to send before rendering (for example: up, enter, q)")
	return command
}

func styles(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "styles",
		Short: "List extension styles",
		Long:  "Lists color themes from enabled extensions registered with the app.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Skins(cmd.Context(), &extensionsv1.SkinsRequest{})
			if err != nil {
				return err
			}
			if len(response.GetSkins()) == 0 {
				c.Say("No styles registered by enabled extensions.")
				return nil
			}
			var rows [][]string
			for _, style := range response.GetSkins() {
				rows = append(rows, []string{style.GetName(), style.GetExtension()})
			}
			c.Table([]string{"Style", "Extension"}, rows)
			return nil
		},
	}
}

func watch(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "watch",
		Short: "Watch extension status changes",
		Long: "Lists installed extensions, then streams status changes (enabled, disabled, started, stopped, failing, installed, " +
			"updated, or removed) until canceled.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			stream, err := service.Watch(cmd.Context(), &extensionsv1.WatchRequest{})
			if err != nil {
				return err
			}
			defer stream.Close()
			// Last printed status label per extension name.
			said := map[string]string{}
			first := true
			for {
				response, err := stream.Receive()
				if err != nil {
					if cmd.Context().Err() != nil {
						return nil
					}
					return c.Fail("Connection to icebath closed; watch stopped.")
				}
				now := map[string]string{}
				for _, e := range response.GetExtensions() {
					now[e.GetName()] = painted(c, e, response.GetSafe())
				}
				at := c.Paint(time.Now().Format("15:04:05"), cli.Dim)
				for _, e := range response.GetExtensions() {
					stands := now[e.GetName()]
					switch was, known := said[e.GetName()]; {
					case first:
						c.Say(at + "  " + e.GetTitle() + "  " + stands)
					case !known:
						c.Say(at + "  " + e.GetTitle() + "  installed, " + stands)
					case was != stands:
						c.Say(at + "  " + e.GetTitle() + "  " + stands)
					}
				}
				for name := range said {
					if _, kept := now[name]; !kept {
						c.Say(at + "  " + name + "  removed")
					}
				}
				if first && len(now) == 0 {
					c.Say(at + "  No extensions installed.")
				}
				said, first = now, false
			}
		},
	}
}
