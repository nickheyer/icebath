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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	doctorserver "github.com/nickheyer/icebath/v2/internal/doctor/server"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	extensionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The words of /extensions as a session or a chat app runs them, answered in text a person reads. What is fetched for the person's word
// waits under its token until they give it with yes, as the screen's review waits
type Verbs struct {
	service *service
	// The doctor, whose checks of extensions /extensions doctor runs and whose words answer them
	checks *doctor.Doctor
	doctor *doctorserver.Verbs
	mu     sync.Mutex
	// Reviews shown and waiting for yes, by profile, verb and what was named
	waiting map[string]waiting
}

// A review shown in words, and when it runs out
type waiting struct {
	token   string
	expires time.Time
}

// How long a review shown in words waits for yes, as long as the host keeps what it fetched
const waitLife = 30 * time.Minute

// What /extensions takes
const Usage = "[list] | show <extension> | catalog | install <source> [yes] | updates | update <extension> [yes] | on|off <extension> | " +
	"remove <extension> [--purge] | verify|restart <extension> | pack show|install|export|list|remove … | validate <folder or pack> | " +
	"doctor [fix] [live] | project [show|allow|on|off|forget <name> | set <name> <setting> [value]] | help"

// What /extensions help answers
const guide = "**/extensions** — find, install and manage the extensions of the profile.\n" +
	"\n" +
	"  `/extensions`                     List the extensions and how each stands\n" +
	"  `/extensions show <extension>`    What one is, adds and may do\n" +
	"  `/extensions catalog`             What the catalog offers\n" +
	"  `/extensions install <source>`    Fetch one and show what it may do; `yes` after it installs it, `--anyway` despite the scan\n" +
	"  `/extensions updates`             Look for newer files of every extension\n" +
	"  `/extensions update <extension>`  Fetch it again and show what changed; `yes` after it puts the files in\n" +
	"  `/extensions on|off <extension>`  Turn one on or off\n" +
	"  `/extensions remove <extension>`  Remove one; `--purge` takes its data and settings too\n" +
	"  `/extensions verify <extension>`  Check its files against those it was installed with\n" +
	"  `/extensions restart <extension>` Start its code again\n" +
	"  `/extensions pack show <file or https address>`     What a pack would install, change and bring\n" +
	"  `/extensions pack install <file or https address>`  The same, then `yes` installs it; `--with <name>` for each extension that " +
	"needs your own word, `--anyway <name>` for one the scan found dangerous\n" +
	"  `/extensions pack export [name] [--on] [--to <file>]`  A pack of these extensions, their settings and skills\n" +
	"  `/extensions pack list`           The packs installed and what each lacks\n" +
	"  `/extensions pack remove <name>`  Forget a pack; `yes` does it, `--take` removes what only it brought too\n" +
	"  `/extensions validate <folder or pack>`  Check an extension or a pack you write against what an install refuses or warns of\n" +
	"  `/extensions doctor [fix] [live]` Check the extensions installed and repair what can be repaired\n" +
	"  `/extensions project`             The extensions the project of this session keeps, and how each stands\n" +
	"  `/extensions project show|allow|on|off|forget <name>`  What one may do; allow it for its files as they are, turn it on or " +
	"off, or forget what you said\n" +
	"  `/extensions project set <name> <setting> [value]`     Set one of its settings, kept with what you said of it; no value " +
	"puts back the default"

// Runs the words after /extensions on the profile of the settings, those about projects on the folder a session works in, empty where none
// does; what they answered, or an error the person reads
func (v *Verbs) Run(ctx context.Context, cfg *config.Config, folder, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
	}
	parse := func(takes slash.Options) (slash.Given, error) {
		return slash.Parse("extensions", verb, Usage, takes, line, words)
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
	case verb == "catalog":
		return v.catalog(ctx, cfg)
	case verb == "updates":
		return v.updates(ctx, cfg)
	}
	given, err := parse(slash.Options{Flags: "yes anyway purge", Values: "ref"})
	if err != nil {
		return "", err
	}
	switch verb {
	case "install":
		return v.install(ctx, cfg, given)
	case "update":
		return v.update(ctx, cfg, given)
	case "show", "on", "off", "remove", "verify", "restart":
		name, err := given.One("Name one extension, as /extensions lists it.")
		if err != nil {
			return "", err
		}
		return v.one(ctx, cfg, verb, name, given)
	}
	if e, ok := v.service.host.Extension(cfg, verb); ok {
		return v.show(cfg, e.Name), nil
	}
	return "", slash.Wrong("extensions", Usage, "/extensions has no word "+strs.Typed(verb)+". /extensions help says what it takes.")
}

// Runs the doctor's checks of extensions, every check whose name starts with extensions, through the doctor's own words: fix, live, all
// and the rest as /doctor takes them, a finding named alone repaired alone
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

// Key a review waits under
func waitKey(cfg *config.Config, verb, named string) string {
	return cfg.Profile() + "|" + verb + "|" + named
}

// Keeps a review shown in words until yes or its life runs out, letting go of those that ran out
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

// Token of the review shown for the verb and what was named, taken out of those waiting; empty when none waits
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

// The extensions of the profile, each with how it stands
func (v *Verbs) list(cfg *config.Config) string {
	listed := v.service.list(cfg)
	if len(listed.GetExtensions()) == 0 {
		return "The profile has no extension. /extensions catalog says what the catalog offers, and /extensions install <source> fetches one."
	}
	on := 0
	var out strings.Builder
	for _, e := range listed.GetExtensions() {
		if e.GetOn() {
			on++
		}
		word, _ := extensions.Stands(e, listed.GetSafe())
		fmt.Fprintf(&out, "- **%s** %s — %s", e.GetTitle(), e.GetVersion(), word)
		if e.GetName() != e.GetTitle() {
			fmt.Fprintf(&out, " · %s", e.GetName())
		}
		out.WriteString("\n")
	}
	head := fmt.Sprintf("**Extensions** (%s, %d on)", strs.Count(len(listed.GetExtensions()), "extension"), on)
	if listed.GetSafe() {
		head += "\nSafe mode is on, so no extension loads."
	}
	return head + "\n" + strings.TrimSpace(out.String())
}

// One extension in full: what it is, how it stands, adds and may do, and where it came from
func (v *Verbs) show(cfg *config.Config, name string) string {
	var e *extensionsv1.Extension
	listed := v.service.list(cfg)
	for _, item := range listed.GetExtensions() {
		if item.GetName() == name {
			e = item
		}
	}
	if e == nil {
		return "No extension is called " + name + "."
	}
	word, _ := extensions.Stands(e, listed.GetSafe())
	var out strings.Builder
	fmt.Fprintf(&out, "**%s** %s — %s\n", e.GetTitle(), e.GetVersion(), word)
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
		out.WriteString("It may:\n")
		for _, grant := range grants {
			out.WriteString("- " + grant + "\n")
		}
	}
	if missing := e.GetMissing(); len(missing) > 0 {
		out.WriteString("Needs " + strs.And(missing) + " set.\n")
	}
	if packs := e.GetPacks(); len(packs) > 0 {
		out.WriteString("Named by the pack " + strs.And(packs) + ".\n")
	}
	if update := e.GetUpdate(); update != nil {
		out.WriteString("Update ready, " + extensions.Short(update.GetFrom()) + " to " + extensions.Short(update.GetTo()) +
			": /extensions update " + name + "\n")
	}
	out.WriteString(from(e))
	return strings.TrimSpace(out.String())
}

// Where an extension came from, a line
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
		return "Put in the extensions folder by hand."
	}
	if commit := e.GetCommit(); commit != "" {
		where += ", commit " + extensions.Short(commit)
	}
	return where + "."
}

// What the catalog offers the profile, by shelf
func (v *Verbs) catalog(ctx context.Context, cfg *config.Config) (string, error) {
	host := v.service.host
	entries, _, err := host.Offered(ctx, cfg, false)
	var out strings.Builder
	shelf := ""
	for _, e := range entries {
		if e.Category != shelf {
			shelf = e.Category
			fmt.Fprintf(&out, "\n**%s**\n", strs.Capital(shelf))
		}
		line := fmt.Sprintf("- **%s** %s (%s)", cmp.Or(e.Title, e.Name), e.Version, e.Tier)
		if host.Has(cfg, e.Name) {
			line += " — installed"
		} else if problem := e.Problem(); problem != "" {
			line += " — can't be installed here: " + strs.Sentence(problem)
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
		text = "The catalog offers nothing. /extensions install takes owner/repo, a git address or a folder too."
	}
	return text, nil
}

// What a review of a source or an update fetched, as a person reads it before they agree
func reviewed(r *extensions.Review) string {
	m := r.Manifest
	var out strings.Builder
	fmt.Fprintf(&out, "**%s** %s", cmp.Or(m.Title, m.Name), m.Version)
	if r.Record.URL != "" {
		fmt.Fprintf(&out, " — from %s", r.Record.URL)
	}
	if r.Record.Commit != "" {
		fmt.Fprintf(&out, " at %s", extensions.Short(r.Record.Commit))
	}
	if r.Record.Tier != "" {
		fmt.Fprintf(&out, " (%s in the catalog)", r.Record.Tier)
	}
	out.WriteString("\n")
	if m.Description != "" {
		out.WriteString(strs.Full(m.Description) + "\n")
	}
	if r.Replaces != nil && r.Replaces.Manifest != nil {
		fmt.Fprintf(&out, "It replaces version %s.\n", strs.Filled(r.Replaces.Manifest.Version, "with no number"))
	}
	if len(r.Grants) > 0 {
		out.WriteString("It may:\n")
		for _, grant := range r.Grants {
			out.WriteString("- " + grant + "\n")
		}
	}
	if r.Widened {
		out.WriteString("⚠ It asks for more than the version you have.\n")
	}
	if r.Builds {
		out.WriteString("It is built from its Go source with your Go as it installs.\n")
	}
	for _, need := range r.Missing {
		fmt.Fprintf(&out, "It needs %s, which is not set: set it in your keys file.\n", need.Name)
	}
	for _, note := range r.Notes {
		out.WriteString("Note: " + strs.Full(note) + "\n")
	}
	switch {
	case r.Dangerous:
		out.WriteString("✗ The scan found something dangerous:\n" + r.Report + "\n")
	case r.Caution:
		out.WriteString("⚠ The scan found something to look at:\n" + r.Report + "\n")
	}
	return out.String()
}

// Fetches a source and shows what it may do; with yes after the review shown, installs it
func (v *Verbs) install(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	yes := given.Has("yes") || len(given.Words) > 1 && strings.EqualFold(given.Words[len(given.Words)-1], "yes")
	words := given.Words
	if yes && len(words) > 0 && strings.EqualFold(words[len(words)-1], "yes") {
		words = words[:len(words)-1]
	}
	if len(words) != 1 {
		return "", given.Wrong("Name one source: a name of the catalog, owner/repo, a git address or a folder.")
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
			return installed(e, false), nil
		}
	}
	r, err := host.Inspect(ctx, cfg, source, ref)
	if err != nil {
		return "", err
	}
	v.keep(cfg, "install", named, r.Token)
	return reviewed(r) + "\n" + agree("/extensions install "+source, ref, r), nil
}

// How the person agrees to install what a review fetched, in words
func agree(command, ref string, r *extensions.Review) string {
	if ref != "" {
		command += " --ref " + ref
	}
	if r.Dangerous {
		return "Install it only when you trust where it comes from: `" + command + " yes --anyway`."
	}
	return "Say `" + command + " yes` to go ahead. Nothing is installed until you do."
}

// What an install or an update came to, a sentence
func installed(e *extensions.Extension, update bool) string {
	title := e.Title()
	version := ""
	if e.Manifest != nil {
		version = e.Manifest.Version
	}
	switch {
	case update && version != "":
		return title + " is updated to " + version + "."
	case update:
		return title + " is updated."
	case !e.On:
		return strings.TrimSpace(title+" "+version) + " is installed. It stays off, as it was."
	}
	return strings.TrimSpace(title+" "+version) + " is installed and on."
}

// Looks for newer files of every extension of the profile
func (v *Verbs) updates(ctx context.Context, cfg *config.Config) (string, error) {
	found, err := v.service.host.CheckUpdates(ctx, cfg)
	var lines []string
	for _, name := range slices.Sorted(maps.Keys(found)) {
		lines = append(lines, "- "+name+": "+extensions.Short(found[name].From)+" to "+extensions.Short(found[name].To)+
			" — /extensions update "+name)
	}
	text := "Every extension is up to date."
	if len(lines) > 0 {
		text = "**Updates ready**\n" + strings.Join(lines, "\n")
	}
	if err != nil {
		text = strs.Full(err.Error()) + "\n" + text
	}
	return text, nil
}

// Fetches an extension again from its source and shows what changed; with yes after the review shown, puts the new files in
func (v *Verbs) update(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	words := given.Words
	yes := given.Has("yes")
	if len(words) > 1 && strings.EqualFold(words[len(words)-1], "yes") {
		words, yes = words[:len(words)-1], true
	}
	if len(words) != 1 {
		return "", given.Wrong("Name one extension, as /extensions lists it.")
	}
	name := words[0]
	host := v.service.host
	if yes {
		if token := v.taken(cfg, "update", name); token != "" {
			e, err := host.Install(ctx, cfg, token, nil, given.Has("anyway"))
			if err != nil {
				return "", err
			}
			return installed(e, true), nil
		}
	}
	r, err := host.Update(ctx, cfg, name)
	if err != nil {
		return "", err
	}
	v.keep(cfg, "update", name, r.Token)
	return reviewed(r) + "\n" + agree("/extensions update "+name, "", r), nil
}

// A verb on one installed extension: show, on, off, remove, verify or restart
func (v *Verbs) one(_ context.Context, cfg *config.Config, verb, name string, given slash.Given) (string, error) {
	host := v.service.host
	e, ok := host.Extension(cfg, name)
	if !ok {
		return "", errors.New("No extension is called " + name + ". /extensions lists those of the profile.")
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
			return title + " is on. Sessions get what it adds from their next reply.", nil
		}
		return title + " is off. Sessions go without what it adds from now on.", nil
	case "remove":
		if err := host.Remove(cfg, name, given.Has("purge")); err != nil {
			return "", err
		}
		if given.Has("purge") {
			return "Removed " + title + " with its data and settings.", nil
		}
		return "Removed " + title + ". Installing it again finds its settings and files as they were.", nil
	case "verify":
		same, why, err := host.Check(cfg, name)
		if err != nil {
			return "", err
		}
		if !same {
			return title + ": " + strs.Full(why) + " Update it to install its files again.", nil
		}
		return title + " has the files it was installed with.", nil
	}
	if err := host.Restart(cfg, name); err != nil {
		return "", err
	}
	return title + " started again.", nil
}

// The words of /extensions pack: show, install, export, list and remove
func (v *Verbs) pack(ctx context.Context, cfg *config.Config, line string, words []strs.Word) (string, error) {
	verb := "list"
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
		words = words[1:]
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
			said = "Wrote the pack to " + written + "."
		}
		for _, why := range left {
			said += "\nLeft out: " + strs.Sentence(why)
		}
		return said, nil
	case "remove":
		return v.removePack(ctx, cfg, given)
	case "show", "install":
	default:
		return "", given.Wrong("/extensions pack takes show, install, export, list or remove.")
	}
	named := given.Words
	yes := given.Has("yes")
	if len(named) > 1 && strings.EqualFold(named[len(named)-1], "yes") {
		named, yes = named[:len(named)-1], true
	}
	if len(named) != 1 {
		return "", given.Wrong("Name one pack: the whole path of its file or its https address.")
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

// A pack read, as a person reads it before they agree: every extension with its pin, tier and what it may do, what needs their own word,
// every setting from what to what and every skill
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
		pin := extensions.Short(part.Entry.Ref)
		switch {
		case part.Problem != "":
			fmt.Fprintf(&out, "- ✗ %s at %s: %s\n", part.Entry.Shown(), pin, part.Problem)
		case part.Installed != nil:
			fmt.Fprintf(&out, "- ✓ %s at %s: installed already\n", part.Title(), pin)
		default:
			tier := ""
			if part.Review.Record.Tier != "" {
				tier = ", " + part.Review.Record.Tier + " in the catalog"
			}
			fmt.Fprintf(&out, "- **%s** %s at %s (%s%s)\n", part.Title(), part.Review.Manifest.Version, pin, part.Name(), tier)
			for _, grant := range part.Review.Grants {
				out.WriteString("  - " + grant + "\n")
			}
			for _, note := range part.Review.Notes {
				out.WriteString("  - Note: " + strs.Full(note) + "\n")
			}
			for _, need := range part.Review.Missing {
				fmt.Fprintf(&out, "  - It needs %s, which is not set: set it in your keys file.\n", need.Name)
			}
			for _, ask := range part.Asks {
				out.WriteString("  - ⚠ Needs your own word: " + ask + "\n")
			}
		}
	}
	if len(r.Settings) > 0 {
		out.WriteString("\n**Settings**\n")
		for _, s := range r.Settings {
			switch {
			case s.Problem != "":
				fmt.Fprintf(&out, "- ✗ %s of %s: %s\n", s.Title, s.Extension, s.Problem)
			case s.Kept:
				fmt.Fprintf(&out, "- %s of %s stays %s, your own value\n", s.Title, s.Extension, s.From)
			default:
				fmt.Fprintf(&out, "- %s of %s: %s → %s\n", s.Title, s.Extension, s.From, s.To)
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
				fmt.Fprintf(&out, "- ✓ %s: installed already\n", skill.ID)
			default:
				fmt.Fprintf(&out, "- %s (%s, %s), scanned by the hub as it installs\n", skill.ID, skill.Source, skill.Trust)
			}
		}
	}
	return out.String()
}

// How the person agrees to a pack in words, naming the extensions that need their own word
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
	said := "Say `" + command + "` to install it. Nothing is installed until you do."
	if len(with) > 0 {
		said += " " + strs.And(with) + " need your own word too: add `--with <name>` for each you agree to, and those you leave out are " +
			"left out."
	}
	if len(anyway) > 0 {
		said += " The scan found something dangerous in " + strs.And(anyway) + ": add `--anyway <name>` only for one you trust."
	}
	return said
}

// What installing a pack came to, a line for each part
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
	head := fmt.Sprintf("%d of %s went in.", done, strs.Count(len(steps), "part"))
	if done < len(steps) {
		head += " Installing the pack again finishes it."
	}
	return head + "\n" + strings.TrimSpace(out.String())
}

// The packs the profile installed, each with what it lacks
func (v *Verbs) packs(cfg *config.Config) string {
	records := v.service.host.Packs(cfg)
	if len(records) == 0 {
		return "The profile installed no pack. /extensions pack show <file or https address> says what one would do."
	}
	var out strings.Builder
	for _, record := range records {
		fmt.Fprintf(&out, "- **%s** %s, from %s, %s: %s\n", record.Name, record.Version, record.Source,
			record.Installed.Local().Format(time.DateOnly), strs.Count(len(record.Parts), "extension"))
		for _, gap := range v.service.host.PackGaps(cfg, record) {
			out.WriteString("  - ⚠ " + gap + "\n")
		}
	}
	return strings.TrimSpace(out.String())
}

// Forgets a pack, with --take removing what only it brought; without yes, says what it would do
func (v *Verbs) removePack(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	words := given.Words
	yes := given.Has("yes")
	if len(words) > 1 && strings.EqualFold(words[len(words)-1], "yes") {
		words, yes = words[:len(words)-1], true
	}
	if len(words) == 0 {
		return "", given.Wrong("Name the pack, as /extensions pack list names it.")
	}
	name := strings.Join(words, " ")
	host := v.service.host
	if !yes {
		only, skills, err := host.Brought(cfg, name)
		if err != nil {
			return "", err
		}
		said := "Say `/extensions pack remove " + name + " yes` to forget the pack, keeping what it installed."
		if all := slices.Concat(only, skills); len(all) > 0 {
			said += " Add `--take` to remove what only it brought too: " + strs.And(all) + "."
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
