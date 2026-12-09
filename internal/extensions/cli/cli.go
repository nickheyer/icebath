// The extensions commands: the installed extensions in the profile and their states, the details for one extension, the catalog, install
// after review, update checks and reviewed updates, turning an extension on or off, file checks, restarts, removal, the widgets and styles
// that extensions add, a single widget drawing, and a live watch on extension states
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
	root := &cobra.Command{
		Use:     "extensions",
		GroupID: cli.GroupAbilities,
		Short:   "Find, install and manage extensions",
		Long: "Extensions add tools, commands, hooks, skills, widgets, styles and scheduled jobs. Each profile installs its own, from " +
			"the catalog, GitHub, a git address or a folder, after you review its permissions. With no subcommand, extensions lists " +
			"the profile's installed extensions and their status.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, service) },
	}
	root.AddCommand(&cobra.Command{Use: "list", Short: "List this profile's extensions and their status", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, service) }},
		show(service), catalog(service), install(service), updates(service), update(service), turn(service, true), turn(service, false),
		remove(service), verify(service), restart(service), widgets(service), widget(service), styles(service), watch(service))
	return []*cobra.Command{root}
}

// painted returns the extension state word in the color for its tone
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

// origin returns the extension source for a table column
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
	return "By hand"
}

// plain puts text that an extension gave, such as widget lines, on one line and removes every terminal escape sequence and control
// character
func plain(text string) string {
	return strs.Line(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.Strip(text)))
}

// find returns the profile extensions and the extension with the given name, or a nil extension when the profile has no extension with
// that name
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

// list prints the profile extensions and the state for each extension
func list(cmd *cobra.Command, service extensionsv1connect.ExtensionServiceClient) error {
	response, err := service.List(cmd.Context(), &extensionsv1.ListRequest{})
	if err != nil {
		return err
	}
	c := cli.NewConsole(cmd)
	if response.GetSafe() {
		c.Warning("Safe mode is on, so no extension loads.")
	}
	if len(response.GetExtensions()) == 0 {
		c.Say("No extensions yet.")
		return nil
	}
	var rows [][]string
	for _, e := range response.GetExtensions() {
		rows = append(rows, []string{e.GetName(), e.GetVersion(), painted(c, e, response.GetSafe()), origin(e)})
	}
	c.Table([]string{"Extension", "Version", "State", "From"}, rows)
	return nil
}

// kindLabel returns the label for one kind that an extension adds, singular for a single item and plural otherwise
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
		Long: "Shows the extension's description, its status and why it can't run, what it adds, such as tools, commands, widgets and " +
			"scheduled jobs, what it may do, the variables it still needs, and where it came from.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			response, e, err := find(cmd, service, args[0])
			if err != nil {
				return err
			}
			if e == nil {
				return c.Fail("No extension is called " + args[0] + ".")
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
				add("Runs", "As a program on this computer")
			case extensions.Wasm:
				add("Runs", "As WebAssembly inside icebath")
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
				add("Update", "Ready, to "+available.GetTo())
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
		Long: "Lists catalog extensions by tier and name. Each shows if the profile has it installed, or why it can't be installed " +
			"here, and the extensions the catalog pulled that the profile has. The catalog is read once a day unless --fresh is given.",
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
				c.Say("The catalog offers nothing.")
				return nil
			}
			var rows [][]string
			for _, entry := range response.GetEntries() {
				stands := ""
				switch {
				case entry.GetInstalled():
					stands = c.Paint("Installed", cli.Green)
				case entry.GetProblem() != "":
					stands = c.Paint("Can't install. "+strs.Full(entry.GetProblem()), cli.Red)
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
				c.Warning(pulled.GetName() + " was pulled from the catalog" + when + ". " + strs.Full(pulled.GetReason()))
			}
			return nil
		},
	}
	command.Flags().BoolVar(&fresh, "fresh", false, "Read the catalog again rather than the copy kept for a day")
	return command
}

func install(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	var ref string
	var yes, anyway bool
	command := &cobra.Command{
		Use:   "install <source>",
		Short: "Review permissions and install an extension",
		Long: "Fetches an extension by catalog name, owner/repo, git address or absolute folder path. It shows the extension's description " +
			"and permissions, then installs it once you agree and asks for the values it needs. #folder picks a folder in a repository, and @ref " +
			"or --ref a branch or tag. Something dangerous the scan finds stops it unless --anyway is given.",
		Example: "  icebath extensions install clock\n  icebath extensions install owner/repo#extensions/clock --ref v1.0",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// An empty profile makes the server answer with the profile for the window that sent the command
			const profile = ""
			r, err := service.Inspect(cmd.Context(), &extensionsv1.InspectRequest{Profile: profile, Source: args[0], Ref: ref})
			if err != nil {
				return err
			}
			return put(cli.NewConsole(cmd), service, profile, r, yes, anyway)
		},
	}
	command.Flags().StringVar(&ref, "ref", "", "Branch or tag to fetch, overriding an @ref in the source")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Install without asking first")
	command.Flags().BoolVar(&anyway, "anyway", false, "Install even though the scan found something dangerous")
	return command
}

// Prints what a fetched extension is and may do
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
		from = "The catalog, " + from
	}
	add("From", from)
	if r.GetReplaces() {
		add("Replaces", cmp.Or(r.GetReplacedVersion(), "The installed version"))
	}
	for i, grant := range r.GetGrants() {
		label := ""
		if i == 0 {
			label = "May"
		}
		pairs = append(pairs, [2]string{label, grant})
	}
	if r.GetWidened() {
		add("Changed", c.Paint("It asks for more than the version you have", cli.Yellow))
	}
	if r.GetBuilds() {
		add("Builds", "Go source, built with your Go as it installs")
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

// put shows a review and, once the user agrees, asks for the values the extension needs and installs the fetched extension. A dangerous
// scan result without anyway, or a declined review, cancels the review.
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
		return c.Fail("The scan found something dangerous in " + r.GetTitle() + ", so nothing was installed. Give --anyway only when you " +
			"trust where it comes from.")
	}
	if !yes && !c.Confirm(verb+" "+r.GetTitle()+"?", false) {
		letGo()
		c.Say("Nothing was installed.")
		return cli.Exit(1)
	}
	values := map[string]string{}
	if missing := r.GetMissing(); len(missing) > 0 && c.Interactive() {
		c.Say("Values it needs, kept in your keys file. Leave one empty to set it later.")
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
	told := named + " is installed and on."
	switch {
	case r.GetReplaces() && e.GetVersion() != "":
		told = e.GetTitle() + " is updated to " + e.GetVersion() + "."
	case r.GetReplaces():
		told = e.GetTitle() + " is updated."
	case !e.GetOn():
		told = named + " is installed. It is still off."
	}
	c.Success(told)
	if missing := e.GetMissing(); len(missing) > 0 {
		c.Warning("It still needs " + strs.And(missing) + " set in your keys file.")
	}
	return nil
}

func updates(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "updates",
		Short: "Check for extension updates",
		Long: "Checks each extension's source for newer files and lists the updates found with their old and new versions. " +
			"icebath extensions update puts one in after its review.",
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
				c.Say("Every extension is up to date.")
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
			c.Say("Put one in with icebath extensions update <extension>.")
			return nil
		},
	}
}

func update(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	var yes, anyway bool
	command := &cobra.Command{
		Use:   "update <extension>",
		Short: "Review and apply an extension update",
		Long: "Fetches the extension again from where it came from, shows what it is and may do now, and puts the new files in place of " +
			"those installed once you agree. Something dangerous the scan finds stops it unless --anyway is given.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// An empty profile makes the server answer with the profile for the window that sent the command
			const profile = ""
			r, err := service.Update(cmd.Context(), &extensionsv1.UpdateRequest{Profile: profile, Name: args[0]})
			if err != nil {
				return err
			}
			return put(cli.NewConsole(cmd), service, profile, r, yes, anyway)
		},
	}
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Update without asking first")
	command.Flags().BoolVar(&anyway, "anyway", false, "Update even though the scan found something dangerous")
	return command
}

// A command that turns an extension on or off, by on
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
				return c.Fail("No extension is called " + args[0] + ".")
			}
			if _, err := service.Turn(cmd.Context(), &extensionsv1.TurnRequest{Name: args[0], On: on}); err != nil {
				return err
			}
			if on {
				c.Success(e.GetTitle() + " is on. Sessions get what it adds from their next reply.")
			} else {
				c.Success(e.GetTitle() + " is off. Sessions go without what it adds from now on.")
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
		Long: "Removes the extension and everything it adds from the profile. Its settings and data files stay for a later reinstall " +
			"unless --purge is given.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			_, e, err := find(cmd, service, args[0])
			if err != nil {
				return err
			}
			if e == nil {
				return c.Fail("No extension is called " + args[0] + ".")
			}
			question := "Remove " + e.GetTitle() + "? Everything it adds is removed too."
			if purge {
				question = "Remove " + e.GetTitle() + " with its settings and the files it kept?"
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
	command.Flags().BoolVar(&purge, "purge", false, "Delete its settings and the files it kept too")
	command.Flags().BoolVarP(&yes, "yes", "y", false, "Remove it without asking first")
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
				return c.Fail(args[0] + ": " + strs.Full(response.GetReason()) + " Update it to install its files again.")
			}
			c.Success(args[0] + " matches its installed files.")
			return nil
		},
	}
}

func restart(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "restart <extension>",
		Short: "Restart an extension",
		Long:  "Stops the extension's code, clears its recent failures and starts it again at once.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if _, err := service.Restart(cmd.Context(), &extensionsv1.RestartRequest{Name: args[0]}); err != nil {
				return err
			}
			c.Success(args[0] + " started again.")
			return nil
		},
	}
}

// shows returns the words for where a widget shows
func shows(spec *protocolv1.Widget) string {
	if spec.GetMode() == protocolv1.Mode_MODE_MODAL {
		return "Over the windows"
	}
	return "Beside the window"
}

func widgets(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "widgets",
		Short: "List built-in and extension widgets",
		Long: "Lists icebath's built-in widgets, under the extension name icebath, and widgets from enabled extensions, each " +
			"with the slash command that opens it in the app, the key that icebath extensions widget takes, and where it shows.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Widgets(cmd.Context(), &extensionsv1.WidgetsRequest{})
			if err != nil {
				return err
			}
			if len(response.GetWidgets()) == 0 {
				c.Say("The profile's extensions have no widgets.")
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

func widget(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	var cols, rows int
	var keys []string
	command := &cobra.Command{
		Use:   "widget <extension> <key> [argument]",
		Short: "Draw a widget once",
		Long: "Opens an extension widget by key with the argument, the way its app command does, sends it the keys that --keys " +
			"names in turn, refreshes it once when it refreshes on its own, and prints its lines at the size given.",
		Example: "  icebath extensions widget clock clock\n  icebath extensions widget notes notes --keys down,enter",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			// An empty profile makes the server answer with the profile for the window that sent the command
			const profile = ""
			ctx, extension, key := cmd.Context(), args[0], args[1]
			listed, err := service.Widgets(ctx, &extensionsv1.WidgetsRequest{Profile: profile})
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
			opened, err := service.OpenWidget(ctx, &extensionsv1.OpenWidgetRequest{Profile: profile, Extension: extension, Id: key,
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
				answer, err := service.PressWidget(ctx, &extensionsv1.PressWidgetRequest{Profile: profile, Extension: extension, Id: key,
					State: state.GetState(), Key: pressed})
				if err != nil {
					return err
				}
				state = answer.GetState()
			}
			if state.GetOpen() && spec.GetTick() {
				ticked, err := service.TickWidget(ctx, &extensionsv1.TickWidgetRequest{Profile: profile, Extension: extension, Id: key,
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
			drawn, err := service.RenderWidget(ctx, &extensionsv1.RenderWidgetRequest{Profile: profile, Extension: extension, Id: key,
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
	command.Flags().IntVar(&cols, "cols", 60, "Columns to draw it in")
	command.Flags().IntVar(&rows, "rows", 20, "Rows to draw it in")
	command.Flags().StringSliceVar(&keys, "keys", nil, "Keys to send in order before drawing, by name such as up, enter or q")
	return command
}

func styles(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "styles",
		Short: "List extension styles",
		Long:  "Lists color themes from enabled extensions. The app offers them among its styles.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Skins(cmd.Context(), &extensionsv1.SkinsRequest{})
			if err != nil {
				return err
			}
			if len(response.GetSkins()) == 0 {
				c.Say("The profile's extensions have no styles.")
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
		Long: "Lists the profile's extensions, then prints each change as it happens, such as an extension turned on or off, started, stopped " +
			"or failing, installed, updated or removed, until you stop it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			stream, err := service.Watch(cmd.Context(), &extensionsv1.WatchRequest{})
			if err != nil {
				return err
			}
			defer stream.Close()
			// The last printed state for each extension, by name
			said := map[string]string{}
			first := true
			for {
				response, err := stream.Receive()
				if err != nil {
					if cmd.Context().Err() != nil {
						return nil
					}
					return c.Fail("icebath stopped answering, so the watch ended.")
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
					c.Say(at + "  The profile has no extensions yet.")
				}
				said, first = now, false
			}
		},
	}
}
