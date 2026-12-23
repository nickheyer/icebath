package slash

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage of the commands, as each command's help and its usage errors show it.
const (
	profilesUsage = "[list | show [<profile>] | create <name> [--clone] [--from <profile>] [--all] [--channels] [--sync-imports] " +
		"[--no-skills] [--no-credentials] [--isolated] | start <profile> | rename <profile> <new name> [--others] | delete <profile> " +
		"[--others] | install <git URL or folder> [<name>] [--force] | update [<profile>] [--force-config]]"
	exportUsage    = "[save] [<profile>]"
	launchersUsage = "[add <profile> [<name>] | remove <name>]"
)

type commands struct {
	profiles *profile.Profiles
	// told is the profiles host's own status, which /profiles ends with.
	told status.Registrant
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{Name: "profiles", Usage: profilesUsage, Help: "List, create, rename and delete the profiles of this server", Sessionless: true,
			Run: c.run, Who: []slash.Who{
				// A chat app reaches the server for one profile's sessions, so it changes no profile. A ticket carries the grant
				// ProfileService needs for the same change.
				{Verbs: []string{"create", "install"}, Callers: slash.Clients, Grant: "profiles:create", Because: changes},
				{Verbs: []string{"rename", "delete"}, Callers: slash.Clients, Grant: "profiles:registry", Because: changes},
				{Verbs: []string{"start", "update"}, Callers: slash.Clients, Because: changes},
			}},
		{Name: "export", Usage: exportUsage, Help: "Save a profile to a shareable archive", Sessionless: true, Run: c.export,
			// The server never writes on a client's computer, so a client elsewhere downloads the archive instead.
			Who: []slash.Who{{Verbs: []string{"save"}, Callers: slash.Here | slash.Chats, Because: "writes the archive on the server's computer",
				Instead: "A chat gets the archive as a file, and a client on another computer downloads it with ProfileService.Export."}}},
		{Name: "launchers", Usage: launchersUsage, Help: "Scripts that start the icebath server on a profile", Sessionless: true,
			Run: c.launchers, Who: []slash.Who{{Verbs: []string{"add", "remove"}, Callers: slash.Clients, Because: changes}}},
	}
}

// changes is what the changes /profiles and /launchers make, as their refusals say it.
const changes = "changes the profiles of this server"

// chat reports whether the call comes from a chat app rather than from an icebath client.
func chat(call *slash.Call) bool {
	return call.Commands != nil || !surface.IsNative(call.Platform)
}

// reaches refuses a change to a profile the connection's ticket does not reach. Who may change the profiles at all is the commands'
// rules (Who).
func reaches(ctx context.Context, names ...string) error {
	for _, name := range names {
		if canon, err := profile.Canon(name); err == nil && !server.Reaches(ctx, canon) {
			return errors.New("This connection's ticket does not reach the profile " + canon + ".")
		}
	}
	return nil
}

// run handles /profiles: the list without words, else one verb.
func (c commands) run(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("profiles", profilesUsage, strs.Sentence(err.Error())))
	}
	if slash.Asked(words, 0) {
		return profilesHelp(), nil
	}
	verb := ""
	if len(words) > 0 {
		verb = strings.ToLower(words[0].Text)
	}
	takes := slash.Options{}
	switch verb {
	case "create":
		takes.Flags, takes.Values = "clone all channels sync-imports no-skills no-credentials isolated", "from"
	case "rename", "delete":
		takes.Flags = "others"
	case "install":
		takes.Flags = "force"
	case "update":
		takes.Flags = "force-config"
	}
	given, err := slash.Parse("profiles", verb, profilesUsage, takes, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	var args []string
	if len(given.Words) > 1 {
		args = given.Words[1:]
	}
	most := map[string]int{"list": 0, "show": 1, "create": 1, "start": 1, "rename": 2, "delete": 1, "install": 2, "update": 1}
	least := map[string]int{"create": 1, "start": 1, "rename": 2, "delete": 1, "install": 1}
	if limit, known := most[verb]; known && (len(args) > limit || len(args) < least[verb]) {
		return slash.Answered("", given.Wrong("/profiles "+verb+" takes "+counted(least[verb], limit)+"."))
	}
	switch {
	case verb == "", verb == "list":
		return c.listed(ctx, call)
	case slash.Helping(verb):
		return profilesHelp(), nil
	case verb == "show":
		return c.show(ctx, call, strs.First(args))
	case verb == "create":
		return c.create(ctx, call, given, args[0])
	case verb == "start":
		return c.start(ctx, args[0])
	case verb == "rename":
		return c.rename(ctx, args[0], args[1], given.Has("others"))
	case verb == "delete":
		return c.remove(ctx, args[0], given.Has("others"))
	case verb == "install":
		name := ""
		if len(args) > 1 {
			name = args[1]
		}
		return c.install(ctx, args[0], name, given.Has("force"))
	case verb == "update":
		return c.update(ctx, call, strs.First(args), given.Has("force-config"))
	}
	return slash.Answered("", given.Wrong("Unknown /profiles verb: "+verb+"."))
}

// counted says how many words a verb takes, from least to most.
func counted(least, most int) string {
	words := func(n int) string {
		if n == 1 {
			return "one word"
		}
		return strconv.Itoa(n) + " words"
	}
	switch {
	case most == 0:
		return "no further words"
	case least == most:
		return words(most)
	case least == 0:
		return "at most " + words(most)
	}
	return strconv.Itoa(least) + " to " + strconv.Itoa(most) + " words"
}

// profilesHelp returns the usage summary for /profiles.
func profilesHelp() string {
	return "/profiles " + profilesUsage + "\n" +
		"Lists the profiles of this server, or shows one. create makes a profile, fresh or cloned from yours or from --from. start makes " +
		"a profile the one the server starts on. rename and delete change a profile, and --others goes ahead while other windows hold it. " +
		"install installs a distribution from a git URL or a folder on the server's computer, and update fetches an installed one again. " +
		"Changes run only from an icebath client, never from a chat."
}

// listed names the profiles this server lists to the connection, marks the active one, and adds what the profiles host reports about
// them. A connection whose ticket reaches one profile is told about that one alone, as ProfileService.List tells it.
func (c commands) listed(ctx context.Context, call *slash.Call) (string, error) {
	active := call.Config.Profile()
	names, err := profile.Names(call.Config)
	if err != nil {
		return "", fmt.Errorf("The profiles could not be listed. %s", strs.Full(err.Error()))
	}
	names = slices.DeleteFunc(c.profiles.Scoped(names), func(name string) bool { return !server.Reaches(ctx, name) })
	slices.Sort(names)
	listed := make([]string, len(names))
	for i, name := range names {
		listed[i] = name
		if name == active {
			listed[i] += " [active]"
		}
	}
	said := "Profiles: " + strings.Join(listed, ", ") + "."
	if more := status.Said(ctx, call.Config, c.told); more != "" {
		said += "\n" + more
	}
	return said, nil
}

// named returns the canonical profile a verb names, the caller's when name is empty, refusing one the connection does not reach.
func named(ctx context.Context, call *slash.Call, name string) (string, error) {
	name = strings.TrimPrefix(strings.TrimSpace(name), "@")
	if name == "" {
		name = call.Config.Profile()
	}
	canon, err := profile.Canon(name)
	if err != nil {
		return "", err
	}
	if !server.Reaches(ctx, canon) {
		return "", errors.New("This connection cannot access profile " + canon + ".")
	}
	return canon, nil
}

// show answers /profiles show with what the server knows about one profile.
func (c commands) show(ctx context.Context, call *slash.Call, name string) (string, error) {
	canon, err := named(ctx, call, name)
	if err != nil {
		return "", err
	}
	info, err := c.profiles.Info(canon)
	if err != nil {
		return "", err
	}
	lines := []string{"Profile " + profile.Label(info.Name, info.DisplayName) + "."}
	if info.Sticky {
		lines = append(lines, "It is the start profile: the server starts on it, and calls that name no profile use it.")
	}
	lines = append(lines, "Folder: "+info.Path)
	if info.Model != "" {
		lines = append(lines, "Model: "+strings.TrimSpace(info.Model+" from "+info.Provider))
	}
	lines = append(lines, "Skills: "+strconv.Itoa(info.Skills))
	if info.Description != "" {
		lines = append(lines, "Description: "+info.Description)
	}
	if info.Distribution != "" {
		lines = append(lines, "Distribution: "+strings.TrimSpace(info.Distribution+" "+info.DistributionVersion)+" from "+
			info.DistributionSource)
	}
	if info.Alias != "" {
		lines = append(lines, "Launcher: "+info.Alias+" at "+info.AliasPath)
	}
	if info.Served {
		lines = append(lines, "A live icebath process runs its schedules and chat apps.")
	}
	for _, said := range []string{info.Away, info.Unusable} {
		if said != "" {
			lines = append(lines, strs.Full(said))
		}
	}
	for _, step := range info.Unsettled {
		lines = append(lines, "Unfinished cleanup: "+step)
	}
	return strings.Join(lines, "\n"), nil
}

// create answers /profiles create.
func (c commands) create(ctx context.Context, call *slash.Call, given slash.Given, name string) (string, error) {
	from := given.Value("from")
	reached := []string{name}
	if from != "" {
		reached = append(reached, from)
	}
	if err := reaches(ctx, reached...); err != nil {
		return "", err
	}
	made, err := c.profiles.Create(profile.Request{Name: name, Clone: given.Has("clone"), From: from, All: given.Has("all"),
		Channels: given.Has("channels"), SyncImports: given.Has("sync-imports"), NoSkills: given.Has("no-skills"),
		NoCredentials: given.Has("no-credentials"), Isolated: given.Has("isolated"), Launch: call.Config.Profile()})
	if err != nil {
		return "", err
	}
	lines := []string{"Created profile " + made.Name + " in " + made.Path + "."}
	if given.Has("clone") || from != "" || given.Has("all") {
		lines = append(lines, "Copied from profile "+made.Source+".")
		if len(made.Extensions) > 0 {
			lines = append(lines, "It holds the extensions "+strs.And(made.Extensions)+".")
		}
	}
	if made.Keys {
		lines = append(lines, "Copied the API keys of profile "+made.Launch+" into its .env file.")
	}
	lines = append(lines, made.Seeded...)
	lines = append(lines, made.Notes...)
	lines = append(lines, made.Warnings...)
	return strings.Join(lines, "\n"), nil
}

// start answers /profiles start.
func (c commands) start(ctx context.Context, name string) (string, error) {
	if err := reaches(ctx, name); err != nil {
		return "", err
	}
	if err := c.profiles.SetOpening(name); err != nil {
		return "", err
	}
	canon, _ := profile.Canon(name)
	return "Profile " + canon + " is the start profile now: the server starts on it, and calls that name no profile use it.", nil
}

// done joins the lines of a rename or a delete, or says how to go ahead when other windows hold the profile.
func done(verb, name, again string, d profile.Done) string {
	if d.Windows > 0 {
		windows := "window holds"
		if d.Windows > 1 {
			windows = "windows hold"
		}
		return strconv.Itoa(d.Windows) + " other " + windows + " profile " + name + ". Send " + again + " --others to " + verb +
			" it anyway, which moves them."
	}
	lines := slices.Concat(d.Done, d.Failed)
	if d.Failure != "" {
		lines = append(lines, d.Failure)
	}
	if len(d.Failed) > 0 {
		lines = append(lines, "Send /profiles show "+name+" to see the unfinished cleanup, which the server tries again.")
	}
	return strings.Join(lines, "\n")
}

// rename answers /profiles rename.
func (c commands) rename(ctx context.Context, old, renamed string, others bool) (string, error) {
	if err := reaches(ctx, old); err != nil {
		return "", err
	}
	d, err := c.profiles.Rename(old, renamed, profile.Asking{Window: server.WindowID(ctx), Others: others})
	if err != nil {
		return "", err
	}
	canon, _ := profile.Normalize(old)
	if d.Windows == 0 {
		d.Done = append([]string{"Renamed profile " + canon + " to " + d.Name + "."}, d.Done...)
	}
	return done("rename", canon, "/profiles rename "+canon+" "+renamed, d), nil
}

// remove answers /profiles delete.
func (c commands) remove(ctx context.Context, name string, others bool) (string, error) {
	if err := reaches(ctx, name); err != nil {
		return "", err
	}
	d, err := c.profiles.Delete(name, profile.Asking{Window: server.WindowID(ctx), Others: others})
	if err != nil {
		return "", err
	}
	canon, _ := profile.Normalize(name)
	if d.Windows == 0 {
		d.Done = append([]string{"Deleted profile " + canon + "."}, d.Done...)
	}
	return done("delete", canon, "/profiles delete "+canon, d), nil
}

// install answers /profiles install from a git URL or a folder on the server's computer.
func (c commands) install(ctx context.Context, source, name string, force bool) (string, error) {
	reached := []string{}
	if name != "" {
		reached = append(reached, name)
	}
	if err := reaches(ctx, reached...); err != nil {
		return "", err
	}
	plan, err := c.profiles.Install(ctx, source, name, force, func(target string) error {
		if !server.Reaches(ctx, target) {
			return errors.New("This connection's ticket does not reach the profile " + target + ".")
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return planned("Installed", plan), nil
}

// update answers /profiles update.
func (c commands) update(ctx context.Context, call *slash.Call, name string, forceConfig bool) (string, error) {
	canon, err := named(ctx, call, name)
	if err != nil {
		return "", err
	}
	if err := reaches(ctx, canon); err != nil {
		return "", err
	}
	plan, err := c.profiles.Update(ctx, canon, forceConfig)
	if err != nil {
		return "", err
	}
	return planned("Updated", plan), nil
}

// planned says what an install or an update did, and which variables the distribution needs that are not set.
func planned(what string, plan *profile.Plan) string {
	m := plan.Manifest
	lines := []string{what + " the distribution " + strings.TrimSpace(m.Name+" "+m.Version) + " from " + plan.Provenance + " in " +
		plan.Target + "."}
	if plan.PreservesConfig {
		lines = append(lines, "The profile's config.yaml was kept.")
	}
	var unset []string
	for _, r := range m.Env {
		if r.Required && !plan.Set[r.Name] {
			unset = append(unset, r.Name)
		}
	}
	if len(unset) > 0 {
		lines = append(lines, "It needs "+strs.And(unset)+", which are not set. Set them in the profile's keys.")
	}
	return strings.Join(lines, "\n")
}

// export answers /export: what the archive of a profile holds, or with save, the archive written on the server's computer. A chat gets
// the written archive as a file. A client elsewhere downloads it through ProfileService.Export instead, since the server never writes
// on the client's computer, so the command's rule (Who) keeps save from it. Without save nothing is built: building reads and
// compresses the whole profile folder.
func (c commands) export(ctx context.Context, call *slash.Call) (string, error) {
	words := strings.Fields(call.Argument)
	save := len(words) > 0 && strings.EqualFold(words[0], "save")
	if save {
		words = words[1:]
	}
	if len(words) > 1 {
		return slash.Answered("", slash.Wrong("export", exportUsage, "/export takes at most one profile."))
	}
	canon, err := named(ctx, call, strs.First(words))
	if err != nil {
		return "", err
	}
	if !c.profiles.Exists(canon) {
		return "", fmt.Errorf("Profile %s does not exist. See your profiles in /profiles.", canon)
	}
	if !save {
		return "Profile " + canon + " exports as a .tar.gz archive of its folder, without its credentials and without its installs, " +
			"tools and cache. Run /export save to write it.", nil
	}
	path, err := c.profiles.SaveExport(canon)
	if err != nil {
		return "", err
	}
	said := "Saved the archive of profile " + canon + " to " + path + "."
	if chat(call) {
		said += "\nMEDIA:" + tagged(path)
	}
	return said, nil
}

// tagged writes path the way a MEDIA line takes it: quoted when it holds a blank.
func tagged(path string) string {
	if !strings.ContainsAny(path, " \t") {
		return path
	}
	for _, mark := range []string{`"`, "'", "`"} {
		if !strings.Contains(path, mark) {
			return mark + path + mark
		}
	}
	return `"` + path + `"`
}

// launchers answers /launchers: the launchers of this settings folder, or one written or removed.
func (c commands) launchers(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return slash.Answered("", slash.Wrong("launchers", launchersUsage, strs.Sentence(err.Error())))
	}
	if slash.Asked(words, 0) {
		return launchersHelp(), nil
	}
	given, err := slash.Parse("launchers", "", launchersUsage, slash.Options{}, call.Argument, words)
	if err != nil {
		return slash.Answered("", err)
	}
	verb := ""
	if len(given.Words) > 0 {
		verb = strings.ToLower(given.Words[0])
	}
	switch {
	case verb == "", verb == "list":
		return c.listLaunchers(ctx)
	case slash.Helping(verb):
		return launchersHelp(), nil
	case verb == "add" && (len(given.Words) == 2 || len(given.Words) == 3):
		name := ""
		if len(given.Words) == 3 {
			name = given.Words[2]
		}
		if err := reaches(ctx, given.Words[1]); err != nil {
			return "", err
		}
		made, err := c.profiles.SetAlias(given.Words[1], name)
		if err != nil {
			return "", err
		}
		return made.Note, nil
	case verb == "remove" && len(given.Words) == 2:
		return c.removeLauncher(ctx, given.Words[1])
	case verb == "add":
		return slash.Answered("", given.Wrong("/launchers add takes a profile, and a launcher name when it is not to be the profile's."))
	case verb == "remove":
		return slash.Answered("", given.Wrong("/launchers remove takes the launcher name."))
	}
	return slash.Answered("", given.Wrong("Unknown /launchers verb: "+verb+"."))
}

// launchersHelp returns the usage summary for /launchers.
func launchersHelp() string {
	return "/launchers " + launchersUsage + "\n" +
		"A launcher is a script on the server's computer that starts the icebath server of this settings folder on a profile. " +
		"Without words it lists the launchers, with those left by deleted profiles. add writes one for a profile, named for the " +
		"profile unless you name it, and remove deletes one. Changes run only from an icebath client, never from a chat."
}

// listLaunchers lists the launchers the connection reaches, and says whether their folder is on PATH.
func (c commands) listLaunchers(ctx context.Context) (string, error) {
	all, folder, onPath, err := c.profiles.ShellAliases()
	if err != nil {
		return "", errors.New("The launchers could not be listed: " + strs.Sentence(err.Error()))
	}
	scope := c.profiles.Scope()
	var lines []string
	for _, alias := range all {
		if scope != "" && alias.Profile != scope || !server.Reaches(ctx, alias.Profile) {
			continue
		}
		line := alias.Alias + " starts the server on " + alias.Profile + ", at " + alias.Path + "."
		if alias.Orphan {
			line = alias.Alias + " starts the server on " + alias.Profile + ", a profile that no longer exists, at " + alias.Path +
				". Send /launchers remove " + alias.Alias + " to remove it."
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		lines = append(lines, "No launchers. Send /launchers add <profile> to write one.")
	}
	if folder != "" && !onPath {
		lines = append(lines, profile.OffPath(folder))
	}
	return strings.Join(lines, "\n"), nil
}

// removeLauncher removes the launcher name of whichever profile it starts the server on.
func (c commands) removeLauncher(ctx context.Context, name string) (string, error) {
	all, _, _, err := c.profiles.ShellAliases()
	if err != nil {
		return "", errors.New("The launchers could not be listed: " + strs.Sentence(err.Error()))
	}
	at := slices.IndexFunc(all, func(alias profile.ShellAlias) bool { return strings.EqualFold(alias.Alias, name) })
	if at < 0 {
		return "", errors.New("There is no launcher " + name + " of this settings folder. Send /launchers to list them.")
	}
	if err := reaches(ctx, all[at].Profile); err != nil {
		return "", err
	}
	removed, err := c.profiles.RemoveShellAlias(all[at].Profile, all[at].Alias)
	if err != nil {
		return "", err
	}
	return removed.Note, nil
}
