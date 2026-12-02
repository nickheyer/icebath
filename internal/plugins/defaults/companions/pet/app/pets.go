package app

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	petv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/pet/v1"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Most bytes of a file of a pet the window hands the server
const fileMost = 32 << 20

// The Pets screen of one window: the installed pets, and rows that install, add and hatch more
type pets struct {
	c    *companion
	kit  *tui.Kit
	hub  *cards.Hub
	list *cards.List
	// What the server listed last, whether it answered and how it failed, and the rows made of it with the count of their changes
	listed *petv1.ListResponse
	loaded bool
	err    error
	rows   []petRow
	cells  [][]string
	// Count of the reads asked and the newest one taken, so a read that answers after a later one is dropped
	asked, heard int
}

// Row of the Pets screen: an installed pet, or one that installs from the index, installs from an address or a file, or hatches a pet
type petRow struct {
	pet     *petv1.Pet
	index   bool
	address bool
	hatch   bool
}

// Opens the Pets screen, then runs then once the pets are read
func (p *pets) open(then func() tea.Cmd) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Pets",
		Glyph:   t.Glyphs.Card,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{petsContext},
		Primary: "hub.use",
		Intro:   p.intro,
		Columns: []render.Column{{}, {}, {}},
		Rows:    func() [][]string { return p.cells },
		Group: func(i int) string {
			if p.rows[i].pet != nil {
				return "Installed"
			}
			return "More pets"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) || p.rows[i].pet == nil {
				return nil
			}
			return p.detail(p.rows[i].pet)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.add": true, "hub.refresh": true, "pets.hatch": true},
		Hints: func(_ *cards.List, i int) []wm.Hint { return p.hints(i) },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return p.use(p.rows[i]) },
			"hub.add": func(*cards.List, int) tea.Cmd { return p.index() },
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading the pets…")
				return p.load(nil)
			},
			"hub.remove":   p.withPet(p.remove),
			"pets.show":    p.withPet(func(it *petv1.Pet) tea.Cmd { return p.choose(it.GetName()) }),
			"pets.preview": p.withPet(func(it *petv1.Pet) tea.Cmd { return p.c.preview(p.kit, it.GetName()) }),
			"pets.rename":  p.withPet(p.rename),
			"pets.export":  p.withPet(func(it *petv1.Pet) tea.Cmd { return p.export(it, "") }),
			"pets.hatch":   func(*cards.List, int) tea.Cmd { return p.kit.Open(hatchScreen, "") },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Reading the pets…")
	return tea.Batch(cmd, p.load(then))
}

// Runs the action with the pet of the row, nothing for a row of no pet
func (p *pets) withPet(do func(it *petv1.Pet) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) || p.rows[i].pet == nil {
			return nil
		}
		return do(p.rows[i].pet)
	}
}

// Lines above the rows: whether a pet shows, and how this terminal draws it
func (p *pets) intro() []string {
	t := p.kit.Env.Theme
	if p.listed == nil {
		return nil
	}
	c := p.c
	var lines []string
	switch {
	case len(p.listed.GetPets()) == 0:
		lines = append(lines, render.Dim("No pet is installed yet. Install one from the index, or hatch one of your own.", t))
	case !p.listed.GetShown():
		lines = append(lines, render.Dim("The pet is put away. Show one to have it beside the chats.", t))
	default:
		lines = append(lines, "Beside the chats: "+render.Heading(titleOf(p.listed, p.listed.GetChosen()), t)+render.Dim(" · drawn with "+c.drawnWords(), t))
	}
	for _, broken := range p.listed.GetBroken() {
		lines = append(lines, render.Warm(broken.GetName()+" can't be used: "+strs.Full(broken.GetWhy()), t))
	}
	return lines
}

// Title of the installed pet of the name, the name itself when none is
func titleOf(listed *petv1.ListResponse, name string) string {
	for _, it := range listed.GetPets() {
		if it.GetName() == name {
			return it.GetTitle()
		}
	}
	return name
}

// Reads the pets again, then runs then; a read that answers after one asked later is dropped
func (p *pets) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		listed, err := p.c.service.List(p.kit.Env.Ctx, &petv1.ListRequest{})
		return func() tea.Cmd {
			if at > p.heard {
				p.heard = at
				p.hub.Quiet()
				p.loaded, p.err = true, err
				if err == nil {
					p.listed = listed
				}
				p.order()
				p.list.Refresh()
			}
			if then != nil {
				return then()
			}
			return nil
		}
	})
}

// Rows once the pets are read, and their cells: each pet, the one shown marked, then the rows that bring more pets
func (p *pets) order() {
	t := p.kit.Env.Theme
	p.rows, p.cells = nil, nil
	if p.listed == nil {
		return
	}
	for _, it := range p.listed.GetPets() {
		mark := " "
		if p.listed.GetShown() && it.GetName() == p.listed.GetChosen() {
			mark = render.Good("●", t)
		}
		source := "downloaded"
		switch {
		case it.GetHatched():
			source = "hatched"
		case !it.GetDownloaded():
			source = "your own"
		}
		p.rows = append(p.rows, petRow{pet: it})
		p.cells = append(p.cells, []string{mark + " " + it.GetTitle(), render.Dim(it.GetName(), t), render.Dim(source, t)})
	}
	opens := render.Dim(t.Glyphs.Forward, t)
	p.rows = append(p.rows, petRow{index: true}, petRow{address: true}, petRow{hatch: true})
	p.cells = append(p.cells, []string{"Install from the index", opens, render.Dim("The pets of petdex.dev", t)},
		[]string{"Install from an address or a file", opens, render.Dim("A zip, a pet.json or a sheet", t)},
		[]string{"Hatch a new pet", opens, render.Dim("Drawn from what you describe", t)})
}

// Lines under the list for a pet: what it is, where it came from, its rows and frames
func (p *pets) detail(it *petv1.Pet) []string {
	t := p.kit.Env.Theme
	lines := []string{render.Heading(it.GetTitle(), t)}
	if about := strings.TrimSpace(it.GetDescription()); about != "" {
		lines = append(lines, about)
	}
	switch {
	case it.GetHatched():
		lines = append(lines, render.Dim("Hatched with /hatch, kept in your backups.", t))
	case it.GetDownloaded() && it.GetEntry() != "":
		lines = append(lines, render.Dim("From the index, as "+it.GetEntry()+". Fetched again after a restore.", t))
	case it.GetDownloaded():
		lines = append(lines, render.Dim("Downloaded from "+it.GetFrom()+".", t))
	default:
		lines = append(lines, render.Dim("Your own, kept in your backups.", t))
	}
	var rows []string
	for _, row := range it.GetRows() {
		rows = append(rows, fmt.Sprintf("%s %d", row, it.GetFrames()[row]))
	}
	if len(rows) > 0 {
		lines = append(lines, render.Dim("Frames: "+strings.Join(rows, " · "), t))
	}
	switch {
	case !it.GetLooks():
		lines = append(lines, render.Dim("Keeps to its own moves: its sheet holds no ways to look around.", t))
	case !p.c.set.look:
		lines = append(lines, render.Dim("Can look around, which is turned off in the settings.", t))
	default:
		lines = append(lines, render.Dim("Looks around: toward the pointer and what happens in the window.", t))
	}
	return lines
}

// Buttons of the row in hand
func (p *pets) hints(i int) []wm.Hint {
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{{Action: "hub.add", Label: "install"}, {Action: "pets.hatch"}}
	}
	if p.rows[i].pet == nil {
		return []wm.Hint{{Action: "hub.use", Label: "open"}}
	}
	return []wm.Hint{{Action: "pets.show"}, {Action: "pets.preview"}, {Action: "pets.rename"}, {Action: "pets.export"},
		{Action: "hub.remove", Label: "remove"}}
}

// Runs the row: shows its pet, or opens what brings more pets
func (p *pets) use(row petRow) tea.Cmd {
	switch {
	case row.pet != nil:
		return p.choose(row.pet.GetName())
	case row.index:
		return p.index()
	case row.address:
		return p.kit.Ask(p.hub, "Install a pet", cards.Field{ID: "from", Label: "Address or file",
			Placeholder: "https://… or ~/Downloads/pet.zip", Help: "A zip of a pet, its pet.json with the sheet beside it, or a sheet of frames."},
			"Install", func(from string) tea.Cmd { return p.install(from) })
	}
	return p.kit.Open(hatchScreen, "")
}

// Shows the pet of the name beside the chats, installing it from the index first when it is not installed
func (p *pets) choose(name string) tea.Cmd {
	p.hub.Busy("Bringing out " + name + "…")
	return tui.Call(p.hub, func() (*petv1.PetResponse, error) {
		return p.c.service.Choose(p.kit.Env.Ctx, &petv1.NameRequest{Name: name})
	}, func(chosen *petv1.PetResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(chosen.GetPet().GetTitle()+" is out."), p.c.chose(p.kit, chosen.GetPet().GetName()), p.load(nil))
	})
}

// Installs a pet from an address, a file of this computer or the index by its name, and shows it
func (p *pets) install(from string) tea.Cmd {
	request, err := installRequest(from)
	if err != nil {
		return p.hub.Fail(err.Error())
	}
	request.Choose = true
	p.hub.Busy("Installing…")
	return tui.Call(p.hub, func() (*petv1.PetResponse, error) {
		return p.c.service.Install(p.kit.Env.Ctx, request)
	}, func(installed *petv1.PetResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(installed.GetPet().GetTitle()+" is installed and out."), p.c.chose(p.kit, installed.GetPet().GetName()),
			p.load(nil))
	})
}

// What installs the pet the words name: an address to download, a file of this computer read here and handed over, else the name of a pet
// of the index
func installRequest(from string) (*petv1.InstallRequest, error) {
	from = strings.TrimSpace(from)
	lower := strings.ToLower(from)
	if strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "http://") {
		return &petv1.InstallRequest{Address: from}, nil
	}
	path := fsx.ExpandHome(from)
	info, err := os.Stat(path)
	switch {
	case err == nil && info.Mode().IsRegular():
		if info.Size() > fileMost {
			return nil, errors.New("The file is larger than a pet is.")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("The file could not be read: %v.", err)
		}
		return &petv1.InstallRequest{Data: data, File: filepath.Base(path)}, nil
	case err == nil:
		return nil, errors.New("That is a folder. Name the zip of a pet, its sheet, or an address.")
	case strings.ContainsAny(from, `/\`) && !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("The file could not be read: %v.", err)
	case strings.ContainsAny(from, `/\`):
		return nil, fmt.Errorf("There is no file at %s.", from)
	}
	return &petv1.InstallRequest{Entry: from}, nil
}

// The pets of the index to pick one from, those installed marked, the one picked installed and shown
func (p *pets) index() tea.Cmd {
	p.hub.Busy("Reading the index of pets…")
	return tui.Call(p.hub, func() (*petv1.IndexResponse, error) {
		return p.c.service.Index(p.kit.Env.Ctx, &petv1.IndexRequest{})
	}, func(index *petv1.IndexResponse) tea.Cmd {
		p.hub.Quiet()
		entries := slices.Clone(index.GetEntries())
		slices.SortStableFunc(entries, func(a, b *petv1.Entry) int {
			rank := func(e *petv1.Entry) int {
				if e.GetInstalled() {
					return 0
				}
				if e.GetCurated() {
					return 1
				}
				return 2
			}
			return cmp.Compare(rank(a), rank(b))
		})
		choices := make([]tui.Choice, 0, len(entries))
		for _, e := range entries {
			group, detail := "More of petdex", e.GetKind()
			switch {
			case e.GetInstalled():
				group = "Installed"
			case e.GetCurated():
				group = "Picked by petdex"
			}
			if by := e.GetBy(); by != "" {
				detail += ", by " + by
			}
			choices = append(choices, tui.Choice{ID: e.GetName(), Title: e.GetTitle(), Detail: detail, Group: group})
		}
		if len(choices) == 0 {
			return p.hub.Fail("The index lists no pets.")
		}
		intro := []string{"Pets of " + index.GetIndex() + ". The one you pick is installed and shown beside the chats."}
		return p.kit.PickFrom(p.hub, "Install a pet", intro, "Install", choices, "", func(choice tui.Choice) tea.Cmd {
			return p.choose(choice.ID)
		})
	})
}

// Asks a new title for the pet and gives it that, and the name of that title when no other pet has it
func (p *pets) rename(it *petv1.Pet) tea.Cmd {
	return p.kit.Ask(p.hub, "Rename "+it.GetTitle(), cards.Field{ID: "title", Label: "Title", Value: it.GetTitle(), Select: true},
		"Rename", func(title string) tea.Cmd {
			p.hub.Busy("Renaming…")
			return tui.Call(p.hub, func() (*petv1.PetResponse, error) {
				return p.c.service.Rename(p.kit.Env.Ctx, &petv1.RenameRequest{Name: it.GetName(), Title: title})
			}, func(renamed *petv1.PetResponse) tea.Cmd {
				var cmd tea.Cmd
				if p.c.set.pick == it.GetName() {
					cmd = p.c.chose(p.kit, renamed.GetPet().GetName())
				}
				return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Renamed to "+renamed.GetPet().GetTitle()+"."), cmd, p.load(nil))
			})
		})
}

// Removes the pet once the person says so
func (p *pets) remove(it *petv1.Pet) tea.Cmd {
	what := "It can be installed again from where it came from."
	if !it.GetDownloaded() {
		what = "It is your own, so it is gone for good unless a backup holds it."
	}
	p.list.Confirm(cards.Question{Text: "Remove " + it.GetTitle() + "? " + what, Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing…")
		return tui.Call(p.hub, func() (*petv1.RemoveResponse, error) {
			return p.c.service.Remove(p.kit.Env.Ctx, &petv1.NameRequest{Name: it.GetName()})
		}, func(*petv1.RemoveResponse) tea.Cmd {
			var cmd tea.Cmd
			if p.c.set.pick == it.GetName() {
				cmd = tea.Batch(p.kit.Changed(petconfig.Chosen, strconv.Quote("")), p.kit.Changed(petconfig.Enabled, "false"))
			}
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Removed "+it.GetTitle()+"."), cmd, p.load(nil))
		})
	})
	return p.hub.PopTo(p.list)
}

// Saves the pet as a zip to a file of this computer: the one given, else one asked for, in the folder of the window by default
func (p *pets) export(it *petv1.Pet, to string) tea.Cmd {
	if to == "" {
		suggested := filepath.Join(p.kit.Env.WorkDir(), it.GetName()+".zip")
		return p.kit.Ask(p.hub, "Export "+it.GetTitle(), cards.Field{ID: "file", Label: "File", Value: suggested, Select: true},
			"Export", func(file string) tea.Cmd { return p.export(it, file) })
	}
	p.hub.Busy("Exporting…")
	return tui.Call(p.hub, func() (string, error) {
		return exportPet(p.kit, p.c, it.GetName(), to)
	}, func(saved string) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Saved "+it.GetTitle()+" to "+saved+"."))
	})
}

// Writes the zip of the pet to a file of this computer, a folder or a path ending in a separator taking the name of the zip: the file
// written
func exportPet(kit *tui.Kit, c *companion, name, to string) (string, error) {
	zipped, err := c.service.Export(kit.Env.Ctx, &petv1.NameRequest{Name: name})
	if err != nil {
		return "", err
	}
	path := fsx.ExpandHome(strings.TrimSpace(to))
	if !filepath.IsAbs(path) {
		path = filepath.Join(kit.Env.WorkDir(), path)
	}
	if fsx.IsDir(path) || strings.HasSuffix(to, "/") || strings.HasSuffix(to, string(os.PathSeparator)) {
		path = filepath.Join(path, zipped.GetFile())
	}
	if err := fsx.Write(path, zipped.GetData(), 0o644); err != nil {
		return "", fmt.Errorf("The zip could not be written to %s: %v.", path, err)
	}
	return path, nil
}

// Runs /pet with the words after it: none opens the Pets screen; show, off and toggle put the pet out or away; list installs from the
// index; install from an address, a file or the index; size and draw set how it is drawn; rename, remove, export and info act on a pet,
// the one shown when none is named; preview watches one; any other word is the name of a pet to show
func (c *companion) words(kit *tui.Kit, argument string) tea.Cmd {
	page := &pets{c: c, kit: kit}
	word, rest, _ := strings.Cut(argument, " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(word) {
	case "":
		return page.open(nil)
	case "toggle":
		return c.show(kit, !c.set.on)
	case "show", "on":
		return c.show(kit, true)
	case "off", "hide", "away":
		return c.show(kit, false)
	case "list", "gallery", "browse", "all", "index":
		return page.open(page.index)
	case "install", "add":
		if rest == "" {
			return page.open(page.index)
		}
		return page.open(func() tea.Cmd { return page.install(rest) })
	case "select", "choose", "pick":
		if rest == "" {
			return page.open(nil)
		}
		return page.open(func() tea.Cmd { return page.choose(rest) })
	case "size", "scale":
		return c.save(kit, petconfig.Size, rest, "Size: "+rest+".")
	case "draw", "drawing", "mode":
		return c.save(kit, petconfig.Drawing, strconv.Quote(strings.ToLower(rest)), "Drawn with: "+rest+".")
	case "rename":
		return page.open(func() tea.Cmd { return page.named(rest, true, page.rename) })
	case "remove", "uninstall":
		return page.open(func() tea.Cmd { return page.named(rest, false, page.remove) })
	case "export":
		return page.open(func() tea.Cmd {
			name, file, _ := strings.Cut(rest, " ")
			if page.find(name) == nil {
				name, file = "", rest
			}
			return page.named(name, false, func(it *petv1.Pet) tea.Cmd { return page.export(it, strings.TrimSpace(file)) })
		})
	case "info":
		return c.info(kit)
	case "preview", "watch":
		return c.preview(kit, rest)
	}
	return page.open(func() tea.Cmd { return page.choose(argument) })
}

// Runs the action on the pet the words start with the name of, else, where the words may be more than a name, on the pet shown
func (p *pets) named(words string, more bool, do func(it *petv1.Pet) tea.Cmd) tea.Cmd {
	name, _, _ := strings.Cut(words, " ")
	if it := p.find(name); it != nil {
		return do(it)
	}
	if words != "" && !more {
		return p.hub.Fail("No pet named " + words + " is installed.")
	}
	if it := p.find(p.listed.GetChosen()); it != nil {
		return do(it)
	}
	return p.hub.Fail("No pet is installed.")
}

// The installed pet of the name, nil for none
func (p *pets) find(name string) *petv1.Pet {
	if name == "" || p.listed == nil {
		return nil
	}
	for _, it := range p.listed.GetPets() {
		if it.GetName() == name {
			return it
		}
	}
	return nil
}

// Puts the pet out or away, saying so in a toast
func (c *companion) show(kit *tui.Kit, shown bool) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := c.service.Show(kit.Env.Ctx, &petv1.ShowRequest{Shown: shown})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(tui.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			if !shown {
				return tea.Batch(kit.WM.Toast("The pet is put away.", wm.Info, wm.DefaultToastTTL), kit.Changed(petconfig.Enabled, "false"))
			}
			return tea.Batch(kit.WM.Toast("The pet is out.", wm.Info, wm.DefaultToastTTL), c.chose(kit, response.GetName()))
		}
	})
}

// Has the window follow a pet the server now shows for the profile
func (c *companion) chose(kit *tui.Kit, name string) tea.Cmd {
	return tea.Batch(kit.Changed(petconfig.Chosen, strconv.Quote(name)), kit.Changed(petconfig.Enabled, "true"))
}

// Saves a setting of the pet, the value as YAML, and says so in a toast
func (c *companion) save(kit *tui.Kit, key, value, said string) tea.Cmd {
	if strings.TrimSpace(value) == "" || value == `""` {
		return kit.Open(Screen, "")
	}
	return tui.Async(func() func() tea.Cmd {
		_, err := c.settings.Set(kit.Env.Ctx, &configv1.SetRequest{Key: key, Value: value})
		used := value
		if err == nil {
			used, err = app.Used(kit.Env.Ctx, c.settings, key, "")
		}
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(tui.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			return tea.Batch(kit.WM.Toast(said, wm.Info, wm.DefaultToastTTL), kit.Changed(key, used))
		}
	})
}

// Panel of the pet shown: what it is, its sheet and how this window draws it
func (c *companion) info(kit *tui.Kit) tea.Cmd {
	if c.sheet == nil || !c.set.on {
		return kit.WM.Toast("No pet is out. /pet show brings one out.", wm.Info, wm.DefaultToastTTL)
	}
	t := kit.Env.Theme
	cols, rows := c.sheet.Size()
	counts := c.sheet.Counts()
	var frames []string
	for _, row := range c.sheet.Layout() {
		frames = append(frames, fmt.Sprintf("%s %d", row, counts[row]))
	}
	lines := []string{
		render.Heading(c.title, t),
		"Name: " + c.name,
		fmt.Sprintf("Sheet: %d by %d frames of %dx%d", cols, rows, pet.FrameW, pet.FrameH),
		"Frames: " + strings.Join(frames, " · "),
		fmt.Sprintf("Size: %s", strconv.FormatFloat(c.set.scale, 'g', 4, 64)),
		"Shown now: " + string(c.state),
		"Looks around: " + c.lookWords(),
		"Drawn with: " + c.drawnWords(),
		"Terminal: " + kit.Env.Graphics.Describe(),
	}
	page := cards.NewPage(kit.Env, cards.PageSpec{Title: "Pet", Key: Screen + ".info", Lines: func(int) []string { return lines }})
	_, cmd := kit.Show(Screen+".info", page)
	return cmd
}

// How the pet is drawn here, in words, with why when not as the setting asks
func (c *companion) drawnWords() string {
	way := c.proto.Words()
	switch c.set.way {
	case petconfig.DrawKitty, petconfig.DrawITerm, petconfig.DrawSixel:
		if c.proto == gfx.None {
			way += ", as this terminal is not found to draw " + c.set.way
		}
	}
	return way
}
