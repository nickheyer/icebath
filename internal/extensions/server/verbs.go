package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorserver "github.com/lotekrelay/icebath/v2/internal/doctor/server"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/slash/views"
	extensionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs handles /extensions slash commands, caching pending review tokens for two-step confirmation.
type Verbs struct {
	service *service
	checks  *doctor.Doctor
	doctor  *doctorserver.Verbs
	mu      sync.Mutex
	// Pending confirmation tokens keyed by profile, verb, and target.
	waiting map[string]waiting
}

// waiting stores a pending confirmation token and its expiration time.
type waiting struct {
	token   string
	expires time.Time
}

// Confirmation tokens expire after 30 minutes to match the host cache TTL.
const waitLife = 30 * time.Minute

// Usage summarizes the /extensions subcommand syntax.
const Usage = "[@profile] [list] | show <extension> | catalog | install|add <source> [yes] | <source> | updates | " +
	"update <extension>|all [yes] | on|off <extension> | idle [extension] [pause|resume <task>] | signins [extension] | " +
	"signin|signout|refresh <extension>:<client> | presence [name ...] | remove <extension> [--purge] | verify|restart <extension> | " +
	"pack show|install|export|list|remove ... | pack <source> | validate <folder or pack> | doctor [fix] [live] | " +
	"project [show|allow|on|off|forget <name> | set <name> <setting> [value]] | help"

// Help text returned by /extensions help.
const guide = "**/extensions**: find, install, and manage this profile's extensions. Start with `@profile` to manage another profile's.\n" +
	"\n" +
	"  `/extensions`                     List extensions and their status\n" +
	"  `/extensions show <extension>`    Show features and permissions (the extension's name alone does the same)\n" +
	"  `/extensions catalog`             Browse available extensions (`/extensions install` alone does the same)\n" +
	"  `/extensions install <source>`    Preview an install (append yes to install, or --anyway to override scan findings)\n" +
	"  `/extensions <source>`            Preview an install of a catalog name, owner/repo, git URL, or directory (`add` works as `install`)\n" +
	"  `/extensions updates`             Check for updates (`/extensions update` alone does the same)\n" +
	"  `/extensions update <extension>`  Preview an update (append yes to apply it)\n" +
	"  `/extensions update all`          List every available update (append yes to apply those that need no review)\n" +
	"  `/extensions idle [extension]`    List idle tasks (pause|resume <task> after the extension name to pause or resume one)\n" +
	"  `/extensions signins [extension]` List the OAuth sign-ins extensions declare\n" +
	"  `/extensions signin <extension>:<client>`   Sign in to an extension's OAuth client in the browser\n" +
	"  `/extensions signout|refresh <extension>:<client>`  Remove or refresh a stored extension sign-in\n" +
	"  `/extensions presence [name ...]` Check whether the programs catalog extensions drive are installed (no names: picks for new users)\n" +
	"  `/extensions on|off <extension>`  Enable or disable an extension\n" +
	"  `/extensions remove <extension>`  Remove an extension (--purge also deletes its data and settings)\n" +
	"  `/extensions verify <extension>`  Compare files with the installed version\n" +
	"  `/extensions restart <extension>` Restart extension code\n" +
	"  `/extensions pack show <file or HTTPS URL>`     Preview a pack's extensions and changes (`/extensions pack <source>` does the same)\n" +
	"  `/extensions pack install <file or HTTPS URL>`  Preview, then append yes to install (--with <name> confirms an extension, --anyway <name> overrides scan findings)\n" +
	"  `/extensions pack export [name] [--on] [--to <file>]`  Export extensions, settings, and skills as a pack\n" +
	"  `/extensions pack list`           List installed packs and missing components\n" +
	"  `/extensions pack remove <name>`  Preview removal (append yes to confirm, --take to also remove components used only by this pack)\n" +
	"  `/extensions validate <folder or pack>`  Check for installation errors and warnings\n" +
	"  `/extensions doctor [fix] [live]`  Diagnose installed extensions and apply available repairs\n" +
	"  `/extensions project`             List this project's extensions and their status\n" +
	"  `/extensions project show|allow|on|off|forget <name>`  View permissions, approve current files, enable, disable, or revoke approval\n" +
	"  `/extensions project set <name> <setting> [value]`     Set a project extension setting (omit value to restore default)"

// Options of the subcommands that install, update or change one extension.
var changeOptions = slash.Options{Flags: "yes anyway purge", Values: "ref"}

// Run executes a /extensions subcommand against cfg; folder specifies the active session working directory if any. An "@profile"
// prefix runs it against that profile instead, when the connection may reach it.
func (v *Verbs) Run(ctx context.Context, cfg *config.Config, folder, line string) (string, error) {
	if named, rest := profile.Split(line); named != "" {
		reached, err := views.Profile(ctx, cfg, named)
		if err != nil {
			return "", err
		}
		cfg, line = reached, rest
	}
	all, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	verb, words := "", all
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
	}
	if verb == "add" {
		verb = "install"
	}
	parse := func(takes slash.Options) (slash.Given, error) {
		return slash.Parse("extensions", verb, Usage, takes, line, words)
	}
	if what := changing(verb, words); what != "" {
		if err := held(ctx, what); err != nil {
			return "", err
		}
	}
	switch {
	case verb == "" || verb == "list":
		return v.list(cfg), nil
	case slash.Helping(verb):
		return guide, nil
	case verb == "pack" || verb == "packs":
		return v.pack(ctx, cfg, line, words)
	case verb == "validate":
		given, err := parse(slash.Options{Raw: 0})
		if err != nil {
			return "", err
		}
		return v.validate(ctx, cfg, given)
	case verb == "doctor":
		return v.checkup(ctx, cfg, line, words)
	case verb == "project" || verb == "projects":
		return v.project(ctx, cfg, folder, line, words)
	case verb == "catalog", verb == "install" && len(words) == 0:
		return v.catalog(ctx, cfg)
	case verb == "updates", verb == "update" && len(words) == 0:
		return v.updates(ctx, cfg)
	case verb == "idle":
		return v.idle(cfg, words)
	case verb == "signins":
		return v.signIns(cfg, words)
	case verb == "signin" || verb == "signout" || verb == "refresh":
		return v.signIn(ctx, cfg, verb, words)
	case verb == "presence":
		return v.presence(ctx, cfg, words), nil
	}
	switch verb {
	case "install", "update", "show", "on", "off", "remove", "verify", "restart":
	default:
		if e, ok := v.service.host.Extension(cfg, verb); ok {
			return v.show(cfg, e.Name), nil
		}
		if !v.source(ctx, cfg, all[0].Text) {
			return "", slash.Wrong("extensions", Usage, "Unknown /extensions subcommand "+strs.Typed(verb)+". Run /extensions help for usage.")
		}
		// A word that names no subcommand and no installed extension, but names a source, previews installing it.
		if err := held(ctx, "install"); err != nil {
			return "", err
		}
		given, err := slash.Parse("extensions", "install", Usage, changeOptions, line, all)
		if err != nil {
			return "", err
		}
		return v.install(ctx, cfg, given)
	}
	given, err := parse(changeOptions)
	if err != nil {
		return "", err
	}
	switch verb {
	case "install":
		return v.install(ctx, cfg, given)
	case "update":
		return v.update(ctx, cfg, given)
	}
	name, err := given.One("Specify one extension from /extensions list.")
	if err != nil {
		return "", err
	}
	return v.one(ctx, cfg, verb, name, given)
}

// source reports whether word names something /extensions install takes: an owner/repo, a git URL or a directory (each holds a slash,
// or starts with a tilde), or the name of a catalog entry of cfg's profile.
func (v *Verbs) source(ctx context.Context, cfg *config.Config, word string) bool {
	if strings.ContainsAny(word, `/\`) || strings.HasPrefix(word, "~") {
		return true
	}
	entries, _, _ := v.service.host.Offered(ctx, cfg, false)
	return slices.ContainsFunc(entries, func(e extensions.Entry) bool { return strings.EqualFold(e.Name, word) })
}

// checkup delegates /extensions doctor subcommands to the doctor command handler for checks prefixed with extensions.
func (v *Verbs) checkup(ctx context.Context, cfg *config.Config, line string, words []strs.Word) (string, error) {
	rest := ""
	if len(words) > 0 {
		rest = line[words[0].Start:]
	}
	if strings.Contains(rest, "/") || slash.Helping(strings.TrimSpace(rest)) {
		return v.doctor.Run(ctx, cfg, rest)
	}
	live := slices.ContainsFunc(strings.Fields(strings.ToLower(rest)), func(word string) bool { return word == "live" })
	plan, err := v.checks.Plan(cfg, doctor.Ask{Live: true})
	if err != nil {
		return "", err
	}
	var names []string
	for _, check := range plan {
		if strings.HasPrefix(check.Name, "extensions.") && (live || check.Reach != doctor.Live) {
			names = append(names, check.Name)
		}
	}
	return v.doctor.Run(ctx, cfg, strings.TrimSpace(strings.Join(names, " ")+" "+rest))
}

// waitKey returns the cache key for a pending confirmation token.
func waitKey(cfg *config.Config, verb, named string) string {
	return cfg.Profile() + "|" + verb + "|" + named
}

// keep stores a confirmation token and prunes expired entries.
func (v *Verbs) keep(cfg *config.Config, verb, named, token string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.waiting == nil {
		v.waiting = map[string]waiting{}
	}
	for key, w := range v.waiting {
		if time.Now().After(w.expires) {
			delete(v.waiting, key)
		}
	}
	v.waiting[waitKey(cfg, verb, named)] = waiting{token: token, expires: time.Now().Add(waitLife)}
}

// taken consumes and returns a valid pending confirmation token, or empty if missing or expired.
func (v *Verbs) taken(cfg *config.Config, verb, named string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	key := waitKey(cfg, verb, named)
	w, ok := v.waiting[key]
	delete(v.waiting, key)
	if !ok || time.Now().After(w.expires) {
		return ""
	}
	return w.token
}

// list formats all installed profile extensions and their status.
func (v *Verbs) list(cfg *config.Config) string {
	listed := v.service.list(cfg)
	if len(listed.GetExtensions()) == 0 {
		return "No extensions installed. Use /extensions catalog to browse, or /extensions install <source> to install an extension."
	}
	on := 0
	var out strings.Builder
	for _, e := range listed.GetExtensions() {
		if e.GetOn() {
			on++
		}
		fmt.Fprintf(&out, "- **%s** %s: %s", e.GetTitle(), e.GetVersion(), e.GetStandingLabel())
		if e.GetName() != e.GetTitle() {
			fmt.Fprintf(&out, " · %s", e.GetName())
		}
		out.WriteString("\n")
	}
	head := fmt.Sprintf("**Extensions** (%s, %d enabled)", strs.Count(len(listed.GetExtensions()), "extension"), on)
	if listed.GetSafe() {
		head += "\nSafe mode is enabled; extensions are not loaded."
	}
	return head + "\n" + strings.TrimSpace(out.String())
}

// show formats detailed information, status, capabilities, and source for a single extension.
func (v *Verbs) show(cfg *config.Config, name string) string {
	var e *extensionsv1.Extension
	listed := v.service.list(cfg)
	for _, item := range listed.GetExtensions() {
		if item.GetName() == name {
			e = item
		}
	}
	if e == nil {
		return "Extension " + name + " not found."
	}
	var out strings.Builder
	fmt.Fprintf(&out, "**%s** %s: %s\n", e.GetTitle(), e.GetVersion(), e.GetStandingLabel())
	for _, problem := range []string{e.GetProblem(), e.GetFailed()} {
		if problem != "" {
			out.WriteString("✗ " + strs.Full(problem) + "\n")
		}
	}
	if d := e.GetDescription(); d != "" {
		out.WriteString(strs.Full(d) + "\n")
	}
	for _, kind := range e.GetAdds() {
		names := kind.GetNames()
		if kind.GetSlash() {
			names = slices.Clone(names)
			for i := range names {
				names[i] = "/" + names[i]
			}
		}
		if len(names) > 0 {
			fmt.Fprintf(&out, "Adds %s: %s\n", strs.Plural(kind.GetNoun()), strings.Join(names, ", "))
		}
	}
	if grants := e.GetGrants(); len(grants) > 0 {
		out.WriteString("Permissions:\n")
		for _, grant := range grants {
			out.WriteString("- " + grant + "\n")
		}
	}
	if missing := e.GetMissing(); len(missing) > 0 {
		out.WriteString("Requires " + strs.And(missing) + ".\n")
	}
	if packs := e.GetPacks(); len(packs) > 0 {
		out.WriteString("Included in pack " + strs.And(packs) + ".\n")
	}
	if update := e.GetUpdate(); update != nil {
		out.WriteString("Update available (" + update.GetFrom() + " -> " + update.GetTo() +
			"): `/extensions update " + name + "`\n")
	}
	out.WriteString(from(e))
	return strings.TrimSpace(out.String())
}

// from formats the installation source of an extension.
func from(e *extensionsv1.Extension) string {
	var where string
	switch e.GetSource() {
	case extensions.FromCatalog:
		where = "From the catalog"
	case extensions.FromGit:
		where = "From " + e.GetUrl()
		if ref := e.GetRef(); ref != "" {
			where += " at " + ref
		}
	case extensions.FromFolder:
		where = "Copied from " + e.GetUrl()
	default:
		return "Added manually to the extensions directory."
	}
	if commit := e.GetCommit(); commit != "" {
		where += ", commit " + commit
	}
	return where + "."
}

// catalog lists available catalog extensions grouped by category.
func (v *Verbs) catalog(ctx context.Context, cfg *config.Config) (string, error) {
	host := v.service.host
	entries, _, err := host.Offered(ctx, cfg, false)
	var out strings.Builder
	shelf := ""
	for _, e := range extensions.ByShelf(entries) {
		if e.Category != shelf {
			shelf = e.Category
			fmt.Fprintf(&out, "\n**%s**\n", strs.Capital(shelf))
		}
		line := fmt.Sprintf("- **%s** %s (%s)", cmp.Or(e.Title, e.Name), e.Version, e.Tier)
		if host.Has(cfg, e.Name) {
			line += " (installed)"
		} else if problem := e.Problem(); problem != "" {
			line += " (unavailable: " + strs.Sentence(problem) + ")"
		}
		if e.Description != "" {
			line += "\n  " + strs.Full(e.Description) + " `/extensions install " + e.Name + "`"
		}
		out.WriteString(line + "\n")
	}
	text := strings.TrimSpace(out.String())
	switch {
	case err != nil && text == "":
		return "", err
	case err != nil:
		text = strs.Full(err.Error()) + "\n\n" + text
	case text == "":
		text = "The catalog is empty. /extensions install also accepts owner/repo, a git URL, or a local directory."
	}
	return text, nil
}

// reviewed formats an extension install or update preview for user confirmation.
func reviewed(r *extensions.Review) string {
	m := r.Manifest
	var out strings.Builder
	fmt.Fprintf(&out, "**%s** %s", cmp.Or(m.Title, m.Name), m.Version)
	if r.Record.URL != "" {
		fmt.Fprintf(&out, " from %s", r.Record.URL)
	}
	if r.Record.Commit != "" {
		fmt.Fprintf(&out, " at %s", r.Record.Commit)
	}
	if r.Record.Tier != "" {
		fmt.Fprintf(&out, " (%s in catalog)", r.Record.Tier)
	}
	out.WriteString("\n")
	if m.Description != "" {
		out.WriteString(strs.Full(m.Description) + "\n")
	}
	if r.Replaces != nil && r.Replaces.Manifest != nil {
		fmt.Fprintf(&out, "Replaces version %s.\n", strs.Filled(r.Replaces.Manifest.Version, "unversioned"))
	}
	if len(r.Grants) > 0 {
		out.WriteString("Permissions:\n")
		for _, grant := range r.Grants {
			out.WriteString("- " + grant + "\n")
		}
	}
	if r.Widened {
		out.WriteString("⚠ Requests broader permissions than the installed version.\n")
	}
	if r.Builds {
		out.WriteString("Built from Go source using your local Go toolchain during install.\n")
	}
	for _, need := range r.Missing {
		fmt.Fprintf(&out, "Requires %s (unset): set it in your keys file.\n", need.Name)
	}
	for _, note := range r.Notes {
		out.WriteString("Note: " + strs.Full(note) + "\n")
	}
	switch {
	case r.Dangerous:
		out.WriteString("✗ Security scan found dangerous code:\n" + r.Report + "\n")
	case r.Caution:
		out.WriteString("⚠ Security scan warnings:\n" + r.Report + "\n")
	}
	return out.String()
}

// install previews an extension source, or completes installation when confirmed with yes.
func (v *Verbs) install(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	yes := given.Has("yes") || len(given.Words) > 1 && strings.EqualFold(given.Words[len(given.Words)-1], "yes")
	words := given.Words
	if yes && len(words) > 0 && strings.EqualFold(words[len(words)-1], "yes") {
		words = words[:len(words)-1]
	}
	if len(words) != 1 {
		return "", given.Wrong("Specify one source: a catalog name, owner/repo, a git URL, or a directory.")
	}
	source, ref := words[0], given.Value("ref")
	named := source + "@" + ref
	host := v.service.host
	if yes {
		if token := v.taken(cfg, "install", named); token != "" {
			e, err := host.Install(ctx, cfg, token, nil, given.Has("anyway"))
			if err != nil {
				return "", err
			}
			return installed(e, false) + hint(host.Activate(ctx, cfg, e.Name)), nil
		}
	}
	r, err := host.Inspect(ctx, cfg, source, ref)
	if err != nil {
		return "", err
	}
	v.keep(cfg, "install", named, r.Token)
	return reviewed(r) + "\n" + agree("/extensions install "+source, ref, r), nil
}

// agree returns confirmation instructions for an install or update review.
func agree(command, ref string, r *extensions.Review) string {
	if ref != "" {
		command += " --ref " + ref
	}
	if r.Dangerous {
		return "Install only if you trust the source: `" + command + " yes --anyway`."
	}
	return "Run `" + command + " yes` to confirm and install."
}

// installed formats the final status message after an install or update.
func installed(e *extensions.Extension, update bool) string {
	title := e.Title()
	version := ""
	if e.Manifest != nil {
		version = e.Manifest.Version
	}
	switch {
	case update && version != "":
		return "Updated " + title + " to " + version + "."
	case update:
		return "Updated " + title + "."
	case !e.On:
		return "Installed " + strings.TrimSpace(title+" "+version) + " (disabled)."
	}
	return "Installed " + strings.TrimSpace(title+" "+version) + " (enabled)."
}

// updates checks for newer versions of all installed profile extensions.
func (v *Verbs) updates(ctx context.Context, cfg *config.Config) (string, error) {
	found, err := v.service.host.CheckUpdates(ctx, cfg)
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(found)) {
		lines = append(lines, "- "+name+": "+found[name].From+" -> "+found[name].To+
			" (`/extensions update "+name+"`)")
	}
	text := "All extensions are up to date."
	if len(lines) > 0 {
		text = "**Updates available**\n" + strings.Join(lines, "\n")
	}
	if err != nil {
		text = strs.Full(err.Error()) + "\n" + text
	}
	return text, nil
}

// update previews an extension update, or applies it when confirmed with yes.
func (v *Verbs) update(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	words := given.Words
	yes := given.Has("yes")
	if len(words) > 1 && strings.EqualFold(words[len(words)-1], "yes") {
		words, yes = words[:len(words)-1], true
	}
	if len(words) != 1 {
		return "", given.Wrong("Specify one extension from /extensions list.")
	}
	name := words[0]
	host := v.service.host
	if strings.EqualFold(name, "all") {
		return v.updateAll(ctx, cfg, yes), nil
	}
	if yes {
		if token := v.taken(cfg, "update", name); token != "" {
			e, err := host.Install(ctx, cfg, token, nil, given.Has("anyway"))
			if err != nil {
				return "", err
			}
			return installed(e, true) + hint(host.Activate(ctx, cfg, e.Name)), nil
		}
	}
	r, err := host.Update(ctx, cfg, name)
	if err != nil {
		return "", err
	}
	v.keep(cfg, "update", name, r.Token)
	return reviewed(r) + "\n" + agree("/extensions update "+name, "", r), nil
}

// one executes single-extension actions: show, on, off, remove, verify, or restart.
func (v *Verbs) one(ctx context.Context, cfg *config.Config, verb, name string, given slash.Given) (string, error) {
	host := v.service.host
	e, ok := host.Extension(cfg, name)
	if !ok {
		return "", errors.New("Extension " + name + " not found. Run /extensions to list installed extensions.")
	}
	title := e.Title()
	switch verb {
	case "show":
		return v.show(cfg, name), nil
	case "on", "off":
		if err := host.Turn(cfg, name, verb == "on"); err != nil {
			return "", err
		}
		if verb == "on" {
			return "Enabled " + title + ". New additions apply on the next session reply." + hint(host.Activate(ctx, cfg, name)), nil
		}
		return "Disabled " + title + ". Active sessions will stop using it.", nil
	case "remove":
		if err := host.Remove(cfg, name, given.Has("purge")); err != nil {
			return "", err
		}
		if given.Has("purge") {
			return "Removed " + title + " along with its data and settings.", nil
		}
		return "Removed " + title + " (preserved its settings and data for future reinstalls).", nil
	case "verify":
		same, why, err := host.Check(cfg, name)
		if err != nil {
			return "", err
		}
		if !same {
			return title + ": " + strs.Full(why) + " Update it to restore the original files.", nil
		}
		return title + " matches the installed files.", nil
	}
	if err := host.Restart(cfg, name); err != nil {
		return "", err
	}
	return "Restarted " + title + ".", nil
}

// pack handles /extensions pack subcommands (show, install, export, list, remove). A first word that is none of them is the source
// of a pack to show.
func (v *Verbs) pack(ctx context.Context, cfg *config.Config, line string, words []strs.Word) (string, error) {
	verb := "list"
	if len(words) > 0 {
		switch first := strings.ToLower(words[0].Text); first {
		case "list", "export", "remove", "show", "install":
			verb, words = first, words[1:]
		default:
			verb = "show"
		}
	}
	given, err := slash.Parse("extensions", "pack "+verb, Usage, slash.Options{Flags: "yes on take", Values: "to", Lists: "with anyway"}, line,
		words)
	if err != nil {
		return "", err
	}
	host := v.service.host
	switch verb {
	case "list":
		return v.packs(cfg), nil
	case "export":
		name := strings.Join(given.Words, " ")
		text, left, err := host.ExportPack(cfg, name, given.Has("on"))
		if err != nil {
			return "", err
		}
		said := "```yaml\n" + strings.TrimSpace(string(text)) + "\n```"
		if path := given.Value("to"); path != "" {
			written, err := writePack(path, text)
			if err != nil {
				return "", err
			}
			said = "Exported pack to " + written + "."
		}
		for _, why := range left {
			said += "\nExcluded: " + strs.Sentence(why)
		}
		return said, nil
	case "remove":
		return v.removePack(ctx, cfg, given)
	}
	named := given.Words
	yes := given.Has("yes")
	if len(named) > 1 && strings.EqualFold(named[len(named)-1], "yes") {
		named, yes = named[:len(named)-1], true
	}
	if len(named) != 1 {
		return "", given.Wrong("Specify one pack by absolute file path or HTTPS URL.")
	}
	source := named[0]
	if verb == "install" && yes {
		if token := v.taken(cfg, "pack", source); token != "" {
			steps, err := host.InstallPack(ctx, cfg, token, extensions.PackAnswer{Agreed: given.All("with"), Anyway: given.All("anyway")})
			if err != nil {
				return "", err
			}
			return stepped(steps), nil
		}
	}
	r, err := host.Pack(ctx, cfg, source)
	if err != nil {
		return "", err
	}
	v.keep(cfg, "pack", source, r.Token)
	return packed(r) + "\n" + packAgree(source, r), nil
}

// packed formats a pack review showing included extensions, permissions, setting changes, and skills.
func packed(r *extensions.PackReview) string {
	var out strings.Builder
	fmt.Fprintf(&out, "**%s** %s", r.Pack.Name, r.Pack.Version)
	if r.Pack.Author != "" {
		fmt.Fprintf(&out, " by %s", r.Pack.Author)
	}
	out.WriteString("\n")
	if r.Pack.Description != "" {
		out.WriteString(strs.Full(r.Pack.Description) + "\n")
	}
	out.WriteString("\n**Extensions**\n")
	for _, part := range r.Parts {
		pin := part.Entry.Ref
		switch {
		case part.Problem != "":
			fmt.Fprintf(&out, "- ✗ %s at %s: %s\n", part.Entry.Shown(), pin, part.Problem)
		case part.Installed != nil:
			fmt.Fprintf(&out, "- ✓ %s at %s: already installed\n", part.Title(), pin)
		default:
			tier := ""
			if part.Review.Record.Tier != "" {
				tier = ", " + part.Review.Record.Tier + " in catalog"
			}
			fmt.Fprintf(&out, "- **%s** %s at %s (%s%s)\n", part.Title(), part.Review.Manifest.Version, pin, part.Name(), tier)
			for _, grant := range part.Review.Grants {
				out.WriteString("  - " + grant + "\n")
			}
			for _, note := range part.Review.Notes {
				out.WriteString("  - Note: " + strs.Full(note) + "\n")
			}
			for _, need := range part.Review.Missing {
				fmt.Fprintf(&out, "  - Requires %s (unset): set it in your keys file.\n", need.Name)
			}
			for _, ask := range part.Asks {
				out.WriteString("  - ⚠ Requires confirmation: " + ask + "\n")
			}
		}
	}
	if len(r.Settings) > 0 {
		out.WriteString("\n**Settings**\n")
		for _, s := range r.Settings {
			switch {
			case s.Problem != "":
				fmt.Fprintf(&out, "- ✗ %s for %s: %s\n", s.Title, s.Extension, s.Problem)
			case s.Kept:
				fmt.Fprintf(&out, "- %s for %s: %s (custom)\n", s.Title, s.Extension, s.From)
			default:
				fmt.Fprintf(&out, "- %s for %s: %s -> %s\n", s.Title, s.Extension, s.From, s.To)
			}
		}
	}
	if len(r.Skills) > 0 {
		out.WriteString("\n**Skills**\n")
		for _, skill := range r.Skills {
			switch {
			case skill.Problem != "":
				fmt.Fprintf(&out, "- ✗ %s: %s\n", skill.ID, skill.Problem)
			case skill.Installed:
				fmt.Fprintf(&out, "- ✓ %s: already installed\n", skill.ID)
			default:
				fmt.Fprintf(&out, "- %s (%s, %s), scanned on install\n", skill.ID, skill.Source, skill.Trust)
			}
		}
	}
	return out.String()
}

// packAgree returns confirmation instructions for installing a pack, listing extensions that require --with or --anyway.
func packAgree(source string, r *extensions.PackReview) string {
	command := "/extensions pack install " + source + " yes"
	var with, anyway []string
	for _, part := range r.Parts {
		if len(part.Asks) > 0 {
			with = append(with, part.Name())
		}
		if part.Review != nil && part.Review.Dangerous {
			anyway = append(anyway, part.Name())
		}
	}
	said := "Run `" + command + "` to install."
	if len(with) > 0 {
		said += " Pass `--with <name>` to confirm " + strs.And(with) + "; omitted extensions are skipped."
	}
	if len(anyway) > 0 {
		said += " Security scan flagged " + strs.And(anyway) + " as dangerous: pass `--anyway <name>` only if trusted."
	}
	return said
}

// stepped formats the per-part result summary after installing a pack.
func stepped(steps []extensions.PackStep) string {
	var out strings.Builder
	done := 0
	for _, step := range steps {
		mark := "✗"
		if step.Done {
			mark = "✓"
			done++
		}
		out.WriteString(mark + " " + step.Said + "\n")
	}
	head := fmt.Sprintf("Installed %d of %s.", done, strs.Count(len(steps), "part"))
	if done < len(steps) {
		head += " Re-run the pack install to complete remaining parts."
	}
	return head + "\n" + strings.TrimSpace(out.String())
}

// packs lists installed packs and any missing components.
func (v *Verbs) packs(cfg *config.Config) string {
	records := v.service.host.Packs(cfg)
	if len(records) == 0 {
		return "No packs installed."
	}
	var out strings.Builder
	for _, record := range records {
		fmt.Fprintf(&out, "- **%s** %s from %s (%s): %s\n", record.Name, record.Version, record.Source,
			record.Installed.Local().Format(time.DateOnly), strs.Count(len(record.Parts), "extension"))
		for _, gap := range v.service.host.PackGaps(cfg, record) {
			out.WriteString("  - ⚠ " + gap + "\n")
		}
	}
	return strings.TrimSpace(out.String())
}

// removePack previews pack removal or removes the pack when confirmed with yes; --take also removes exclusive dependencies.
func (v *Verbs) removePack(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	words := given.Words
	yes := given.Has("yes")
	if len(words) > 1 && strings.EqualFold(words[len(words)-1], "yes") {
		words, yes = words[:len(words)-1], true
	}
	if len(words) == 0 {
		return "", given.Wrong("Specify a pack name from /extensions pack list.")
	}
	name := strings.Join(words, " ")
	host := v.service.host
	if !yes {
		only, skills, err := host.Brought(cfg, name)
		if err != nil {
			return "", err
		}
		said := "Run `/extensions pack remove " + name + " yes` to remove the pack record while keeping its installed components."
		if all := slices.Concat(only, skills); len(all) > 0 {
			said += " Add `--take` to also remove components used only by this pack: " + strs.And(all) + "."
		}
		return said, nil
	}
	steps, err := host.RemovePack(ctx, cfg, name, given.Has("take"))
	if err != nil {
		return "", err
	}
	var lines []string
	for _, step := range steps {
		lines = append(lines, step.Said)
	}
	return strings.Join(lines, "\n"), nil
}
