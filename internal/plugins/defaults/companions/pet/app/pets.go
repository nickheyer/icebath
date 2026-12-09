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
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/gfx"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// fileMost is the size limit for a pet file that the window sends to the server.
const fileMost = 32 << 20

// pets is one window's Pets screen: the installed pets, and rows that install and hatch more. listed is the server's last list, loaded is
// set once it answered and err has its failure, and rows and cells are made from the list. asked counts the reads asked for and heard is
// the newest one taken, so a read that answers after a later one is dropped.
type pets struct {
	c            *companion
	kit          *tui.Kit
	hub          *cards.Hub
	list         *cards.List
	listed       *petv1.ListResponse
	loaded       bool
	err          error
	rows         []petRow
	cells        [][]string
	asked, heard int
}

// petRow is one Pets screen row: an installed pet, or a row that installs from the index, installs from an address or a file, or
// hatches a pet.
type petRow struct {
	pet     *petv1.Pet
	index   bool
	address bool
	hatch   bool
}

// open opens the Pets screen and runs then once the pets are read.
func (p *pets) open(then func() tea.Cmd) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Pets",
		Glyph:   t.Glyphs.Card,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{petsContext},
		Primary: "hub.use",
		Status:  p.status,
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
				p.hub.Busy("Reading the pets...")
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
	p.hub.Busy("Reading the pets...")
	return tea.Batch(cmd, p.load(then))
}

// withPet returns an action that runs do with the row's pet, and does nothing on a row without a pet.
func (p *pets) withPet(do func(it *petv1.Pet) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if i < 0 || i >= len(p.rows) || p.rows[i].pet == nil {
			return nil
		}
		return do(p.rows[i].pet)
	}
}

// status returns the frame's trailer: the pet beside the windows and how this terminal draws it, or that the pet is hidden.
func (p *pets) status() string {
	switch {
	case p.listed == nil || len(p.listed.GetPets()) == 0:
		return ""
	case !p.listed.GetShown():
		return "Hidden"
	}
	way := p.c.kit.Env.Graphics.Pick(p.c.set.way)
	if way.Off {
		return titleOf(p.listed, p.listed.GetChosen()) + " · rendering off"
	}
	return titleOf(p.listed, p.listed.GetChosen()) + " · " + way.Protocol.Words()
}

// titleOf returns the title of the installed pet with the name, and the name itself when no such pet is installed.
func titleOf(listed *petv1.ListResponse, name string) string {
	for _, it := range listed.GetPets() {
		if it.GetName() == name {
			return it.GetTitle()
		}
	}
	return name
}

// load reads the pets again, then runs then. A read that answers after a later read was asked is dropped, and a failed read raises its
// reason once as a toast.
func (p *pets) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	return tui.Async(func() func() tea.Cmd {
		listed, err := p.c.service.List(p.kit.Env.Ctx, &petv1.ListRequest{})
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if at > p.heard {
				p.heard = at
				p.hub.Quiet()
				p.loaded, p.err = true, err
				if err == nil {
					p.listed = listed
				}
				p.order()
				p.list.Refresh()
				if err != nil {
					cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
				}
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// order makes the rows and their cells once the pets are read: each pet with the shown one marked, then the rows that add more pets.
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
	p.cells = append(p.cells, []string{"Install from the index", opens, render.Dim("Pets from petdex.dev", t)},
		[]string{"Install from an address or a file", opens, render.Dim("A zip, a pet.json or a sheet", t)},
		[]string{"Hatch a new pet", opens, render.Dim("Drawn from your description", t)})
}

// detail returns the lines under the list for a pet: its description, its source, its rows and frames, and whether it looks around.
func (p *pets) detail(it *petv1.Pet) []string {
	t := p.kit.Env.Theme
	lines := []string{render.Heading(it.GetTitle(), t)}
	if about := strings.TrimSpace(it.GetDescription()); about != "" {
		lines = append(lines, about)
	}
	switch {
	case it.GetHatched():
		lines = append(lines, render.Dim("Hatched with /hatch. Included in backups.", t))
	case it.GetDownloaded() && it.GetEntry() != "":
		lines = append(lines, render.Dim("Installed from the index as "+it.GetEntry()+". Downloaded again after a restore.", t))
	case it.GetDownloaded():
		lines = append(lines, render.Dim("Downloaded from "+it.GetFrom()+".", t))
	default:
		lines = append(lines, render.Dim("Added from your files. Included in backups.", t))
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
		lines = append(lines, render.Dim("Does not look around: its sheet has no looking poses.", t))
	case !p.c.set.look:
		lines = append(lines, render.Dim("Follow activity is turned off in the settings.", t))
	default:
		lines = append(lines, render.Dim("Looks toward the pointer and the window's activity.", t))
	}
	return lines
}

// hints returns the buttons for the highlighted row.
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

// use runs the row: it shows the row's pet, or opens the screen for more pets.
func (p *pets) use(row petRow) tea.Cmd {
	switch {
	case row.pet != nil:
		return p.choose(row.pet.GetName())
	case row.index:
		return p.index()
	case row.address:
		return p.kit.Ask(p.hub, "Install a pet", cards.Field{ID: "from", Label: "Address or file",
			Help: "A pet zip, a pet.json beside its sheet, or a sheet."},
			"Install", func(from string) tea.Cmd { return p.install(from) })
	}
	return p.kit.Open(hatchScreen, "")
}

// choose shows the pet with the name beside the windows, installing it from the index first when it is not installed.
func (p *pets) choose(name string) tea.Cmd {
	p.hub.Busy("Showing " + name + "...")
	return tui.Call(p.hub, func() (*petv1.PetResponse, error) {
		return p.c.service.Choose(p.kit.Env.Ctx, &petv1.NameRequest{Name: name})
	}, func(chosen *petv1.PetResponse) tea.Cmd {
		return tea.Batch(p.hub.Done("Showing "+chosen.GetPet().GetTitle()+"."), p.c.chose(p.kit, chosen.GetPet().GetName()), p.load(nil))
	})
}

// install installs a pet from an address, a file on this computer or the index by its name, and shows it.
func (p *pets) install(from string) tea.Cmd {
	request, err := installRequest(from)
	if err != nil {
		return p.hub.Fail(err.Error())
	}
	request.Choose = true
	p.hub.Busy("Installing...")
	return tui.Call(p.hub, func() (*petv1.PetResponse, error) {
		return p.c.service.Install(p.kit.Env.Ctx, request)
	}, func(installed *petv1.PetResponse) tea.Cmd {
		return tea.Batch(p.hub.Done("Installed and showed "+installed.GetPet().GetTitle()+"."), p.c.chose(p.kit, installed.GetPet().GetName()),
			p.load(nil))
	})
}

// installRequest returns the install request for the given pet: an address to download, a local file read here and sent, otherwise an index
// pet's name.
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
			return nil, fmt.Errorf("The file is over the %d MB limit for pets.", fileMost>>20)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("The file could not be read: %v.", err)
		}
		return &petv1.InstallRequest{Data: data, File: filepath.Base(path)}, nil
	case err == nil:
		return nil, errors.New("That is a folder. Give a pet zip, a sheet, or an address.")
	case strings.ContainsAny(from, `/\`) && !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("The file could not be read: %v.", err)
	case strings.ContainsAny(from, `/\`):
		return nil, fmt.Errorf("There is no file at %s.", from)
	}
	return &petv1.InstallRequest{Entry: from}, nil
}

// index opens the index pets to pick from, with the installed pets marked, and installs and shows the picked pet.
func (p *pets) index() tea.Cmd {
	p.hub.Busy("Reading the pet index...")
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
			group, detail := "More from petdex", e.GetKind()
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
			return p.hub.Fail("The index does not list any pets.")
		}
		intro := []string{"The pet you pick is installed and shown."}
		return p.kit.PickFrom(p.hub, "Install a pet", intro, "Install", choices, "", func(choice tui.Choice) tea.Cmd {
			return p.choose(choice.ID)
		})
	})
}

// rename asks for a new title and gives it to the pet, with the name made from that title when no other pet has that name.
func (p *pets) rename(it *petv1.Pet) tea.Cmd {
	return p.kit.Ask(p.hub, "Rename "+it.GetTitle(), cards.Field{ID: "title", Label: "Title", Value: it.GetTitle(), Select: true},
		"Rename", func(title string) tea.Cmd {
			p.hub.Busy("Renaming...")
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

// remove removes the pet after the user confirms.
func (p *pets) remove(it *petv1.Pet) tea.Cmd {
	what := "It can be installed again from its source."
	if !it.GetDownloaded() {
		what = "It is deleted permanently unless a backup has it."
	}
	p.list.Confirm(cards.Question{Text: "Remove " + it.GetTitle() + "? " + what, Verb: "Remove", Deletes: true}, func() tea.Cmd {
		p.hub.Busy("Removing...")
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

// export saves the pet as a zip to a file on this computer: the file given, otherwise one asked for, in the window's folder by default.
func (p *pets) export(it *petv1.Pet, to string) tea.Cmd {
	if to == "" {
		suggested := filepath.Join(p.kit.Env.WorkDir(), it.GetName()+".zip")
		return p.kit.Ask(p.hub, "Export "+it.GetTitle(), cards.Field{ID: "file", Label: "File", Value: suggested, Select: true},
			"Export", func(file string) tea.Cmd { return p.export(it, file) })
	}
	p.hub.Busy("Exporting...")
	return tui.Call(p.hub, func() (string, error) {
		return exportPet(p.kit, p.c, it.GetName(), to)
	}, func(saved string) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Saved "+it.GetTitle()+" to "+saved+"."))
	})
}

// exportPet writes the pet's zip to a file on this computer and returns the file written. A folder, or a path ending in a separator,
// gets the zip's own file name.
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

// words runs /pet with its arguments. Without arguments it opens the Pets screen. Show, off and toggle show or hide the pet, list installs
// from the index, and install installs from an address, a file or the index. Size and draw change how the pet is drawn. Rename, remove,
// export and info act on the pet named first, and on the shown pet when none is named, and preview watches one. Any other argument is
// the name of a pet to show.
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
		return c.save(kit, petconfig.Size, rest, "Set the pet's size to "+rest+".")
	case "draw", "drawing", "mode":
		return c.save(kit, petconfig.Drawing, strconv.Quote(strings.ToLower(rest)), "Set the pet's rendering to "+rest+".")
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

// named runs the action on the installed pet named by the first argument. When no pet has that name and the arguments may be more than a
// name, it runs the action on the shown pet.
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

// find returns the installed pet with the name. It returns nil when no such pet is installed.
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

// show shows or hides the pet, and reports it in a toast.
func (c *companion) show(kit *tui.Kit, shown bool) tea.Cmd {
	return tui.Async(func() func() tea.Cmd {
		response, err := c.service.Show(kit.Env.Ctx, &petv1.ShowRequest{Shown: shown})
		return func() tea.Cmd {
			if err != nil {
				return kit.WM.Toast(lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			if !shown {
				return tea.Batch(kit.WM.Toast("The pet is hidden.", wm.Info, wm.DefaultToastTTL), kit.Changed(petconfig.Enabled, "false"))
			}
			return tea.Batch(kit.WM.Toast("The pet is shown.", wm.Info, wm.DefaultToastTTL), c.chose(kit, response.GetName()))
		}
	})
}

// chose has this terminal follow the pet that the server now shows for the profile, at once, without waiting for the settings watch.
func (c *companion) chose(kit *tui.Kit, name string) tea.Cmd {
	return tea.Batch(kit.Changed(petconfig.Chosen, strconv.Quote(name)), kit.Changed(petconfig.Enabled, "true"))
}

// save saves one of the pet's settings, the value as YAML, and reports the change in a toast.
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
				return kit.WM.Toast(lang.Reason(err), wm.Warn, wm.DefaultToastTTL)
			}
			return tea.Batch(kit.WM.Toast(said, wm.Info, wm.DefaultToastTTL), kit.Changed(key, used))
		}
	})
}

// info opens the shown pet's page: its name and sheet, its size and state, whether it looks around, and how this terminal draws it. The
// sheet's frames were counted off the UI loop as it was read.
func (c *companion) info(kit *tui.Kit) tea.Cmd {
	if c.sheet == nil || c.off() {
		return kit.WM.Toast("No pet is shown. Show a pet with /pet show.", wm.Info, wm.DefaultToastTTL)
	}
	t := kit.Env.Theme
	cols, rows := c.sheet.Size()
	var frames []string
	for _, row := range c.rows {
		frames = append(frames, fmt.Sprintf("%s %d", row, c.counts[row]))
	}
	lines := []string{
		render.Heading(c.title, t),
		"Name: " + c.name,
		fmt.Sprintf("Sheet: %d by %d frames of %dx%d pixels", cols, rows, pet.FrameW, pet.FrameH),
		"Frames: " + strings.Join(frames, " · "),
		"Size: " + strconv.FormatFloat(c.set.scale, 'g', 4, 64),
		"State: " + stageWords[c.state],
		"Follow activity: " + c.lookWords(),
		"Rendering: " + c.wayWords(c.set.way),
		"Terminal: " + kit.Env.Graphics.Describe(),
	}
	page := cards.NewPage(kit.Env, cards.PageSpec{Title: "Pet", Key: Screen + ".info", Lines: func(int) []string { return lines }})
	_, cmd := kit.Show(Screen+".info", page)
	return cmd
}

// modeWords has the protocol modes that the Rendering setting can force, with the setting's option titles.
var modeWords = map[string]string{pictures.Kitty: "kitty graphics", pictures.ITerm: "iTerm2 images", pictures.Sixel: "sixel"}

// fallback returns why this terminal draws the pet in text blocks when the mode forces a protocol the terminal does not support, and ""
// otherwise.
func (c *companion) fallback(mode string) string {
	asked, forced := modeWords[mode]
	if !forced || c.kit.Env.Graphics.Pick(mode).Protocol != gfx.None {
		return ""
	}
	return "this terminal does not support " + asked
}

// wayWords returns how this terminal draws pictures in the mode, with the reason when it falls back to text blocks.
func (c *companion) wayWords(mode string) string {
	pick := c.kit.Env.Graphics.Pick(mode)
	if pick.Off {
		return "off"
	}
	if why := c.fallback(mode); why != "" {
		return pick.Protocol.Words() + " because " + why
	}
	return pick.Protocol.Words()
}
