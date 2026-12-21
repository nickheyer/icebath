package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"

	"connectrpc.com/connect/v2"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/cli"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/tools/diff"
	"github.com/nickheyer/icebath/v2/pkg/browser"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/rpcerr"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
)

// auth stores the terminal writers and RPC clients for an auth command.
type auth struct {
	ctx      context.Context
	console  *cli.Console
	out      io.Writer
	errw     io.Writer
	service  providerv1connect.ProviderServiceClient
	settings configv1connect.ConfigServiceClient
	// Profile from -p (empty uses the server's active profile).
	profile string
	// methods holds the sign-in methods the server lists, once asked is true.
	methods []*providerv1.SignInMethod
	asked   bool
}

// signIns returns the sign-in methods the server runs or describes, for every provider kind, read once for the command.
func (a *auth) signIns() []*providerv1.SignInMethod {
	if !a.asked {
		a.asked = true
		if listed, err := a.service.SignInMethods(a.ctx, &providerv1.SignInMethodsRequest{Profile: a.profile}); err == nil {
			a.methods = listed.GetMethods()
		}
	}
	return a.methods
}

// safe strips escapes, control characters, and hidden runes from text the server sent before it is printed.
func safe(text string) string { return term.CleanText(text) }

// fail prints the error message to stderr and exits with status 1.
func (a *auth) fail(format string, args ...any) error {
	fmt.Fprintln(a.errw, "✗ "+term.StripTags(term.SanitizeDisplay(fmt.Sprintf(format, args...))))
	return cli.Exit(1)
}

// say prints a formatted line to stdout.
func (a *auth) say(format string, args ...any) {
	fmt.Fprintf(a.out, format+"\n", args...)
}

func authCommands(conn *connect.Client) []*cobra.Command {
	with := func(cmd *cobra.Command) *auth {
		return &auth{ctx: cmd.Context(), console: cli.NewConsole(cmd), out: cmd.OutOrStdout(), errw: cmd.ErrOrStderr(),
			service: providerv1connect.NewProviderServiceClient(conn), settings: configv1connect.NewConfigServiceClient(conn),
			profile: client.WindowOf(cmd.Context()).Profile()}
	}
	run := func(do func(a *auth, args []string) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, args []string) error { return do(with(cmd), args) }
	}
	root := &cobra.Command{Use: "auth", GroupID: cli.GroupModels, Short: "Manage provider accounts",
		Long: "An account is one sign-in or API key for a provider. A provider can have multiple accounts, rotate between them, and " +
			"fail over when one reaches its limit. With no subcommand, auth lists your accounts and prompts for an action.",
		Args: cobra.NoArgs, RunE: run(func(a *auth, _ []string) error { return a.interactive() })}

	var add adding
	addCmd := &cobra.Command{Use: "add <provider>", Short: "Add a provider account", Long: addHelp(nil),
		Example: "  icebath auth add <provider>\n  icebath auth add <provider> --type api-key --name work",
		Args:    cobra.ExactArgs(1),
		RunE:    run(func(a *auth, args []string) error { return a.add(args[0], add) })}
	// The help names the provider kinds whose sign-in has a browser variant, which the server lists.
	plain := addCmd.HelpFunc()
	addCmd.SetHelpFunc(func(cmd *cobra.Command, args []string) {
		if cmd.Context() != nil {
			cmd.Long = addHelp(with(cmd).signIns())
		}
		plain(cmd, args)
	})
	flags := addCmd.Flags()
	flags.StringVar(&add.kind, "type", "", "Authentication method: oauth or api-key")
	flags.StringVar(&add.name, "name", "", "Account name for a new account, or an existing account to re-authenticate")
	flags.BoolVar(&add.rotate, "rotate", false, "Include the new account in rotation")
	flags.BoolVar(&add.makeDefault, "default", false, "Set the new account as the provider default")
	flags.IntVar(&add.priority, "priority", -1, "Order in which accounts are tried (0 is first)")
	flags.StringVar(&add.key, "api-key", "", "API key to store instead of prompting")
	flags.BoolVar(&add.noBrowser, "no-browser", false, "Do not open a browser to sign in")
	flags.BoolVar(&add.browser, "browser", false, "Sign in via browser instead of device code when both are supported")
	flags.Float64Var(&add.timeout, "timeout", 0, "Time limit in seconds to sign in")

	var onExhausted string
	rotation := &cobra.Command{Use: "rotation <provider> [mode] [accounts...]", Short: "Configure account rotation",
		Long: "Shows or changes which provider accounts are in rotation. Mode on adds the specified accounts (or all accounts when none " +
			"are given), and each new session uses the account with the fewest sessions. Mode off removes the specified accounts, or turns " +
			"rotation off when none are given. --on-exhausted sets what happens when the active account reaches its limit.",
		Example: "  icebath auth rotation <provider> on work home",
		Args:    cobra.MinimumNArgs(1), RunE: run(func(a *auth, args []string) error { return a.rotation(args[0], args[1:], onExhausted) })}
	rotation.Flags().StringVar(&onExhausted, "on-exhausted", "", "Action when the active account reaches its limit: fail or rotate")

	var all bool
	logout := &cobra.Command{Use: "logout <provider>", Short: "Remove a provider's default account, or all with --all",
		Long: "Removes the provider's default account. With --all, removes every account for the provider and disables " +
			"externally discovered keys and sign-ins.",
		Args: cobra.ExactArgs(1),
		RunE: run(func(a *auth, args []string) error { return a.logout(args[0], all) })}
	logout.Flags().BoolVar(&all, "all", false, "Remove every account and saved API key for the provider")

	root.AddCommand(addCmd,
		&cobra.Command{Use: "list [provider]", Short: "List provider accounts",
			Long: "Lists accounts for all providers or a single provider, showing account names, the default, and accounts in rotation.",
			Args: cobra.MaximumNArgs(1),
			RunE: run(func(a *auth, args []string) error { return a.list(strs.First(args)) })},
		&cobra.Command{Use: "remove <provider> <target>", Short: "Remove one account",
			Long: "Removes one provider account and clears it from all settings and sessions. target is the account name or " +
				"its index in auth list. For an external key or sign-in, remove disables it (like auth outside).",
			Args: cobra.ExactArgs(2),
			RunE: run(func(a *auth, args []string) error { return a.remove(args[0], args[1]) })},
		&cobra.Command{Use: "use <provider> <target>", Short: "Select a provider's default account",
			Long: "Sets the default account for the provider in this profile. Pass @rotate as target to rotate among " +
				"accounts in rotation.",
			Example: "  icebath auth use <provider> work\n  icebath auth use <provider> @rotate",
			Args:    cobra.ExactArgs(2),
			RunE:    run(func(a *auth, args []string) error { return a.use(args[0], args[1]) })},
		&cobra.Command{Use: "rename <provider> <target> <name>", Short: "Rename an account",
			Long: "Renames the account and updates all settings and sessions referencing it. target is the account name or its " +
				"index in auth list.",
			Args: cobra.ExactArgs(3),
			RunE: run(func(a *auth, args []string) error { return a.rename(args[0], args[1], args[2]) })},
		rotation,
		&cobra.Command{Use: "outside <provider> [source] [on|off]", Short: "Enable or disable externally discovered credentials",
			Long: "Lists environment variable keys and external program sign-ins discovered for the provider, along with their state. " +
				"Pass a target and on or off to change it.",
			Example: "  icebath auth outside <provider>\n  icebath auth outside <provider> <variable> off",
			Args:    cobra.RangeArgs(1, 3),
			RunE:    run(func(a *auth, args []string) error { return a.outside(args[0], second(args), third(args)) })},
		&cobra.Command{Use: "reset <provider> [target]", Short: "Clear cached account limits",
			Long: "Clears an account's rate-limit state so the provider can use it again. With no target, clears limits for every " +
				"account for the provider.",
			Args: cobra.RangeArgs(1, 2),
			RunE: run(func(a *auth, args []string) error { return a.reset(args[0], second(args)) })},
		&cobra.Command{Use: "priority <provider> <target> <priority>", Short: "Change the order in which accounts are tried",
			Long:    "Moves the account to the specified 0-based position. The provider tries position 0 first.",
			Example: "  icebath auth priority <provider> work 0",
			Args:    cobra.ExactArgs(3), RunE: run(func(a *auth, args []string) error { return a.priority(args[0], args[1], args[2]) })},
		&cobra.Command{Use: "refresh <provider> [target]", Short: "Refresh OAuth credentials",
			Long: "Renews tokens for an OAuth account and clears its retry delay. Specify the account when the " +
				"provider has more than one.",
			Args: cobra.RangeArgs(1, 2),
			RunE: run(func(a *auth, args []string) error { return a.refresh(args[0], second(args)) })},
		&cobra.Command{Use: "status <provider>", Short: "Show whether you are signed in to a provider",
			Long: "Shows whether the provider's default account is signed in and reports any authentication errors.", Args: cobra.MaximumNArgs(1),
			RunE: run(func(a *auth, args []string) error { return a.status(strs.First(args)) })},
		logout,
	)

	var named string
	var every bool
	top := &cobra.Command{Use: "logout [provider]", GroupID: cli.GroupModels, Short: "Remove a provider account",
		Long: "Removes the provider's default account, or all accounts and saved API keys with --all. " +
			"Without a provider argument, acts on the default provider for new sessions.",
		Args: cobra.MaximumNArgs(1),
		RunE: run(func(a *auth, args []string) error { return a.logout(cmp.Or(strs.First(args), named), every) })}
	top.Flags().StringVar(&named, "provider", "", "Provider to sign out of instead of the default for new sessions")
	top.Flags().BoolVar(&every, "all", false, "Remove all accounts and saved API keys for the provider")
	return []*cobra.Command{root, top}
}

func second(args []string) string {
	if len(args) > 1 {
		return args[1]
	}
	return ""
}

func third(args []string) string {
	if len(args) > 2 {
		return args[2]
	}
	return ""
}

// addHelp builds the long help text for auth add, with a note for each provider kind whose sign-in has a browser variant.
func addHelp(ways []*providerv1.SignInMethod) string {
	help := "Adds an account via OAuth sign-in or an API key, prompting for any omitted flags. Without --name, the account uses " +
		"the signed-in identity or \"API key\" for the first key. Passing an existing account's --name re-authenticates that account. " +
		"--priority sets its position in the try order (defaulting to last)."
	var flows []string
	for _, way := range ways {
		if note := "  " + safe(way.GetSpec()) + ": " + safe(way.GetBrowser()); way.GetBrowser() != "" && way.GetThrough() == "" &&
			!slices.Contains(flows, note) {
			flows = append(flows, note)
		}
	}
	if len(flows) == 0 {
		return help
	}
	return help + "\n\n--browser signs in through the browser instead of a device code for these providers:\n" + strings.Join(flows, "\n")
}

// adding stores flags and options for auth add.
type adding struct {
	kind, name, key     string
	rotate, makeDefault bool
	priority            int
	noBrowser, browser  bool
	timeout             float64
}

// state fetches the profile's configured providers and available provider kinds.
func (a *auth) state() ([]*providerv1.Provider, []*providerv1.Spec, error) {
	listed, err := a.service.List(a.ctx, &providerv1.ListRequest{Profile: a.profile})
	if err != nil {
		return nil, nil, err
	}
	specs, err := a.service.Specs(a.ctx, &providerv1.SpecsRequest{Profile: a.profile})
	if err != nil {
		return nil, nil, err
	}
	return listed.GetProviders(), specs.GetSpecs(), nil
}

// kind finds a provider spec by exact name or alias.
func kind(specs []*providerv1.Spec, name string) *providerv1.Spec {
	name = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), " ", "-")
	for _, spec := range specs {
		if spec.GetName() == name {
			return spec
		}
	}
	for _, spec := range specs {
		if slices.Contains(spec.GetAliases(), name) {
			return spec
		}
	}
	return nil
}

// find returns the profile's provider matching name (or first provider with the matching kind), its spec, and all available specs.
func (a *auth) find(name string) (*providerv1.Provider, *providerv1.Spec, []*providerv1.Spec, error) {
	providers, specs, err := a.state()
	if err != nil {
		return nil, nil, nil, err
	}
	normalized := strings.ToLower(strings.TrimSpace(name))
	for _, p := range providers {
		if p.GetName() == normalized {
			return p, kind(specs, p.GetSpec()), specs, nil
		}
	}
	spec := kind(specs, normalized)
	if spec == nil {
		return nil, nil, specs, nil
	}
	for _, p := range providers {
		if p.GetSpec() == spec.GetName() {
			return p, spec, specs, nil
		}
	}
	return nil, spec, specs, nil
}

// unknown returns an error for an unrecognized provider name, suggesting close matches.
func (a *auth) unknown(name string, specs []*providerv1.Spec) error {
	var known []string
	for _, spec := range specs {
		known = append(known, spec.GetName())
	}
	providers, _, _ := a.state()
	for _, p := range providers {
		known = append(known, p.GetName())
	}
	slices.Sort(known)
	known = slices.Compact(known)
	hint := ""
	if close := diff.Close(name, known, 3, 0.5); len(close) > 0 {
		hint = " Did you mean " + strings.Join(close, ", ") + "?"
	}
	return a.fail("No provider named %s.%s Run `icebath auth list` to see configured providers, or `icebath providers kinds` to see available kinds.",
		name, hint)
}

// provider returns the named provider in the profile or fails with an error.
func (a *auth) provider(name string) (*providerv1.Provider, error) {
	if strings.TrimSpace(name) == "" {
		return nil, a.fail("Specify a provider. Run `icebath auth list` to see configured providers.")
	}
	found, spec, specs, err := a.find(name)
	switch {
	case err != nil:
		return nil, err
	case found != nil:
		return found, nil
	case spec != nil:
		return nil, a.fail("This profile has no %s provider. Add an account with `icebath auth add %s`.", spec.GetDisplayName(), spec.GetName())
	}
	return nil, a.unknown(name, specs)
}

// login represents an account or an externally discovered credential in CLI output.
type login struct {
	account *providerv1.Account
	// Source variable or program name for an externally discovered credential.
	outside string
}

// name returns the account key or a derived key for an external source.
func (l login) name() string {
	if l.account != nil {
		return l.account.GetName()
	}
	return providerconfig.KeyOf(credentials.SourceName(l.outside), "outside", func(string) bool { return false })
}

// title returns the display title for the account or external source.
func (l login) title() string {
	if l.account != nil {
		return l.account.GetTitle()
	}
	return l.outside
}

// logins returns the provider's credentials in try order: configured accounts first, then any external credential.
func logins(p *providerv1.Provider) []login {
	var out []login
	for _, account := range p.GetAccounts() {
		out = append(out, login{account: account})
	}
	if p.GetOutsideOrigin() != providerv1.Origin_ORIGIN_UNSPECIFIED {
		out = append(out, login{outside: p.GetOutsideSource()})
	}
	return out
}

// target resolves raw by account key, display title, external source, or 1-based index. Returns 0 and an error message if unmatched.
func target(p *providerv1.Provider, raw string) (int, login, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, login{}, "Specify a " + p.GetName() + " account. Run `icebath auth list " + p.GetName() + "` to list accounts."
	}
	rows := logins(p)
	for i, row := range rows {
		if row.name() == strings.ToLower(raw) {
			return i + 1, row, ""
		}
	}
	// External credentials also match by raw variable or program name.
	var titled []int
	for i, row := range rows {
		if strings.EqualFold(strings.TrimSpace(row.title()), raw) || row.account == nil && strings.EqualFold(credentials.SourceName(row.outside), raw) {
			titled = append(titled, i)
		}
	}
	switch len(titled) {
	case 1:
		return titled[0] + 1, rows[titled[0]], ""
	case 0:
	default:
		return 0, login{}, fmt.Sprintf("Multiple %s accounts are named %q. Use the account number instead.", p.GetName(), raw)
	}
	if n, err := strconv.Atoi(raw); err == nil {
		if n >= 1 && n <= len(rows) {
			return n, rows[n-1], ""
		}
		return 0, login{}, fmt.Sprintf("%s has no account #%d. Run `icebath auth list %s` to list accounts.", p.GetName(), n, p.GetName())
	}
	return 0, login{}, fmt.Sprintf("%s has no account named %q. Run `icebath auth list %s` to list accounts.", p.GetName(), raw, p.GetName())
}

// remote reports whether sign-in callbacks cannot rely on a browser on the server host.
func (a *auth) remote() bool {
	if credentials.Remote() {
		return true
	}
	if cli.OwnServer(a.ctx) {
		return false
	}
	files, err := a.settings.Files(a.ctx, &configv1.FilesRequest{Profile: a.profile})
	if err != nil {
		return false
	}
	if host, err := os.Hostname(); err == nil && host != "" && files.GetHost() != "" && !strings.EqualFold(files.GetHost(), host) {
		return true
	}
	return false
}

// method returns the sign-in the server runs for kind under asked (its type, name, or title): one of the kind's own, or with through
// one the kind reaches through another kind's sign-in. Nil when there is none.
func (a *auth) method(kind, asked string, through bool) *providerv1.SignInMethod {
	for _, m := range a.signIns() {
		if m.GetSpec() != kind || m.GetOutside() || (m.GetThrough() != "") != through {
			continue
		}
		for _, name := range []string{m.GetType(), m.GetName(), m.GetTitle()} {
			if strings.EqualFold(strings.TrimSpace(name), asked) {
				return m
			}
		}
	}
	return nil
}

// unsigned is a sign-in the server ended without an account, with what it said to tell the user.
type unsigned struct {
	step *providerv1.SignInStep
}

func (e *unsigned) Error() string { return e.step.GetError() }

// add signs in a new account or re-authenticates an existing account matching --name.
func (a *auth) add(name string, opts adding) error {
	found, spec, specs, err := a.find(name)
	if err != nil {
		return err
	}
	if spec == nil {
		return a.unknown(name, specs)
	}
	asked := strings.ToLower(strings.TrimSpace(opts.kind))
	switch asked {
	case "api_key":
		asked = credentials.APIKey
	case "", credentials.OAuth, credentials.APIKey:
	default:
		if a.method(spec.GetName(), asked, false) == nil {
			return a.fail("--type takes oauth or api-key, not %q.", opts.kind)
		}
	}
	oauth := a.method(spec.GetName(), credentials.OAuth, false)
	if asked == "" {
		asked = credentials.APIKey
		if strings.TrimSpace(opts.key) == "" && oauth != nil && spec.GetSignsIn() && (!oauth.GetAttended() || a.console.Interactive()) {
			asked = credentials.OAuth
		}
		if !spec.GetKeyed() && oauth != nil {
			asked = credentials.OAuth
		}
	}
	// The kind the sign-in is started for, which stays the one asked for when it signs in through another kind.
	started := spec.GetName()
	chosen := a.method(started, asked, false)
	if asked == credentials.OAuth && chosen == nil {
		if chosen = a.method(started, credentials.OAuth, true); chosen == nil {
			return a.fail("%s", a.noSignIn(started))
		}
		// The account belongs to the kind the sign-in is of, so that kind's provider is the one looked at from here on.
		a.say("%s signs in through %s. Starting that sign-in flow.", started, chosen.GetThrough())
		if found, spec, specs, err = a.find(chosen.GetThrough()); err != nil {
			return err
		}
		if spec == nil {
			return a.unknown(chosen.GetThrough(), specs)
		}
	}
	title := strings.TrimSpace(opts.name)
	var again *providerv1.Account
	if title != "" && found != nil {
		if index, row, _ := target(found, title); index > 0 && row.account != nil {
			again, title = row.account, ""
		}
	}
	previous := found.GetAccount()
	label := cmp.Or(found.GetDisplayName(), spec.GetDisplayName(), spec.GetName())
	var account *providerv1.Account
	if chosen != nil {
		// The server runs the sign-in and saves the account, adding the provider when the profile has none of the kind.
		last, err := a.signIn(found, started, chosen.GetName(), again.GetName(), title, opts)
		if err != nil {
			return a.ended(err, label)
		}
		a.warnSame(found, spec, last, chosen)
		found, account = last.GetProvider(), last.GetAccount()
	} else {
		signed, named, err := a.key(found, opts, title, again != nil)
		if err != nil {
			return a.ended(err, label)
		}
		if found == nil {
			added, err := a.service.Add(a.ctx, &providerv1.AddRequest{Profile: a.profile, Spec: spec.GetName()})
			if err != nil {
				return a.fail("%s", rpcerr.Reason(a.ctx, err))
			}
			found = added.GetProvider()
		}
		if account, err = a.store(found, again.GetName(), named, signed); err != nil {
			return a.fail("%s", rpcerr.Reason(a.ctx, err))
		}
	}
	if again != nil {
		a.say("✓ Re-authenticated %s account %s.", found.GetDisplayName(), again.GetTitle())
	} else {
		a.say("✓ Added %s account %s.", found.GetDisplayName(), account.GetTitle())
	}
	a.off(found)
	return a.place(found, account.GetName(), opts, previous)
}

// ended prints why a sign-in or a key prompt ended without an account and returns the exit status.
func (a *auth) ended(err error, label string) error {
	if _, printed := errors.AsType[cli.Exit](err); printed {
		return err
	}
	lines := credentials.FailureLines(err, label)
	if ended, ok := errors.AsType[*unsigned](err); ok {
		lines = ended.step.GetAdvice()
		if len(lines) == 0 {
			lines = []string{cmp.Or(ended.step.GetError(), "The sign-in failed.")}
		}
	}
	for i, line := range lines {
		line = safe(line)
		if i == 0 {
			line = "✗ " + line
		}
		fmt.Fprintln(a.errw, line)
	}
	return cli.Exit(1)
}

// off warns if the provider is disabled and prints the command to enable it.
func (a *auth) off(p *providerv1.Provider) {
	if p.GetDisabled() {
		a.say("%s is disabled, so requests are not sent to it. Enable it with `icebath config set %s.%s true`.", p.GetDisplayName(), p.GetSection(),
			providerconfig.Enabled)
	}
}

// place applies --rotate, --default, and --priority after an account is added or re-authenticated.
func (a *auth) place(p *providerv1.Provider, name string, opts adding, previous string) error {
	if opts.rotate {
		turned, err := a.service.SetTurns(a.ctx, &providerv1.SetTurnsRequest{Profile: a.profile, Provider: p.GetName(), Account: name, On: true})
		if err != nil {
			return a.fail("%s", rpcerr.Reason(a.ctx, err))
		}
		a.say("%s", turned.GetSaid())
	}
	switch {
	case opts.makeDefault:
		if _, err := a.service.UseAccount(a.ctx, &providerv1.UseAccountRequest{Profile: a.profile, Provider: p.GetName(), Account: name}); err != nil {
			return a.fail("%s", rpcerr.Reason(a.ctx, err))
		}
		a.say("%s now uses account %s.", p.GetDisplayName(), a.title(p.GetName(), name))
	case previous != "" && previous != name && !opts.rotate:
		a.say("Active account unchanged. Switch to this one with `icebath auth use %s %s`.", p.GetName(), name)
	}
	if opts.priority < 0 {
		return nil
	}
	return a.move(p.GetName(), name, opts.priority)
}

// title returns the display title for an account key, falling back to the key if not found.
func (a *auth) title(provider, name string) string {
	if p, _, _, err := a.find(provider); err == nil {
		for _, account := range p.GetAccounts() {
			if account.GetName() == name {
				return account.GetTitle()
			}
		}
	}
	return name
}

// move updates an account's priority and prints its resulting position.
func (a *auth) move(provider, name string, priority int) error {
	moved, err := a.service.MoveAccount(a.ctx, &providerv1.MoveAccountRequest{Profile: a.profile, Provider: provider, Account: name, Priority: int32(priority)})
	if err != nil {
		return a.fail("%s", rpcerr.Reason(a.ctx, err))
	}
	at := int(moved.GetPriority())
	a.say("✓ %s account %s now has priority %d (#%d in `icebath auth list %s`).", provider, a.title(provider, name), at, at+1, provider)
	if at != priority {
		refreshed, _, _, _ := a.find(provider)
		fmt.Fprintf(a.errw, "⚠ Requested priority %d, clamped to %d because %s has %s.\n", priority, at, provider,
			strs.Count(len(refreshed.GetAccounts()), "account"))
	}
	return nil
}

// oauthKinds returns sorted provider kinds that have an OAuth sign-in of their own.
func (a *auth) oauthKinds() []string {
	var kinds []string
	for _, m := range a.signIns() {
		if m.GetType() == credentials.OAuth && m.GetThrough() == "" && !m.GetOutside() && !slices.Contains(kinds, m.GetSpec()) {
			kinds = append(kinds, m.GetSpec())
		}
	}
	slices.Sort(kinds)
	return kinds
}

// noSignIn returns the instructions for a kind that is signed in to outside icebath, or the API key command for a kind without OAuth.
func (a *auth) noSignIn(kind string) string {
	for _, m := range a.signIns() {
		if m.GetSpec() == kind && m.GetElsewhere() != "" {
			return safe(m.GetElsewhere())
		}
	}
	return fmt.Sprintf("%s only supports an API key, not OAuth sign-in. Add a key with `icebath auth add %s --type api-key`.\nProviders "+
		"with OAuth sign-in: %s.", kind, kind, strings.Join(a.oauthKinds(), ", "))
}

// key prompts for an API key and optional account name when no plugin handles the prompt.
func (a *auth) key(p *providerv1.Provider, opts adding, title string, again bool) (credentials.Signed, string, error) {
	key := strings.TrimSpace(opts.key)
	if key == "" {
		typed, ok := a.console.Secret("Paste your API key: ")
		if !ok {
			return credentials.Signed{}, title, credentials.ErrCancelled
		}
		key = strings.TrimSpace(typed)
	}
	if key == "" {
		return credentials.Signed{}, title, a.fail("No API key provided, so nothing was added.")
	}
	second := slices.ContainsFunc(p.GetAccounts(), func(account *providerv1.Account) bool { return strings.EqualFold(account.GetTitle(), "API key") })
	if title == "" && !again && second && a.console.Interactive() {
		typed, ok := a.console.Input("Account name (e.g., Work): ")
		if !ok {
			return credentials.Signed{}, title, credentials.ErrCancelled
		}
		title = strings.TrimSpace(typed)
	}
	return credentials.Signed{Fields: map[string]any{providerconfig.APIKeyField: key}}, title, nil
}

// signIn drives a sign-in the server runs for kind in the terminal and returns its last step, which carries the account the server
// saved and the provider it saved it to. p is the provider to sign in to, nil when the server is to pick or add one. account names
// an existing account to sign in again, and title a new one.
func (a *auth) signIn(p *providerv1.Provider, kind, method, account, title string, opts adding) (*providerv1.SignInStep, error) {
	ctx, cancel := context.WithCancel(a.ctx)
	defer cancel()
	settings := map[string]string{}
	if opts.browser {
		settings["browser"] = "true"
	}
	if opts.key != "" {
		settings["key"] = opts.key
	}
	request := &providerv1.StartSignInRequest{
		Profile:  a.profile,
		Spec:     kind,
		Method:   method,
		Settings: settings,
		// --no-browser asks for the steps a flow gives when it cannot count on a browser, just as a browser on another computer does.
		Remote:  opts.noBrowser || a.remote(),
		Account: account,
		Title:   title,
		// The flow waits this long at each of its own waits and says how to stop it from a terminal.
		TimeoutSeconds: max(opts.timeout, 0),
		Terminal:       true,
	}
	request.Provider = p.GetName()
	stream, err := a.service.StartSignIn(ctx, request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	steps := make(chan *providerv1.SignInStep)
	failed := make(chan error, 1)
	go func() {
		defer close(steps)
		for {
			step, err := stream.Receive()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					failed <- err
				}
				return
			}
			select {
			case steps <- step:
			case <-ctx.Done():
				return
			}
		}
	}()
	var flowID string
	cancelFlow := func() {
		if flowID != "" {
			_, _ = a.service.CancelSignIn(context.WithoutCancel(a.ctx), &providerv1.CancelSignInRequest{Profile: a.profile, Id: flowID})
		}
	}
	var lines <-chan cli.Line
	asking := false
	var question int32
	openedBrowser := false
	pastePrompt := a.console.Paint("  Paste the address: ", cli.Yellow)
	for {
		select {
		case <-ctx.Done():
			if lines != nil {
				a.console.Blank()
			}
			cancelFlow()
			return nil, credentials.ErrCancelled
		case got := <-lines:
			a.console.Took()
			lines = nil
			if asking {
				asking = false
				if got.Err != nil {
					cancelFlow()
					return nil, credentials.ErrCancelled
				}
				if _, err := a.service.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{
					Profile:  a.profile,
					Id:       flowID,
					Text:     got.Text,
					Question: question,
				}); err != nil && !over(err) {
					return nil, err
				}
				continue
			}
			if got.Err != nil {
				cancelFlow()
				return nil, credentials.ErrCancelled
			}
			pasted := strings.TrimSpace(got.Text)
			if pasted == "" || flowID == "" {
				lines = a.console.Await(pastePrompt)
				continue
			}
			if _, err := a.service.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{
				Profile: a.profile,
				Id:      flowID,
				Pasted:  pasted,
			}); err != nil {
				fmt.Fprintln(a.errw, "✗ "+term.StripTags(term.SanitizeDisplay(rpcerr.Reason(ctx, err))))
				lines = a.console.Await(pastePrompt)
			}
		case step, open := <-steps:
			if !open {
				if lines != nil {
					a.console.Blank()
				}
				select {
				case err := <-failed:
					if ctx.Err() != nil {
						return nil, credentials.ErrCancelled
					}
					return nil, err
				default:
					return nil, errors.New("Sign-in stream closed before completion.")
				}
			}
			if id := step.GetId(); id != "" {
				flowID = id
			}
			if len(step.GetSay()) > 0 {
				if lines != nil {
					a.console.Blank()
				}
				for _, line := range step.GetSay() {
					a.say("%s", term.StripTags(term.SanitizeDisplay(line)))
				}
			}
			if step.GetLink() != "" || step.GetCode() != "" {
				if lines != nil {
					a.console.Blank()
				}
				link := term.StripTags(term.SanitizeDisplay(step.GetLink()))
				code := term.StripTags(term.SanitizeDisplay(step.GetCode()))
				switch {
				case link != "" && code != "":
					a.say("Open this link and enter code %s:", a.console.Paint(code, cli.Bold))
					a.say("  %s", a.console.Paint(link, cli.Cyan))
				case link != "":
					a.say("Open this link to sign in:")
					a.say("  %s", a.console.Paint(link, cli.Cyan))
				case code != "":
					a.say("Enter code %s.", a.console.Paint(code, cli.Bold))
				}
				if rawLink := step.GetLink(); rawLink != "" && !openedBrowser && !opts.noBrowser && !credentials.Remote() {
					openedBrowser = true
					if err := browser.Open(ctx, rawLink); err != nil {
						a.say("The browser did not open, so open the link yourself.")
					}
				}
			}
			if redirect := step.GetRedirect(); redirect != "" && step.GetCode() == "" && a.console.Interactive() && lines == nil {
				a.say("If your browser cannot reach %s, paste the final browser address below.", term.StripTags(term.SanitizeDisplay(redirect)))
				lines = a.console.Await(pastePrompt)
			}
			switch {
			case step.GetDone():
				if lines != nil {
					a.console.Blank()
				}
				if step.GetAccount() == nil {
					return nil, &unsigned{step: step}
				}
				return step, nil
			case step.GetAsk() != "":
				prompt := term.StripTags(term.SanitizeDisplay(step.GetAsk()))
				if lines != nil {
					a.console.Blank()
					fmt.Fprint(a.out, prompt)
					asking = true
					question = step.GetQuestion()
					continue
				}
				var answer string
				var ok bool
				if step.GetSecret() {
					answer, ok = a.console.Secret(prompt)
				} else {
					answer, ok = a.console.Input(prompt)
				}
				if !ok {
					cancelFlow()
					return nil, credentials.ErrCancelled
				}
				if _, err := a.service.AnswerSignIn(ctx, &providerv1.AnswerSignInRequest{
					Profile:  a.profile,
					Id:       flowID,
					Text:     answer,
					Question: step.GetQuestion(),
				}); err != nil && !over(err) {
					return nil, err
				}
			}
		}
	}
}

// over reports whether an answer found its sign-in already over, as when a newer sign-in to the provider took its place while the
// user typed. The flow's last step, which says how it ended, then follows on its stream.
func over(err error) bool {
	return connect.CodeOf(err) == connect.CodeNotFound
}

// store saves an API key the user typed as a new or existing account, replacing prior credentials and cached limits.
func (a *auth) store(p *providerv1.Provider, name, title string, signed credentials.Signed) (*providerv1.Account, error) {
	fields := map[string]string{}
	for field, value := range signed.Fields {
		if value == nil {
			continue
		}
		encoded, err := yaml.Marshal(value)
		if err != nil {
			return nil, err
		}
		fields[field] = strings.TrimSuffix(string(encoded), "\n")
	}
	kept, err := a.service.Connect(a.ctx, &providerv1.ConnectRequest{Profile: a.profile, Provider: p.GetName(), Account: name, Title: title, Identity: signed.Identity,
		Fields: fields})
	if err != nil {
		return nil, err
	}
	return kept.GetAccount(), nil
}

// warnSame warns when a sign-in that ends an identity's earlier sign-ins saved an account of an identity another account of the
// provider already has. p is the provider as it stood before the sign-in.
func (a *auth) warnSame(p *providerv1.Provider, spec *providerv1.Spec, last *providerv1.SignInStep, way *providerv1.SignInMethod) {
	if last.GetIdentity() == "" || !way.GetExclusive() {
		return
	}
	vendor := spec.GetDisplayName()
	for i, account := range p.GetAccounts() {
		if account.GetName() != last.GetAccount().GetName() && account.GetIdentity() == last.GetIdentity() {
			fmt.Fprintf(a.errw, "⚠ This is the same %s account as #%d (%q). %s invalidates the older sign-in, so this does not "+
				"add extra usage. Sign in to a different account or remove the older one with `icebath auth remove %s %d`.\n", vendor, i+1,
				account.GetTitle(), vendor, p.GetName(), i+1)
			return
		}
	}
}

func (a *auth) list(name string) error {
	providers := []*providerv1.Provider{}
	if name != "" {
		p, err := a.provider(name)
		if err != nil {
			return err
		}
		providers = append(providers, p)
	} else {
		listed, err := a.service.List(a.ctx, &providerv1.ListRequest{Profile: a.profile})
		if err != nil {
			return err
		}
		providers = listed.GetProviders()
	}
	for _, p := range providers {
		a.group(p)
	}
	shown := 0
	for _, p := range providers {
		if len(logins(p)) > 0 {
			shown++
		}
		a.leftOut(p)
	}
	if shown == 0 {
		a.say("No accounts yet. Add an account with `icebath auth add <provider>`.")
	}
	return nil
}

// leftOut lists ignored external credentials along with the command to re-enable them.
func (a *auth) leftOut(p *providerv1.Provider) {
	for _, source := range p.GetIgnored() {
		a.say("%s ignores %s. Re-enable it with `icebath auth outside %s %s on`.", p.GetDisplayName(), outsideWords(source), p.GetName(),
			login{outside: source}.name())
	}
}

// outsideWords returns a human-readable phrase for an external credential source.
func outsideWords(source string) string {
	if config.EnvName(source) {
		return "the API key in " + source
	}
	return "the " + source + " sign-in"
}

// header formats the summary header for a provider's credentials table.
func header(p *providerv1.Provider, n int) string {
	uses := "tries each account in order"
	switch {
	case p.GetRotate():
		uses = "rotates accounts, assigning each new session to the account with the fewest sessions"
	case p.GetPinned():
		uses = "uses " + provider.AccountTitle(p, p.GetAccount())
	}
	head := fmt.Sprintf("%s · %s · %s", p.GetName(), strs.Count(n, "account"), uses)
	if p.GetOnExhausted() == providerconfig.Rotate {
		head += " · rotates on limit"
	}
	if p.GetDisabled() {
		head += " · disabled"
	}
	return head
}

// group prints a provider's credentials as a table.
func (a *auth) group(p *providerv1.Provider) {
	rows := logins(p)
	if len(rows) == 0 {
		return
	}
	a.say("%s", a.console.Paint(header(p, len(rows)), cli.Bold))
	shared := a.shared()
	cells := make([][]string, len(rows))
	for i, row := range rows {
		cells[i] = line(p, i+1, row, shared)
	}
	a.console.Table([]string{"#", "Account", "Key", "Sign-in", "Source", "Identity", "Priority", "State"}, cells)
	a.say("")
}

// origin returns the source label for a credential.
func origin(row login) string {
	if row.account == nil {
		return row.outside
	}
	account := row.account
	switch {
	case account.GetKeyEnv() != "":
		return account.GetKeyEnv()
	case account.GetCredentialOrigin() == providerv1.Origin_ORIGIN_ENVIRONMENT, account.GetCredentialOrigin() == providerv1.Origin_ORIGIN_EXTERNAL:
		return account.GetCredentialSource()
	}
	return "icebath"
}

// signInWords returns a display label for an authentication method.
func signInWords(auth string) string {
	switch auth {
	case "":
		return "Nothing yet"
	case "api_key":
		return "API key"
	case "oauth":
		return "Signed in"
	case "aws_sigv4":
		return "AWS credentials"
	case "gcp_oauth":
		return "Google Cloud credentials"
	case "none":
		return "None needed"
	}
	return strings.ReplaceAll(auth, "_", " ")
}

// shared collects plugin-supplied status notes for shared environment variables.
func (a *auth) shared() map[string]string {
	notes := map[string]string{}
	for _, way := range a.signIns() {
		for variable, note := range way.GetShared() {
			notes[variable] = safe(note)
		}
	}
	return notes
}

// line formats a row in the auth list table.
func line(p *providerv1.Provider, index int, row login, shared map[string]string) []string {
	signedAs, priority, auth, state := "", "", "api_key", ""
	switch {
	case row.account != nil:
		account := row.account
		auth, signedAs, priority, state = account.GetAuth(), account.GetIdentity(), strconv.Itoa(int(account.GetPriority())), account.GetState()
		// Accounts borrowed from the default profile remain owned by that profile.
		if from := account.GetFromProfile(); from != "" {
			state += ", from profile " + from
		}
	case p.GetOutsideUsed():
		state = "In use"
	default:
		state = "On"
	}
	if row.account == nil && p.GetOutsideOrigin() == providerv1.Origin_ORIGIN_EXTERNAL {
		auth = "oauth"
	}
	source := origin(row)
	if note := shared[credentials.SourceName(source)]; note != "" {
		state += ", " + note
	}
	return []string{strconv.Itoa(index), row.title(), row.name(), signInWords(auth), source, signedAs, priority, state}
}

func (a *auth) remove(name, raw string) error {
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	index, row, refused := target(p, raw)
	if index == 0 {
		return a.fail("%s", refused)
	}
	if row.account == nil {
		return a.turnOutside(p, row.outside, false)
	}
	removed, err := a.service.RemoveAccount(a.ctx, &providerv1.RemoveAccountRequest{Profile: a.profile, Provider: p.GetName(), Account: row.account.GetName()})
	if err != nil {
		return a.fail("%s", rpcerr.Reason(a.ctx, err))
	}
	a.say("✓ %s", removed.GetSaid())
	if p.GetPinned() && p.GetAccount() == row.account.GetName() {
		after, err := a.provider(p.GetName())
		if err != nil {
			return err
		}
		if after.GetPinned() {
			a.say("%s now uses the account %s.", p.GetDisplayName(), provider.AccountTitle(after, after.GetAccount()))
		} else {
			a.say("%s now tries each of its accounts in order.", p.GetDisplayName())
		}
	}
	return nil
}

// outside lists external credentials or toggles a specific external source on or off.
func (a *auth) outside(name, raw, mode string) error {
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	if strings.TrimSpace(raw) == "" {
		var rows [][]string
		if source := p.GetOutsideSource(); source != "" {
			state := "On"
			if p.GetOutsideUsed() {
				state = "In use"
			}
			rows = append(rows, []string{login{outside: source}.name(), source, state})
		}
		for _, source := range p.GetIgnored() {
			rows = append(rows, []string{login{outside: source}.name(), source, "Off"})
		}
		if len(rows) == 0 {
			a.say("%s did not find any external keys or sign-ins.", p.GetDisplayName())
			return nil
		}
		a.console.Table([]string{"Name", "From", "State"}, rows)
		return nil
	}
	// Match by raw variable/program name or its derived auth key.
	source := ""
	for _, have := range append([]string{p.GetOutsideSource()}, p.GetIgnored()...) {
		named := credentials.SourceName(have)
		if named != "" && (strings.EqualFold(named, strings.TrimSpace(raw)) || login{outside: have}.name() == strings.ToLower(strings.TrimSpace(raw))) {
			source = named
		}
	}
	if source == "" {
		return a.fail("%s did not find an external key or sign-in named %q. Run `icebath auth outside %s` to list them.", p.GetName(), raw,
			p.GetName())
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "on":
		return a.turnOutside(p, source, true)
	case "off":
		return a.turnOutside(p, source, false)
	case "":
		return a.fail("Specify on or off after %s.", raw)
	}
	return a.fail("Expected on or off, got %q.", mode)
}

// turnOutside enables or disables an external credential source.
func (a *auth) turnOutside(p *providerv1.Provider, source string, on bool) error {
	source = credentials.SourceName(source)
	turned, err := a.service.SetOutside(a.ctx, &providerv1.SetOutsideRequest{Profile: a.profile, Provider: p.GetName(), Source: source, On: on})
	if err != nil {
		return a.fail("%s", rpcerr.Reason(a.ctx, err))
	}
	a.say("✓ %s", turned.GetSaid())
	if !on && config.EnvName(source) && os.Getenv(source) != "" {
		a.say("%s is still set in your shell, but %s ignores it.", source, p.GetDisplayName())
	}
	return nil
}

func (a *auth) use(name, raw string) error {
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	if strings.TrimSpace(raw) == "" {
		return a.fail("Specify an account or @rotate. Run `icebath auth list %s` to list accounts.", p.GetName())
	}
	account := providerconfig.Rotation
	if raw != providerconfig.Rotation {
		index, row, refused := target(p, raw)
		switch {
		case index == 0:
			return a.fail("%s", refused)
		case row.account == nil && len(p.GetAccounts()) > 0 && p.GetAccounts()[0].GetFromProfile() != "":
			return a.fail("%s comes from %s outside managed accounts and cannot be set as the default. %s tries it before accounts from profile %s.",
				row.name(), row.outside, p.GetDisplayName(), p.GetAccounts()[0].GetFromProfile())
		case row.account == nil:
			return a.fail("%s comes from %s outside managed accounts and cannot be set as the default. %s tries it after managed accounts in sequential mode.",
				row.name(), row.outside, p.GetDisplayName())
		}
		account = row.account.GetName()
	}
	if _, err := a.service.UseAccount(a.ctx, &providerv1.UseAccountRequest{Profile: a.profile, Provider: p.GetName(), Account: account}); err != nil {
		return a.fail("%s", rpcerr.Reason(a.ctx, err))
	}
	// A provider without its own accounts inherits the lender profile's active account.
	of := ""
	if accounts := p.GetAccounts(); len(accounts) > 0 && accounts[0].GetFromProfile() != "" {
		of = " in profile " + accounts[0].GetFromProfile()
	}
	if account == providerconfig.Rotation {
		a.say("✓ %s now rotates among accounts%s enabled for rotation.", p.GetDisplayName(), of)
		return nil
	}
	a.say("✓ %s now uses account %s%s. Existing sessions pinned to another account keep theirs.", p.GetDisplayName(), provider.AccountTitle(p, account), of)
	return nil
}

func (a *auth) rename(name, raw, to string) error {
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	index, row, refused := target(p, raw)
	switch {
	case index == 0:
		return a.fail("%s", refused)
	case row.account == nil:
		return a.fail("%s comes from %s rather than an icebath account, so it cannot be renamed.", row.name(), row.outside)
	}
	renamed, err := a.service.RenameAccount(a.ctx, &providerv1.RenameAccountRequest{Profile: a.profile, Provider: p.GetName(), Account: row.account.GetName(), Name: to})
	if err != nil {
		return a.fail("%s", rpcerr.Reason(a.ctx, err))
	}
	a.say("✓ Renamed %s account %s to %s.", p.GetDisplayName(), row.account.GetTitle(), renamed.GetAccount().GetTitle())
	return nil
}

func (a *auth) rotation(name string, args []string, onExhausted string) error {
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	if onExhausted = strings.ToLower(strings.TrimSpace(onExhausted)); onExhausted != "" {
		if onExhausted != providerconfig.Fail && onExhausted != providerconfig.Rotate {
			return a.fail("--on-exhausted takes fail or rotate, not %q.", onExhausted)
		}
		if _, err := a.service.SetOnExhausted(a.ctx, &providerv1.SetOnExhaustedRequest{
			Profile:  a.profile,
			Provider: p.GetName(),
			Policy:   onExhausted,
		}); err != nil {
			return a.fail("%s", rpcerr.Reason(a.ctx, err))
		}
		a.say("✓ On-exhausted behavior is now %s for %s.", map[string]string{providerconfig.Fail: "Stop", providerconfig.Rotate: "Switch"}[onExhausted],
			p.GetDisplayName())
	}
	mode := strings.ToLower(strings.TrimSpace(strs.First(args)))
	targets := args[min(len(args), 1):]
	switch {
	case mode == "" && onExhausted != "":
		return nil
	case mode == "":
		a.say("%s", a.console.Paint(header(p, len(p.GetAccounts())), cli.Bold))
		var rows [][]string
		for _, account := range p.GetAccounts() {
			state := "Off"
			if account.GetRotate() {
				state = "On"
			}
			rows = append(rows, []string{account.GetTitle(), account.GetName(), state})
		}
		if len(rows) == 0 {
			a.say("%s has no accounts yet. Add an account with `icebath auth add %s`.", p.GetDisplayName(), p.GetName())
			return nil
		}
		a.console.Table([]string{"Account", "Key", "Rotation"}, rows)
		return nil
	case mode != "on" && mode != "off":
		return a.fail("Invalid rotation mode %q (use on or off).", mode)
	}
	on := mode == "on"
	if len(targets) == 0 && !on {
		if !p.GetRotate() {
			a.say("%s is not using account rotation.", p.GetDisplayName())
			return nil
		}
		keep := p.GetUsing()
		if keep == "" {
			return a.fail("No %s account is ready to set as default. Select an account with `icebath auth use %s <account>`.", p.GetName(), p.GetName())
		}
		if _, err := a.service.UseAccount(a.ctx, &providerv1.UseAccountRequest{Profile: a.profile, Provider: p.GetName(), Account: keep}); err != nil {
			return a.fail("%s", rpcerr.Reason(a.ctx, err))
		}
		a.say("✓ %s stopped rotating and now uses %s. Per-account rotation flags are preserved if you re-enable rotation.", p.GetDisplayName(),
			provider.AccountTitle(p, keep))
		return nil
	}
	if len(targets) == 0 {
		for _, account := range p.GetAccounts() {
			targets = append(targets, account.GetName())
		}
	}
	for _, raw := range targets {
		index, row, refused := target(p, raw)
		if index == 0 || row.account == nil {
			return a.fail("%s", cmp.Or(refused, "Only managed icebath accounts can participate in rotation."))
		}
		turned, err := a.service.SetTurns(a.ctx, &providerv1.SetTurnsRequest{Profile: a.profile, Provider: p.GetName(), Account: row.account.GetName(), On: on})
		if err != nil {
			return a.fail("%s", rpcerr.Reason(a.ctx, err))
		}
		a.say("✓ %s", turned.GetSaid())
	}
	return nil
}

func (a *auth) reset(name, raw string) error {
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	if strings.TrimSpace(raw) == "" {
		cleared, err := a.service.Reset(a.ctx, &providerv1.ResetRequest{Profile: a.profile, Provider: p.GetName()})
		if err != nil {
			return a.fail("%s", rpcerr.Reason(a.ctx, err))
		}
		a.say("✓ Cleared cached limits on %s for %s.", strs.Count(int(cleared.GetCleared()), "account"), p.GetName())
		return nil
	}
	index, row, refused := target(p, raw)
	if index == 0 || row.account == nil {
		return a.fail("%s", cmp.Or(refused, "Only managed icebath accounts have cached limits to clear."))
	}
	if _, err := a.service.Reset(a.ctx, &providerv1.ResetRequest{Profile: a.profile, Provider: p.GetName(), Account: row.account.GetName()}); err != nil {
		return a.fail("%s", rpcerr.Reason(a.ctx, err))
	}
	a.say("✓ Cleared cached limits for %s account %s.", p.GetName(), row.account.GetTitle())
	return nil
}

func (a *auth) priority(name, raw, place string) error {
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	index, row, refused := target(p, raw)
	if index == 0 || row.account == nil {
		return a.fail("%s", cmp.Or(refused, "Only managed icebath accounts have a priority."))
	}
	n, err := strconv.Atoi(strings.TrimSpace(place))
	if err != nil {
		return a.fail("Priority must be an integer, not %q.", place)
	}
	return a.move(p.GetName(), row.account.GetName(), n)
}

func (a *auth) refresh(name, raw string) error {
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	rows := logins(p)
	var index int
	var row login
	switch {
	case len(rows) == 0:
		return a.fail("%s has no accounts. Add an account with `icebath auth add %s`.", p.GetName(), p.GetName())
	case strings.TrimSpace(raw) == "" && len(rows) != 1:
		return a.fail("%s has %s. Specify the account number or name to refresh, or run `icebath auth list %s` to list them.", p.GetName(),
			strs.Count(len(rows), "account"), p.GetName())
	case strings.TrimSpace(raw) == "":
		index, row = 1, rows[0]
	default:
		var refused string
		if index, row, refused = target(p, raw); index == 0 {
			return a.fail("%s", refused)
		}
	}
	account, label := "", row.name()
	switch {
	case row.account != nil:
		account, label = row.account.GetName(), row.account.GetTitle()
	case !p.GetOutsideUsed():
		return a.fail("%s is not active on %s, so there is nothing to refresh.", row.outside, p.GetName())
	}
	renewed, err := a.service.Renew(a.ctx, &providerv1.RenewRequest{Profile: a.profile, Provider: p.GetName(), Account: account})
	if err != nil {
		if failure, ok := errors.AsType[*connect.Error](err); ok && failure.Code() == connect.CodeUnimplemented {
			return a.fail("%s account %s does not support token refresh.", p.GetName(), label)
		}
		return a.fail("Failed to refresh %s account %s: %s. Sign in again with `icebath auth add %s --type oauth`.",
			p.GetDisplayName(), label, strings.TrimSuffix(rpcerr.Reason(a.ctx, err), "."), p.GetName())
	}
	status := cmp.Or(renewed.GetAccount().GetStatus(), "ready")
	if status == "ready" {
		a.say("✓ Refreshed credentials for %s account %s.", p.GetName(), label)
		return nil
	}
	a.say("Loaded latest credentials for %s account %s (status: %s).", p.GetName(), label, strings.ReplaceAll(status, "_", " "))
	return nil
}

func (a *auth) status(name string) error {
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	// Verify live credentials when the provider is enabled (disabled providers only report cached state).
	a.off(p)
	status, err := a.service.Status(a.ctx, &providerv1.StatusRequest{Profile: a.profile, Provider: p.GetName(), Check: !p.GetDisabled()})
	if err != nil {
		return a.fail("%s", rpcerr.Reason(a.ctx, err))
	}
	if !status.GetLoggedIn() {
		a.say("%s is not signed in. %s", p.GetDisplayName(), cmp.Or(term.StripTags(term.SanitizeDisplay(status.GetError())), "Add an account with `icebath auth add "+p.GetName()+"`."))
	} else {
		a.say("✓ %s is signed in.", p.GetDisplayName())
	}
	for _, detail := range status.GetDetails() {
		a.say("  %s: %s", detail.GetName(), detail.GetValue())
	}
	if !status.GetLoggedIn() {
		a.leftOut(p)
	}
	return nil
}

// logout signs out of the provider's active account, or all accounts and external sources with --all.
func (a *auth) logout(name string, all bool) error {
	name = strings.TrimSpace(name)
	answer, err := a.service.SignOut(a.ctx, &providerv1.SignOutRequest{Profile: a.profile, Provider: name, All: all})
	if err != nil {
		reason := strings.TrimSpace(rpcerr.Reason(a.ctx, err))
		if name == "" {
			return a.fail("%s", reason)
		}
		// Distinguish unknown providers from rotating providers that cannot sign out of a single default account.
		switch p, spec, specs, failed := a.find(name); {
		case failed != nil:
		case p == nil && spec == nil:
			return a.unknown(name, specs)
		case p != nil && !all && p.GetRotate():
			return a.fail("%s Remove one account with `icebath auth remove %s <target>`, or every account with `icebath logout %s --all`.",
				reason, p.GetName(), p.GetName())
		}
		return a.fail("%s", reason)
	}
	a.say("%s", answer.GetSaid())
	if len(answer.GetReset_()) > 0 {
		a.say("Connect another provider with `icebath auth add <provider>`.")
	}
	return nil
}

// interactive displays all credentials and prompts for an account action.
func (a *auth) interactive() error {
	a.say("%s", a.console.Paint("Your accounts", cli.Bold))
	a.say("")
	if err := a.list(""); err != nil {
		return err
	}
	a.clouds()
	choice, ok := a.console.Choose("What do you want to do?", []string{"Add an account", "Remove an account", "Clear a provider's account limits"})
	if !ok {
		return nil
	}
	switch choice {
	case 0:
		return a.interactiveAdd()
	case 1:
		return a.interactiveRemove()
	}
	p, ok, err := a.pick("Select provider to clear limits")
	if err != nil || !ok {
		return err
	}
	return a.reset(p, "")
}

// clouds prints status details for providers using external cloud credential chains.
func (a *auth) clouds() {
	listed, err := a.service.List(a.ctx, &providerv1.ListRequest{Profile: a.profile})
	if err != nil {
		return
	}
	for _, p := range listed.GetProviders() {
		if len(p.GetAccounts()) > 0 || p.GetCredentialOrigin() != providerv1.Origin_ORIGIN_EXTERNAL {
			continue
		}
		status, err := a.service.Status(a.ctx, &providerv1.StatusRequest{Profile: a.profile, Provider: p.GetName()})
		if err != nil || len(status.GetDetails()) == 0 {
			continue
		}
		a.say("%s, signed in by %s:", p.GetName(), p.GetCredentialSource())
		for _, detail := range status.GetDetails() {
			a.say("  %s: %s", detail.GetName(), detail.GetValue())
		}
		a.say("")
	}
}

// pick lists available kinds and configured providers, then prompts for a provider name.
func (a *auth) pick(prompt string) (string, bool, error) {
	providers, specs, err := a.state()
	if err != nil {
		return "", false, err
	}
	var kinds, names []string
	for _, spec := range specs {
		kinds = append(kinds, spec.GetName())
	}
	for _, p := range providers {
		names = append(names, p.GetName())
	}
	slices.Sort(kinds)
	a.say("\nKinds you can add: %s", strings.Join(kinds, ", "))
	if len(names) > 0 {
		a.say("Providers in this profile: %s", strings.Join(names, ", "))
	}
	typed, ok := a.console.Input(prompt + ": ")
	return strings.TrimSpace(typed), ok, nil
}

func (a *auth) interactiveAdd() error {
	name, ok, err := a.pick("Provider to add an account to")
	if err != nil || !ok {
		return err
	}
	_, spec, specs, err := a.find(name)
	if err != nil {
		return err
	}
	if spec == nil {
		return a.unknown(name, specs)
	}
	opts := adding{kind: credentials.APIKey, priority: -1}
	if a.method(spec.GetName(), credentials.OAuth, false) != nil {
		if !spec.GetKeyed() {
			opts.kind = credentials.OAuth
		} else {
			a.say("\n%s accepts an API key or OAuth sign-in.", spec.GetName())
			a.say("  1. Paste an API key")
			a.say("  2. Sign in via browser")
			choice, ok := a.console.Input("Number [1/2]: ")
			if !ok {
				return nil
			}
			if strings.TrimSpace(choice) == "2" {
				opts.kind = credentials.OAuth
			}
		}
	}
	return a.add(name, opts)
}

func (a *auth) interactiveRemove() error {
	name, ok, err := a.pick("Provider to remove an account from")
	if err != nil || !ok {
		return err
	}
	p, err := a.provider(name)
	if err != nil {
		return err
	}
	rows := logins(p)
	if len(rows) == 0 {
		a.say("%s has no accounts to remove.", p.GetName())
		return nil
	}
	a.group(p)
	typed, ok := a.console.Input("Account number or name to remove (empty to cancel): ")
	if !ok || strings.TrimSpace(typed) == "" {
		return nil
	}
	return a.remove(p.GetName(), typed)
}
