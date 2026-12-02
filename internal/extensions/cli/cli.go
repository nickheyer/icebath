// The extensions from the command line: those the profile installed with how each stands, one in full, the catalog, installing one after
// its review, looking for and putting in updates, turning one on or off, checking its files, starting it again, removing it, the widgets
// and styles they bring, one widget drawn once, and how they stand as it changes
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
	picked "github.com/nickheyer/icebath/v2/internal/profile"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1/extensionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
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
			"the catalog, GitHub, a git address or a folder, after a review of what it may do. With no subcommand, extensions lists " +
			"those the profile installed with how each stands.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, service) },
	}
	root.AddCommand(&cobra.Command{Use: "list", Short: "List the extensions of the profile and how each stands", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return list(cmd, service) }},
		show(service), catalog(service), install(service), updates(service), update(service), turn(service, true), turn(service, false),
		remove(service), verify(service), restart(service), widgets(service), widget(service), styles(service), watch(service))
	return []*cobra.Command{root}
}

// Word of how an extension stands in the color of its tone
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

// Where an extension came from, as a column says it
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

// Text an extension gave, such as a widget's lines, on one line with no escape sequence or control character of the terminal left in it
func plain(text string) string {
	return strs.Line(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, ansi.Strip(text)))
}

// The extensions of the profile, the one with the name among them, nil when it has none such
func find(cmd *cobra.Command, service extensionsv1connect.ExtensionServiceClient, name string) (*extensionsv1.ListResponse,
	*extensionsv1.Extension, error) {
	response, err := service.List(cmd.Context(), &extensionsv1.ListRequest{Profile: picked.Picked(cmd.Context())})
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

// Prints the extensions of the profile with how each stands
func list(cmd *cobra.Command, service extensionsv1connect.ExtensionServiceClient) error {
	response, err := service.List(cmd.Context(), &extensionsv1.ListRequest{Profile: picked.Picked(cmd.Context())})
	if err != nil {
		return err
	}
	c := cli.NewConsole(cmd)
	if response.GetSafe() {
		c.Warning("Safe mode is on, so no extension loads.")
	}
	if len(response.GetExtensions()) == 0 {
		c.Say("The profile has no extensions yet. Find one with icebath extensions catalog, and install it with icebath extensions install.")
		return nil
	}
	var rows [][]string
	for _, e := range response.GetExtensions() {
		rows = append(rows, []string{e.GetName(), e.GetVersion(), painted(c, e, response.GetSafe()), origin(e)})
	}
	c.Table([]string{"Extension", "Version", "State", "From"}, rows)
	return nil
}

// Label of what an extension adds of one kind, as many as there are
func kindLabel(noun string, n int) string {
	if n == 1 {
		return strs.Capital(noun)
	}
	return strs.Capital(strs.Plural(noun))
}

func show(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "show <extension>",
		Short: "Show one extension in full",
		Long: "Shows what the extension is, how it stands and why when it can't run, what it adds, such as its tools, commands, widgets and " +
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
				add("Runs", "As a program of this computer")
			case extensions.Wasm:
				add("Runs", "As WebAssembly inside icebath")
			}
			from := origin(e)
			if commit := e.GetCommit(); commit != "" {
				from += " at " + extensions.Short(commit)
			}
			add("From", from)
			if at := e.GetInstalled(); at != nil {
				add("Installed", render.When(at.AsTime()))
			}
			if at := e.GetUpdated(); at != nil {
				add("Updated", render.When(at.AsTime()))
			}
			if available := e.GetUpdate(); available != nil {
				add("Update", "Ready, to "+extensions.Short(available.GetTo()))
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
		Short: "List what the catalog offers the profile",
		Long: "Lists the extensions of the catalog by tier and name, with whether the profile installed each and why one can't be installed " +
			"here, and the extensions the catalog pulled that the profile has. The catalog is read once a day unless --fresh is given.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Catalog(cmd.Context(), &extensionsv1.CatalogRequest{Profile: picked.Picked(cmd.Context()), Fresh: fresh})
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
		Short: "Install an extension after a review of what it may do",
		Long: "Fetches the extension a name of the catalog, owner/repo, a git address or the whole path of a folder names, shows what it is " +
			"and may do, and installs it once you agree, asking for the values it needs. #folder picks a folder of a repository, and @ref " +
			"or --ref a branch or tag. Something dangerous the scan finds stops it unless --anyway is given.",
		Example: "  icebath extensions install clock\n  icebath extensions install owner/repo#extensions/clock --ref v1.0",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			profile := picked.Picked(cmd.Context())
			r, err := service.Inspect(cmd.Context(), &extensionsv1.InspectRequest{Profile: profile, Source: args[0], Ref: ref})
			if err != nil {
				return err
			}
			return put(cli.NewConsole(cmd), service, profile, r, yes, anyway)
		},
	}
	command.Flags().StringVar(&ref, "ref", "", "Branch or tag of a repository to fetch, in place of an @ref the source names")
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
		from = strings.TrimSpace(from + " at " + extensions.Short(commit))
	}
	if r.GetSource() == extensions.FromCatalog && from != "" {
		from = "The catalog, " + from
	}
	add("From", from)
	if r.GetReplaces() {
		add("Replaces", cmp.Or(r.GetReplacedVersion(), "The one installed"))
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

// Shows a review, then installs what it fetched once the person agrees, the values it needs asked first; the review is let go of when
// they don't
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
		told = named + " is installed. It stays off, as it was."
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
		Short: "Look for newer files of every extension",
		Long: "Asks the source of each extension of the profile for newer files and lists the updates found, what each goes from and to. " +
			"icebath extensions update puts one in after its review.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.CheckUpdates(cmd.Context(), &extensionsv1.CheckUpdatesRequest{Profile: picked.Picked(cmd.Context())})
			if err != nil {
				return err
			}
			if e := response.GetError(); e != "" {
				c.Warning(strs.Full(e) + " The extensions of other sources were checked anyway.")
			}
			if len(response.GetUpdates()) == 0 {
				c.Say("Every extension is up to date.")
				return nil
			}
			var rows [][]string
			for _, found := range response.GetUpdates() {
				available, checked := found.GetAvailable(), ""
				if at := available.GetChecked(); at != nil {
					checked = render.When(at.AsTime())
				}
				rows = append(rows, []string{found.GetName(), extensions.Short(available.GetFrom()), extensions.Short(available.GetTo()), checked})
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
		Short: "Fetch an extension again from its source and put the new files in after their review",
		Long: "Fetches the extension again from where it came from, shows what it is and may do now, and puts the new files in place of " +
			"those installed once you agree. Something dangerous the scan finds stops it unless --anyway is given.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			profile := picked.Picked(cmd.Context())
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
			if _, err := service.Turn(cmd.Context(), &extensionsv1.TurnRequest{Profile: picked.Picked(cmd.Context()), Name: args[0], On: on}); err != nil {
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
		Long: "Removes the extension and what it adds from the profile. Its settings and the files it kept stay, so installing it again " +
			"finds them as they were, unless --purge is given.",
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
			question := "Remove " + e.GetTitle() + "? What it adds goes with it."
			if purge {
				question = "Remove " + e.GetTitle() + " with its settings and the files it kept?"
			}
			if !yes && !c.Confirm(question, false) {
				c.Say("Nothing changed.")
				return cli.Exit(1)
			}
			if _, err := service.Remove(cmd.Context(), &extensionsv1.RemoveRequest{Profile: picked.Picked(cmd.Context()), Name: args[0],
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
		Short: "Check an extension's files against those it was installed with",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Verify(cmd.Context(), &extensionsv1.VerifyRequest{Profile: picked.Picked(cmd.Context()), Name: args[0]})
			if err != nil {
				return err
			}
			if !response.GetOk() {
				return c.Fail(args[0] + ": " + strs.Full(response.GetReason()) + " Update it to install its files again.")
			}
			c.Success(args[0] + " has the files it was installed with.")
			return nil
		},
	}
}

func restart(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "restart <extension>",
		Short: "Stop an extension's code and start it again",
		Long:  "Stops the extension's code and starts it again at once, its failures of late forgotten.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			if _, err := service.Restart(cmd.Context(), &extensionsv1.RestartRequest{Profile: picked.Picked(cmd.Context()), Name: args[0]}); err != nil {
				return err
			}
			c.Success(args[0] + " started again.")
			return nil
		},
	}
}

// Words of where a widget shows
func shows(spec *protocolv1.Widget) string {
	if spec.GetMode() == protocolv1.Mode_MODE_MODAL {
		return "Over the windows"
	}
	return "Beside the chat"
}

func widgets(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "widgets",
		Short: "List the widgets icebath and the extensions of the profile bring",
		Long: "Lists the widgets icebath brings itself, under the extension name icebath, and those of the extensions that are on, each " +
			"with the slash command that opens it in the app, the key icebath extensions widget draws it by, and where it shows.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Widgets(cmd.Context(), &extensionsv1.WidgetsRequest{Profile: picked.Picked(cmd.Context())})
			if err != nil {
				return err
			}
			if len(response.GetWidgets()) == 0 {
				c.Say("The extensions of the profile bring no widgets.")
				return nil
			}
			var rows [][]string
			for _, w := range response.GetWidgets() {
				spec := w.GetSpec()
				rows = append(rows, []string{w.GetExtension(), "/" + spec.GetId(), w.GetKey(), shows(spec), plain(spec.GetHelp())})
			}
			c.Table([]string{"Extension", "Command", "Key", "Shows", "What it is"}, rows)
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
		Long: "Opens the widget of the extension the key names, as its command does in the app with the argument, hands it the keys --keys " +
			"names in turn, refreshes it once when it refreshes on its own, and prints its lines at the size given.",
		Example: "  icebath extensions widget clock clock\n  icebath extensions widget notes notes --keys down,enter",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := cli.NewConsole(cmd)
			ctx, profile, extension, key := cmd.Context(), picked.Picked(cmd.Context()), args[0], args[1]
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
				return c.Fail(extension + " brings no widget " + key + ". icebath extensions widgets lists those there are.")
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
	command.Flags().StringSliceVar(&keys, "keys", nil, "Keys to hand it in turn before it is drawn, by name such as up, enter or q")
	return command
}

func styles(service extensionsv1connect.ExtensionServiceClient) *cobra.Command {
	return &cobra.Command{
		Use:   "styles",
		Short: "List the styles the extensions of the profile bring",
		Long:  "Lists the color themes of the extensions that are on, which the app offers among its styles.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			response, err := service.Skins(cmd.Context(), &extensionsv1.SkinsRequest{Profile: picked.Picked(cmd.Context())})
			if err != nil {
				return err
			}
			if len(response.GetSkins()) == 0 {
				c.Say("The extensions of the profile bring no styles.")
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
		Short: "Follow how the extensions of the profile stand as it changes",
		Long: "Lists the extensions of the profile, then says each change as it happens, such as one turned on or off, started, stopped " +
			"or failing, installed, updated or removed, until you stop it.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c := cli.NewConsole(cmd)
			stream, err := service.Watch(cmd.Context(), &extensionsv1.WatchRequest{Profile: picked.Picked(cmd.Context())})
			if err != nil {
				return err
			}
			defer stream.Close()
			// How each extension stood as last said, by name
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
