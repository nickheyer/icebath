package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	petconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/hatchery"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Usage of the two commands.
const (
	petUsage   = "[status|info [<name>]|list|index [<words>]|install <name>|rename <name> <title>|remove <name>|export [<name>] [<file>]]"
	hatchUsage = "[<description>|status|stop|pick <n>|another|keep [<title>]|discard|resume]"
)

// indexShown is how many catalog entries /pet index lists before it asks for words that narrow the list.
const indexShown = 40

type commands struct {
	store   *store.Store
	hatches *hatchery.Hatchery
	changes *hooks.Changes
}

// Register adds /pet (alias /pets) and /hatch to registry.
func Register(registry *slash.Registry, pets *store.Store, hatches *hatchery.Hatchery, changes *hooks.Changes) {
	registry.Register(commands{store: pets, hatches: hatches, changes: changes})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{
			Name:        "pet",
			Aliases:     []string{"pets"},
			Usage:       petUsage,
			Help:        "List, inspect, install, rename, export or remove the companion pets this server keeps",
			Run:         c.pet,
			Values:      c.petValues,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView("pet"),
		},
		{
			Name:        "hatch",
			Usage:       hatchUsage,
			Help:        "Hatch a companion pet from a description, and pick, keep, stop or resume the hatch",
			Run:         c.hatch,
			Values:      c.hatchValues,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView("hatch"),
		},
	}
}

func (c commands) pet(ctx context.Context, call *slash.Call) (string, error) {
	cfg := call.Config
	arg := strings.TrimSpace(call.Argument)
	head, rest, _ := strings.Cut(arg, " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(head) {
	case "":
		call.Open(slash.OpenView("pet"))
		return c.summary(), nil
	case "status":
		return c.summary(), nil
	case "info":
		return c.info(rest)
	case "list":
		return c.listPets()
	case "index", "gallery", "browse", "all":
		return c.index(ctx, cfg, rest)
	case "install", "add":
		if rest == "" {
			call.Open(slash.OpenView("pet").WithArgument("index"))
			return slash.Answered("", slash.Wrong("pet", petUsage, "Name a pet from /pet index, a URL, or a pet file to install."))
		}
		return c.installPet(ctx, cfg, rest, call.Cwd)
	case "rename":
		return c.renamePet(rest)
	case "remove", "uninstall":
		return c.removePet(rest)
	case "export":
		return c.exportPet(rest, call.Cwd)
	}
	return slash.Answered("", slash.Wrong("pet", petUsage, "/pet has no "+strs.Typed(head)+" verb."))
}

// summary says how many pets are installed and where to go from there.
func (c commands) summary() string {
	installed, broken, err := c.store.List()
	if err != nil {
		return "The installed pets could not be read: " + strs.Full(err.Error())
	}
	if len(installed) == 0 {
		return "No pet is installed yet. /pet install <name> installs one from /pet index, and /hatch draws your own."
	}
	hatched, downloaded := 0, 0
	for _, p := range installed {
		switch {
		case p.Hatched():
			hatched++
		case p.Downloaded:
			downloaded++
		}
	}
	said := fmt.Sprintf("%s installed (%d hatched, %d downloaded). /pet list names them and /pet info <name> describes one.",
		strs.Capital(strs.Count(len(installed), "pet")), hatched, downloaded)
	if len(broken) > 0 {
		said += " " + strs.Capital(strs.Count(len(broken), "pet folder")) + " could not be loaded: /doctor says why."
	}
	return said
}

// named returns the installed pet a command names, or the only installed pet when it names none.
func (c commands) named(name string) (store.Installed, error) {
	if name = strings.TrimSpace(name); name != "" {
		found, err := c.store.Find(name)
		if err != nil {
			return store.Installed{}, fmt.Errorf("No pet named %s is installed. /pet list names the installed pets.", name)
		}
		return found, nil
	}
	installed, _, err := c.store.List()
	switch {
	case err != nil:
		return store.Installed{}, fmt.Errorf("The installed pets could not be read: %s", strs.Full(err.Error()))
	case len(installed) == 0:
		return store.Installed{}, errors.New("No pet is installed yet. /pet install <name> installs one, and /hatch draws your own.")
	case len(installed) > 1:
		return store.Installed{}, errors.New("Name the pet: " + strs.Count(len(installed), "pet") + " are installed, and /pet list names them.")
	}
	return installed[0], nil
}

// info describes a pet's sprite sheet: its grid, cell size, frame time, the frames of every row, the row each state plays, the looking
// poses and the opaque box.
func (c commands) info(name string) (string, error) {
	found, err := c.named(name)
	if err != nil {
		return "", err
	}
	lines := []string{cmp.Or(found.Title, found.Name) + " (" + found.Name + ")"}
	if found.About != "" {
		lines = append(lines, found.About)
	}
	switch {
	case found.Hatched():
		lines = append(lines, "Origin: hatched with /hatch.")
	case found.Downloaded:
		lines = append(lines, "Origin: downloaded from "+cmp.Or(found.From, "the pet index")+".")
	default:
		lines = append(lines, "Origin: added from a file.")
	}
	data, err := os.ReadFile(found.Sheet)
	if err != nil {
		return strings.Join(append(lines, "The sprite sheet could not be read: "+strs.Full(err.Error())), "\n"), nil
	}
	sheet, err := pet.Decode(data)
	if err != nil {
		return strings.Join(append(lines, "The sprite sheet could not be decoded: "+strs.Full(err.Error())), "\n"), nil
	}
	cols, rows := sheet.Size()
	counts := sheet.Counts()
	layout := sheet.Layout()
	frames := make([]string, 0, len(layout))
	for _, row := range layout {
		frames = append(frames, fmt.Sprintf("%s %d", row, counts[row]))
	}
	played := make([]string, 0, len(pet.States))
	for _, state := range pet.States {
		row := pet.Row(state, rows)
		if len(sheet.Frames(state)) == 0 {
			row = 0
		}
		played = append(played, fmt.Sprintf("%s on %s", state, layout[min(row, len(layout)-1)]))
	}
	box := sheet.Bounds()
	looks := "none"
	switch n := len(sheet.Looks()); {
	case n > pet.Directions:
		looks = "all 16 directions and the neutral pose"
	case n == pet.Directions:
		looks = "all 16 directions"
	}
	lines = append(lines,
		fmt.Sprintf("Sheet: %d by %d cells of %dx%d pixels, a frame every %d ms.", cols, rows, pet.FrameW, pet.FrameH,
			pet.Frame.Milliseconds()),
		"Frames per row: "+strings.Join(frames, ", ")+".",
		"States: "+strings.Join(played, ", ")+".",
		"Looking poses: "+looks+".",
		fmt.Sprintf("Opaque box: %dx%d pixels at %d, %d of each cell.", box.Dx(), box.Dy(), box.Min.X, box.Min.Y),
		"Revision: "+store.Revision(found.Pet)+".")
	return strings.Join(lines, "\n"), nil
}

func (c commands) listPets() (string, error) {
	installed, _, err := c.store.List()
	if err != nil {
		return "", fmt.Errorf("Could not list pets: %s", strs.Full(err.Error()))
	}
	if len(installed) == 0 {
		return "No pets are installed yet. Use /pet install <name> or /hatch to create a pet.", nil
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Installed pets (%d):\n", len(installed))
	for _, p := range installed {
		line := fmt.Sprintf("- %s (%s)", cmp.Or(p.Title, p.Name), p.Name)
		if p.About != "" {
			line += ": " + p.About
		}
		out.WriteString(line + "\n")
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

// index lists the catalog entries whose name or title holds words, the installed ones marked, at most indexShown of them.
func (c commands) index(ctx context.Context, cfg *config.Config, words string) (string, error) {
	entries, err := c.store.Index(ctx, cfg, false)
	if err != nil {
		return "", fmt.Errorf("The pet index could not be read: %s", strs.Full(err.Error()))
	}
	query := strings.ToLower(strings.TrimSpace(words))
	var lines []string
	matched := 0
	for _, e := range entries {
		if query != "" && !strings.Contains(strings.ToLower(e.Name), query) && !strings.Contains(strings.ToLower(e.Title), query) {
			continue
		}
		matched++
		if len(lines) >= indexShown {
			continue
		}
		line := "- " + e.Name
		if e.Title != "" && e.Title != e.Name {
			line += ": " + e.Title
		}
		var about []string
		if e.Kind != "" {
			about = append(about, e.Kind)
		}
		if e.By != "" {
			about = append(about, "by "+e.By)
		}
		if _, err := c.store.Find(e.Name); err == nil {
			about = append(about, "installed")
		}
		if len(about) > 0 {
			line += " (" + strings.Join(about, ", ") + ")"
		}
		lines = append(lines, line)
	}
	if matched == 0 {
		if query != "" {
			return "No pet in " + store.IndexOf(cfg) + " matches " + strs.Typed(words) + ".", nil
		}
		return "The pet index at " + store.IndexOf(cfg) + " lists no pets.", nil
	}
	said := fmt.Sprintf("Pets in %s (%d):\n%s", store.IndexOf(cfg), matched, strings.Join(lines, "\n"))
	if matched > len(lines) {
		said += fmt.Sprintf("\nAnd %d more. /pet index <words> narrows the list.", matched-len(lines))
	}
	return said + "\n/pet install <name> installs one.", nil
}

// installPet installs the pet target names: a URL the server downloads, a pet file on this computer (a relative path is read from the
// session's folder), or an index entry.
func (c commands) installPet(ctx context.Context, cfg *config.Config, target, cwd string) (string, error) {
	request, err := pet.InstallFrom(target, cwd)
	if err != nil {
		return "", err
	}
	var installed store.Installed
	switch {
	case request.GetAddress() != "":
		installed, err = c.store.Fetch(ctx, cfg, request.GetAddress())
	case len(request.GetData()) > 0:
		installed, err = c.store.Take(request.GetData(), request.GetFile())
	default:
		installed, err = c.store.Install(ctx, cfg, request.GetEntry(), false)
	}
	if err != nil {
		return "", fmt.Errorf("Could not install pet: %s", strs.Full(err.Error()))
	}
	c.notify(installed.Name)
	return "Installed pet " + cmp.Or(installed.Title, installed.Name) + " as " + installed.Name + ".", nil
}

func (c commands) renamePet(rest string) (string, error) {
	name, title, _ := strings.Cut(rest, " ")
	if name, title = strings.TrimSpace(name), strings.TrimSpace(title); name == "" || title == "" {
		return slash.Answered("", slash.Wrong("pet", petUsage, "Name the pet and its new title: /pet rename <name> <title>."))
	}
	if _, err := c.store.Find(name); err != nil {
		return "", errors.New("No pet named " + name + " is installed.")
	}
	renamed, err := c.store.Rename(name, title)
	if err != nil {
		return "", fmt.Errorf("Could not rename pet: %s", strs.Full(err.Error()))
	}
	c.notify(name, renamed)
	if renamed != name {
		return "Renamed pet " + name + " to " + title + ", now named " + renamed + ".", nil
	}
	return "Renamed pet " + name + " to " + title + ".", nil
}

func (c commands) removePet(name string) (string, error) {
	target := strings.TrimSpace(name)
	if target == "" {
		return slash.Answered("", slash.Wrong("pet", petUsage, "Name the pet to remove: /pet remove <name>."))
	}
	removed, err := c.store.Remove(target)
	if err != nil {
		return "", fmt.Errorf("Could not remove pet %s: %s", target, strs.Full(err.Error()))
	}
	if !removed {
		return "", errors.New("No pet named " + target + " is installed.")
	}
	c.notify(target)
	return "Removed pet " + target + ".", nil
}

// exportPet writes a pet's zip archive to file, a folder or a path ending in a separator taking the archive's own name, and a relative
// path or no file at all landing in the session's folder, or the home folder when the command runs with no session.
func (c commands) exportPet(rest, cwd string) (string, error) {
	name, file, _ := strings.Cut(rest, " ")
	if _, err := c.store.Find(name); name == "" || err != nil {
		name, file = "", rest
	}
	found, err := c.named(name)
	if err != nil {
		return "", err
	}
	data, err := c.store.Export(found.Name)
	if err != nil {
		return "", fmt.Errorf("Could not export pet %s: %s", found.Name, strs.Full(err.Error()))
	}
	base := cwd
	if base == "" {
		if base, err = os.UserHomeDir(); err != nil {
			return "", errors.New("This server has no home folder to save the zip in. Name a full path: /pet export <name> <file>.")
		}
	}
	file = strings.TrimSpace(file)
	zipped := found.Name + ".zip"
	path := fsx.ExpandHome(file)
	switch {
	case file == "":
		path = filepath.Join(base, zipped)
	case !filepath.IsAbs(path):
		path = filepath.Join(base, path)
	}
	if fsx.IsDir(path) || strings.HasSuffix(file, "/") || strings.HasSuffix(file, string(os.PathSeparator)) {
		path = filepath.Join(path, zipped)
	}
	if err := fsx.Write(path, data, 0o644); err != nil {
		return "", fmt.Errorf("Could not write the zip to %s: %s", path, strs.Full(err.Error()))
	}
	return "Saved " + cmp.Or(found.Title, found.Name) + " to " + path + ".", nil
}

// petValues completes the verbs of /pet and the installed pets the verbs that take one name.
func (c commands) petValues(_ context.Context, ask slash.Ask) []slash.Value {
	switch len(ask.Words) {
	case 0:
		return []slash.Value{
			{Text: "status", About: "Count the installed pets"},
			{Text: "info", About: "Describe a pet's sprite sheet"},
			{Text: "list", About: "List installed pets"},
			{Text: "index", About: "List the pets of the catalog"},
			{Text: "install", About: "Install a pet from the index, a URL or a file"},
			{Text: "rename", About: "Rename an installed pet"},
			{Text: "remove", About: "Remove an installed pet"},
			{Text: "export", About: "Save an installed pet as a zip"},
		}
	case 1:
		switch strings.ToLower(ask.Words[0]) {
		case "info", "rename", "remove", "uninstall", "export":
			listed, _, err := c.store.List()
			if err != nil {
				return nil
			}
			out := make([]slash.Value, 0, len(listed))
			for _, p := range listed {
				out = append(out, slash.Value{Text: p.Name, About: cmp.Or(p.Title, p.About)})
			}
			return out
		}
	}
	return nil
}

// hatch acts on the profile's newest hatch, or starts hatching the pet the argument describes. A word that names no verb, or "keep"
// with words after it while no hatched pet waits, starts a description.
func (c commands) hatch(ctx context.Context, call *slash.Call) (string, error) {
	cfg := call.Config
	arg := strings.TrimSpace(call.Argument)
	head, rest, _ := strings.Cut(arg, " ")
	verb, rest := strings.ToLower(head), strings.TrimSpace(rest)
	newest := newestOf(c.hatches.List(cfg.Profile()))
	switch {
	case arg == "":
		call.Open(slash.OpenView("hatch"))
		return c.hatchStatus(cfg, newest), nil
	case verb == "status" && rest == "":
		return c.hatchStatus(cfg, newest), nil
	case (verb == "stop" || verb == "cancel" || verb == "discard") && rest == "":
		return c.stopHatch(newest)
	case verb == "pick" && rest == "":
		return slash.Answered("", slash.Wrong("hatch", hatchUsage, "Name the look to hatch: /hatch pick <number>."))
	case verb == "pick" && isNumber(rest):
		n, _ := strconv.Atoi(rest)
		return c.pickLook(cfg, newest, n)
	case verb == "another" && rest == "":
		return c.anotherLook(cfg, newest)
	case verb == "resume" && rest == "":
		return c.resumeHatch(cfg, newest)
	case verb == "keep" && (rest == "" || newest != nil && newest.State == hatchery.Ready):
		return c.keepHatch(newest, rest)
	}
	it, err := c.hatches.Start(ctx, cfg, arg, "", 0, "", cfg.GetBool(petconfig.HatchLooking))
	if err != nil {
		return "", err
	}
	return it.Said() + " /hatch status follows it.", nil
}

// isNumber reports whether text is a whole number of decimal digits.
func isNumber(text string) bool {
	_, err := strconv.Atoi(text)
	return err == nil && strings.Trim(text, "0123456789") == ""
}

// newestOf returns the newest hatch that has not ended among hatches, ordered newest first, or the newest of all when every one ended.
func newestOf(hatches []hatchery.Hatch) *hatchery.Hatch {
	for i := range hatches {
		if !hatches[i].Ended() {
			return &hatches[i]
		}
	}
	if len(hatches) > 0 {
		return &hatches[0]
	}
	return nil
}

// hatchStatus says where the newest hatch stands, or how /hatch draws a pet when none is being hatched.
func (c commands) hatchStatus(cfg *config.Config, newest *hatchery.Hatch) string {
	if newest != nil && (!newest.Ended() || newest.State == hatchery.Failed) {
		return newest.Summary()
	}
	service := cmp.Or(strings.TrimSpace(cfg.GetString(petconfig.HatchService)), "the default image service")
	style := cmp.Or(strings.TrimSpace(cfg.GetString(petconfig.HatchStyle)), "auto")
	return fmt.Sprintf("No pet is being hatched. /hatch <description> draws one with %s in the %s style and offers %s to pick from, "+
		"as the Hatching settings of /settings say.", service, style, strs.Count(max(1, cfg.GetInt(petconfig.HatchLooks)), "look"))
}

// stopHatch stops the newest hatch that runs or waits, or discards it when it failed, deleting its pictures.
func (c commands) stopHatch(newest *hatchery.Hatch) (string, error) {
	if newest == nil || newest.Ended() && newest.State != hatchery.Failed {
		return "No pet is being hatched.", nil
	}
	it, err := c.hatches.Discard(newest.ID)
	if err != nil {
		return "", err
	}
	if it.State == hatchery.Cancelled {
		return "Stopped hatching " + it.Title + " and deleted its pictures.", nil
	}
	return "Discarded " + it.Title + " and deleted its pictures.", nil
}

// pickLook hatches look n, counted from 1, of the newest hatch waiting for a pick.
func (c commands) pickLook(cfg *config.Config, newest *hatchery.Hatch, n int) (string, error) {
	if newest == nil || newest.State != hatchery.Picking {
		return "", errors.New("No hatch is waiting for a look to be picked. /hatch status says where the hatch stands.")
	}
	it, err := c.hatches.Pick(cfg, newest.ID, n-1)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Hatching look %d of %s. %s /hatch status follows it.", n, it.Title, it.Said()), nil
}

// anotherLook draws one more look for the newest hatch waiting for a pick.
func (c commands) anotherLook(cfg *config.Config, newest *hatchery.Hatch) (string, error) {
	if newest == nil || newest.State != hatchery.Picking {
		return "", errors.New("No hatch is waiting for a look to be picked. /hatch status says where the hatch stands.")
	}
	it, err := c.hatches.Another(cfg, newest.ID)
	if err != nil {
		return "", err
	}
	return "Drawing another look for " + it.Title + ". /hatch status follows it.", nil
}

// resumeHatch continues the newest hatch when it stopped or failed.
func (c commands) resumeHatch(cfg *config.Config, newest *hatchery.Hatch) (string, error) {
	if newest == nil || newest.State != hatchery.Stopped && newest.State != hatchery.Failed {
		return "", errors.New("No stopped or failed hatch is waiting to be continued.")
	}
	it, err := c.hatches.Resume(cfg, newest.ID)
	if err != nil {
		return "", err
	}
	return "Continuing " + it.Title + ". " + it.Said(), nil
}

// keepHatch installs the newest hatched pet, under title when one is given.
func (c commands) keepHatch(newest *hatchery.Hatch, title string) (string, error) {
	if newest == nil || newest.State != hatchery.Ready {
		return "", errors.New("No hatched pet is waiting to be kept. /hatch status says where the hatch stands.")
	}
	it, installed, err := c.hatches.Keep(newest.ID, title)
	if err != nil {
		return "", err
	}
	c.notify(installed.Name)
	return "Kept " + it.Title + " as the pet " + installed.Name + ". /pet export " + installed.Name + " saves it as a zip.", nil
}

// hatchValues completes the verbs of /hatch and the looks of the newest hatch waiting for a pick.
func (c commands) hatchValues(_ context.Context, ask slash.Ask) []slash.Value {
	switch len(ask.Words) {
	case 0:
		return []slash.Value{
			{Text: "status", About: "Say where the newest hatch stands"},
			{Text: "stop", About: "Stop the hatch and delete its pictures"},
			{Text: "pick", About: "Hatch one of the looks drawn"},
			{Text: "another", About: "Draw one more look to pick from"},
			{Text: "keep", About: "Keep the hatched pet"},
			{Text: "discard", About: "Discard the hatch and its pictures"},
			{Text: "resume", About: "Continue a stopped or failed hatch"},
		}
	case 1:
		if strings.ToLower(ask.Words[0]) != "pick" || ask.Config == nil {
			return nil
		}
		newest := newestOf(c.hatches.List(ask.Config.Profile()))
		if newest == nil || newest.State != hatchery.Picking {
			return nil
		}
		out := make([]slash.Value, 0, len(newest.Drawn))
		for _, look := range newest.Drawn {
			out = append(out, slash.Value{Text: strconv.Itoa(look + 1), About: "Look " + strconv.Itoa(look+1) + " of " + newest.Title})
		}
		return out
	}
	return nil
}

// notify raises a pet change naming the pets that moved, for every profile since installed pets are shared.
func (c commands) notify(names ...string) {
	c.changes.Raise(hooks.Change{Topic: hooks.ChangedPet, IDs: names})
}
