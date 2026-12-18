package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"connectrpc.com/connect/v2"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/pkg/lang"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Command groups in root help output, ordered most used first. Ungrouped commands appear under Other commands.
const (
	GroupSessions  = "sessions"
	GroupModels    = "models"
	GroupAbilities = "abilities"
	GroupSafety    = "safety"
	GroupSecrets   = "secrets"
	GroupApp       = "app"
	GroupMore      = "more"
)

// Inert is the annotation for a command that only shows its help or refuses, so running it activates nothing.
const Inert = "inert"

// newGroups allocates fresh command group headings in root help order so localization does not mutate shared state.
func newGroups() []*cobra.Group {
	return []*cobra.Group{
		{ID: GroupSessions, Title: "Sessions:"},
		{ID: GroupModels, Title: "Models:"},
		{ID: GroupAbilities, Title: "Abilities:"},
		{ID: GroupSafety, Title: "Safety:"},
		{ID: GroupSecrets, Title: "Keys and passwords:"},
		{ID: GroupApp, Title: "This app:"},
		{ID: GroupMore, Title: "More:"},
	}
}

const about = `icebath runs AI agents in your terminal. Each session is a window, and windows sit side by side.

  icebath                  Open the app on a new session
  icebath -c [title]       Open this terminal's last session, the newest session,
                           or the session matching this title
  icebath -r <session>     Open the session with this id or title
  icebath chat -q <text>   Send the agent one message and print the reply
  icebath -z <text>        Send one message and print only the final reply
  icebath server           Run icebath as a server that apps connect to
  icebath <command>        Run one command and exit

Pass -p NAME before any command to use that profile, and --yolo to run commands without asking. With -c or -r, add --no-restore-cwd to stay in the current directory.`

// Help template: command description wrapped to terminal width, followed by usage.
const helpTemplate = `{{with (or .Long .Short)}}{{wrapped . | trimTrailingWhitespaces}}

{{end}}{{if or .Runnable .HasSubCommands}}{{.UsageString}}{{end}}`

// Usage template in Cobra layout with flags wrapped to terminal width.
const usageTemplate = `Usage:{{if .Runnable}}
  {{.UseLine}}{{end}}{{if .HasAvailableSubCommands}}
  {{.CommandPath}} [command]{{end}}{{if gt (len .Aliases) 0}}

Aliases:
  {{.NameAndAliases}}{{end}}{{if .HasExample}}

Examples:
{{.Example}}{{end}}{{if .HasAvailableSubCommands}}{{$cmds := .Commands}}{{if eq (len .Groups) 0}}

Commands:{{range $cmds}}{{if (or .IsAvailableCommand (eq .Name "help"))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{else}}{{range $group := .Groups}}

{{.Title}}{{range $cmds}}{{if (and (eq .GroupID $group.ID) (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{if not .AllChildCommandsHaveGroup}}

Other commands:{{range $cmds}}{{if (and (eq .GroupID "") (or .IsAvailableCommand (eq .Name "help")))}}
  {{rpad .Name .NamePadding }} {{.Short}}{{end}}{{end}}{{end}}{{end}}{{end}}{{if .HasAvailableLocalFlags}}

Flags:
{{.LocalFlags.FlagUsagesWrapped columns | trimTrailingWhitespaces}}{{end}}{{if .HasAvailableInheritedFlags}}

Global flags:
{{.InheritedFlags.FlagUsagesWrapped columns | trimTrailingWhitespaces}}{{end}}{{if .HasHelpSubCommands}}

More help topics:{{range .Commands}}{{if .IsAdditionalHelpTopicCommand}}
  {{rpad .CommandPath .CommandPathPadding}} {{.Short}}{{end}}{{end}}{{end}}{{if .HasAvailableSubCommands}}

Run {{.CommandPath}} [command] --help for details.{{end}}
`

// templateFuncs registers the functions helpTemplate and usageTemplate call with cobra, once per process.
var templateFuncs sync.Once

type Registrant interface {
	Commands(conn *connect.Client) []*cobra.Command
}

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Commands(conn *connect.Client) []*cobra.Command {
	var commands []*cobra.Command
	for _, registrant := range r.registrants {
		commands = append(commands, registrant.Commands(conn)...)
	}
	return commands
}

type CLI struct {
	Registry
	// App launch flags shown in root help and flags passed ahead of the command.
	launch []launch.Flag
	given  launch.Given
	// Runs this process's services until ctx is canceled, for icebath server.
	serve func(ctx context.Context) error
	// Optional markdown renderer for commands, or nil for plain text.
	markdown Markdown
	// Runs, before any command that does work runs, the work this process needs only when it runs a command.
	activate func()
}

func New() *CLI {
	return &CLI{}
}

// Launch registers app launch flags for root help and stores flags parsed ahead of the command.
func (c *CLI) Launch(flags []launch.Flag, given launch.Given) {
	c.launch, c.given = flags, given
}

// Serve registers the server handler for icebath server.
func (c *CLI) Serve(serve func(ctx context.Context) error) {
	c.serve = serve
}

// Activating registers what runs before a command that does work runs. Help, shell completion, a refused command and a command marked
// Inert never run it.
func (c *CLI) Activating(activate func()) {
	c.activate = activate
}

type ownServerKey struct{}

// WithOwnServer marks ctx as running against an in-process server that exits with the command.
func WithOwnServer(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownServerKey{}, true)
}

// OwnServer reports whether the command runs against an in-process server scoped to the command.
func OwnServer(ctx context.Context) bool {
	own, _ := ctx.Value(ownServerKey{}).(bool)
	return own
}

// Helped reports whether words contain -h or --help before any --.
func Helped(words []string) bool {
	for _, word := range words {
		switch word {
		case "--":
			return false
		case "-h", "--help":
			return true
		}
	}
	return false
}

// Completing reports whether words represent a shell completion request.
func Completing(words []string) bool {
	return len(words) > 0 && (words[0] == cobra.ShellCompRequestCmd || words[0] == cobra.ShellCompNoDescRequestCmd)
}

// Completion generates the shell completion script for bash, zsh, fish, or powershell.
func Completion(shell string) ([]byte, error) {
	root := &cobra.Command{Use: "icebath"}
	var b bytes.Buffer
	var err error
	switch shell {
	case "bash":
		err = root.GenBashCompletionV2(&b, true)
	case "zsh":
		err = root.GenZshCompletion(&b)
	case "fish":
		err = root.GenFishCompletion(&b, true)
	case "powershell":
		err = root.GenPowerShellCompletionWithDesc(&b)
	default:
		return nil, fmt.Errorf("unsupported shell for completions: %s", shell)
	}
	if err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func (c *CLI) Run(ctx context.Context, conn *connect.Client, args []string) error {
	root := &cobra.Command{
		Use:           "icebath",
		Short:         "Work with AI agents in your terminal",
		Long:          about,
		SilenceErrors: true,
		SilenceUsage:  true,
	}
	templateFuncs.Do(func() {
		cobra.AddTemplateFunc("columns", columns)
		cobra.AddTemplateFunc("wrapped", func(text string) string { return wrap(text, columns()) })
	})
	root.SetHelpTemplate(helpTemplate)
	root.SetUsageTemplate(usageTemplate)
	root.AddGroup(newGroups()...)
	for _, flag := range c.launch {
		long, short := "", ""
		for _, name := range flag.Names {
			switch {
			case strings.HasPrefix(name, "--"):
				long = cmp.Or(long, strings.TrimPrefix(name, "--"))
			case strings.HasPrefix(name, "-"):
				short = cmp.Or(short, strings.TrimPrefix(name, "-"))
			}
		}
		switch {
		case long == "" || root.Flags().Lookup(long) != nil:
		case flag.Value != "":
			root.Flags().StringArrayP(long, short, nil, flag.Help)
		default:
			root.Flags().BoolP(long, short, false, flag.Help)
		}
	}
	root.AddCommand(c.Commands(conn)...)
	if c.serve != nil {
		root.AddCommand(c.server())
	}
	for _, command := range root.Commands() {
		if !root.ContainsGroup(command.GroupID) {
			command.GroupID = GroupMore
		}
	}
	if c.activate != nil {
		// Cobra runs a command only after its flags and arguments are accepted and no help was asked for, and the built-in help and
		// completion commands join the tree after this.
		activating(root, c.activate)
	}
	builtins(root)
	help(root)
	// Localize all command help text to the active language.
	spoken(root, lang.Of(ctx))
	root.SetFlagErrorFunc(flagRefusal)
	root.SetArgs(args)
	command, err := root.ExecuteContextC(launch.WithGiven(WithMarkdown(ctx, c.markdown), c.given))
	return refusal(command, err)
}

// usage formats the command path and argument signature from command.Use.
func usage(command *cobra.Command) string {
	line := command.CommandPath()
	if _, rest, ok := strings.Cut(command.Use, " "); ok {
		line += " " + rest
	}
	return line
}

// arguments formats an argument count in words.
func arguments(n int) string {
	if n == 0 {
		return "no arguments"
	}
	return strs.Count(n, "argument")
}

// gave formats the supplied argument count in words.
func gave(n int) string {
	if n == 0 {
		return "none"
	}
	return strs.Number(float64(n))
}

// refusal rewrites Cobra's built-in argument errors into plain sentences.
func refusal(command *cobra.Command, err error) error {
	if err == nil || command == nil {
		return err
	}
	text := err.Error()
	path := command.CommandPath()
	usageLine := "\nUsage: " + usage(command)
	var n, least, most, got int
	var word, name string
	switch {
	case strings.HasPrefix(text, "unknown command "):
		if _, scanErr := fmt.Sscanf(text, "unknown command %q for %q", &word, &name); scanErr != nil {
			return err
		}
		if !command.HasSubCommands() {
			return fmt.Errorf("%s takes no arguments. Remove %q.%s", path, word, usageLine)
		}
		if suggestions := command.SuggestionsFor(word); len(suggestions) > 0 {
			return fmt.Errorf("Unknown command %q for %s. Did you mean %s %s?", word, path, path, strings.Join(suggestions, " or "+path+" "))
		}
		return fmt.Errorf("Unknown command %q for %s. Run %s --help to see available commands.", word, path, path)
	case strings.HasPrefix(text, "invalid argument "):
		if _, scanErr := fmt.Sscanf(text, "invalid argument %q for %q", &word, &name); scanErr != nil {
			return err
		}
		var valid []string
		for _, arg := range command.ValidArgs {
			valid = append(valid, strings.SplitN(arg, "\t", 2)[0])
		}
		return fmt.Errorf("%s does not accept %q. Valid options: %s.", path, word, strings.Join(valid, ", "))
	case strings.HasPrefix(text, "requires at least "):
		if _, scanErr := fmt.Sscanf(text, "requires at least %d arg(s), only received %d", &n, &got); scanErr != nil {
			return err
		}
		return fmt.Errorf("%s requires at least %s (got %s).%s", path, arguments(n), gave(got), usageLine)
	case strings.HasPrefix(text, "accepts at most "):
		if _, scanErr := fmt.Sscanf(text, "accepts at most %d arg(s), received %d", &n, &got); scanErr != nil {
			return err
		}
		return fmt.Errorf("%s accepts at most %s (got %s).%s", path, arguments(n), gave(got), usageLine)
	case strings.HasPrefix(text, "accepts between "):
		if _, scanErr := fmt.Sscanf(text, "accepts between %d and %d arg(s), received %d", &least, &most, &got); scanErr != nil {
			return err
		}
		return fmt.Errorf("%s accepts %s to %s arguments (got %s).%s", path, strs.Number(float64(least)), strs.Number(float64(most)),
			gave(got), usageLine)
	case strings.HasPrefix(text, "accepts "):
		if _, scanErr := fmt.Sscanf(text, "accepts %d arg(s), received %d", &n, &got); scanErr != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%s takes no arguments.%s", path, usageLine)
		}
		return fmt.Errorf("%s accepts %s (got %s).%s", path, arguments(n), gave(got), usageLine)
	case strings.HasPrefix(text, "required flag(s) "):
		list, ok := strings.CutPrefix(text, `required flag(s) "`)
		if !ok {
			return err
		}
		names := strings.Split(strings.TrimSuffix(list, `" not set`), `", "`)
		for i, flagName := range names {
			names[i] = "--" + flagName
		}
		return fmt.Errorf("%s requires %s.%s", path, strs.And(names), usageLine)
	}
	return err
}

// flagRefusal formats pflag parsing errors into clear user-facing messages.
func flagRefusal(command *cobra.Command, err error) error {
	path := command.CommandPath()
	if missing, ok := errors.AsType[*pflag.NotExistError](err); ok {
		flagName := "--" + missing.GetSpecifiedName()
		if missing.GetSpecifiedShortnames() != "" {
			flagName = "-" + missing.GetSpecifiedName()
		}
		return fmt.Errorf("Unknown flag %s for %s. Run %s --help to see available flags.", flagName, path, path)
	}
	if empty, ok := errors.AsType[*pflag.ValueRequiredError](err); ok {
		flagName := "--" + empty.GetSpecifiedName()
		if empty.GetSpecifiedShortnames() != "" {
			flagName = "-" + empty.GetSpecifiedName()
		}
		return fmt.Errorf("%s requires a value (for example, %s VALUE).", flagName, flagName)
	}
	if wrong, ok := errors.AsType[*pflag.InvalidValueError](err); ok {
		flag := wrong.GetFlag()
		takes := "a value of another kind"
		switch kind := flag.Value.Type(); {
		case kind == "bool":
			takes = "true or false"
		case kind == "duration":
			takes = "a duration such as 30s, 5m, or 2h"
		case strings.HasPrefix(kind, "int"), strings.HasPrefix(kind, "uint"), kind == "count":
			takes = "a whole number"
		case strings.HasPrefix(kind, "float"):
			takes = "a number"
		}
		return fmt.Errorf("%q is not valid for --%s. Expected %s.", wrong.GetValue(), flag.Name, takes)
	}
	if syntax, ok := errors.AsType[*pflag.InvalidSyntaxError](err); ok {
		return fmt.Errorf("%q is not a flag. Flags start with - or -- (for example, --help).", syntax.GetSpecifiedFlag())
	}
	return err
}

// activating makes every runnable command below parent run activate before it runs, except a command marked Inert.
func activating(parent *cobra.Command, activate func()) {
	for _, command := range parent.Commands() {
		activating(command, activate)
		if command.Annotations[Inert] != "" {
			continue
		}
		if run := command.RunE; run != nil {
			command.RunE = func(cmd *cobra.Command, args []string) error {
				activate()
				return run(cmd, args)
			}
		} else if run := command.Run; run != nil {
			command.Run = func(cmd *cobra.Command, args []string) {
				activate()
				run(cmd, args)
			}
		}
	}
}

// server builds the icebath server command.
func (c *CLI) server() *cobra.Command {
	return &cobra.Command{
		Use:   "server",
		Short: "Run the icebath server",
		Long: "Runs icebath as a server on the address set in /settings under Server. Other computers connect with icebath connect " +
			"and the server password, which is generated on first startup and shown in /settings under Server.",
		Example: "  icebath server\n  icebath connect http://icebath:PASSWORD@127.0.0.1:7433",
		GroupID: GroupApp,
		Args:    cobra.NoArgs,
		// A handler that serves starts what serving needs itself, and the handler a command run registers only refuses.
		Annotations: map[string]string{Inert: "true"},
		RunE:        func(cmd *cobra.Command, _ []string) error { return c.serve(cmd.Context()) },
	}
}

// builtins configures Cobra's built-in help and completion commands under GroupApp.
func builtins(root *cobra.Command) {
	root.SetHelpCommandGroupID(GroupApp)
	root.SetCompletionCommandGroupID(GroupApp)
	root.InitDefaultHelpCmd()
	root.InitDefaultCompletionCmd()
	for _, command := range root.Commands() {
		switch command.Name() {
		case "help":
			command.Short = "Show help for any command"
			command.Long = "Shows help for a command, such as icebath help sessions. Without a command, lists all commands."
			// Override Cobra's default "Unknown help topic [`name`]" response.
			shown := command.Run
			command.Run = func(cmd *cobra.Command, args []string) {
				if found, _, err := cmd.Root().Find(args); found == nil || err != nil {
					cmd.Printf("Unknown command %q. Available commands:\n\n", strings.Join(args, " "))
					_ = cmd.Root().Usage()
					return
				}
				shown(cmd, args)
			}
		case "completion":
			command.Short = "Print a script that completes commands in your shell"
			command.Long = "Prints a shell completion script for icebath commands, flags, and arguments on Tab. Each " +
				"shell's help explains how to load it."
			for _, shell := range command.Commands() {
				shell.Short = "Print the completion script for " + shell.Name()
				shell.Long = strings.Replace(shell.Long, "Generate the autocompletion script for", "Prints the completion script for", 1)
				if flag := shell.Flags().Lookup("no-descriptions"); flag != nil {
					flag.Usage = "Omit descriptions from completions"
				}
			}
		}
	}
}

// help sets a consistent -h/--help flag description on command and all subcommands.
func help(command *cobra.Command) {
	if command.Flags().Lookup("help") == nil {
		command.Flags().BoolP("help", "h", false, "Show this help")
		_ = command.Flags().SetAnnotation("help", cobra.FlagSetByCobraAnnotation, []string{"true"})
	}
	for _, sub := range command.Commands() {
		help(sub)
	}
}

// columns returns the terminal width capped at 100, or 80 when not a terminal.
func columns() int {
	if !term.IsTerminal(os.Stdout.Fd()) {
		return 80
	}
	width, _, err := term.GetSize(os.Stdout.Fd())
	if err != nil || width <= 0 {
		return 80
	}
	return min(width, 100)
}

// wrap wraps non-indented lines to columns at word boundaries.
func wrap(text string, columns int) string {
	var out []string
	for line := range strings.SplitSeq(text, "\n") {
		if line == "" || strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			out = append(out, line)
			continue
		}
		row := ""
		for word := range strings.FieldsSeq(line) {
			switch {
			case row == "":
				row = word
			case utf8.RuneCountInString(row)+1+utf8.RuneCountInString(word) > columns:
				out = append(out, row)
				row = word
			default:
				row += " " + word
			}
		}
		out = append(out, row)
	}
	return strings.Join(out, "\n")
}
