package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/display"
	"github.com/nickheyer/icebath/v2/pkg/pet"
	"github.com/nickheyer/icebath/v2/pkg/pictures"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var drawingModes = []string{
	pictures.Auto,
	pictures.Kitty,
	pictures.ITerm,
	pictures.Sixel,
	pictures.Blocks,
	pictures.Off,
}

type commands struct {
	store   *store.Store
	changes *hooks.Changes
}

// Register adds /pet (alias /pets) and /hatch to registry.
func Register(registry *slash.Registry, pets *store.Store, changes *hooks.Changes) {
	registry.Register(commands{store: pets, changes: changes})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{
		{
			Name:        "pet",
			Aliases:     []string{"pets"},
			Usage:       "[on|off|toggle|status|info|list|index|use <name>|install <name>|size <scale>|draw <mode>|look <on|off>|rename <name> <title>|remove <name>|preview|<name>]",
			Help:        "Show, hide, choose, install, or configure your companion pet",
			Run:         c.pet,
			Values:      c.values,
			LocalOnly:   true,
			Sessionless: true,
			UiAction:    slash.OpenView("pet"),
		},
		{
			Name:        "hatch",
			Usage:       "[description]",
			Help:        "Create a custom companion pet from a description",
			Run:         c.hatch,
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
	verb := strings.ToLower(strings.TrimSpace(head))
	rest = strings.TrimSpace(rest)

	switch verb {
	case "":
		call.Open(slash.OpenView("pet"))
		return c.statusSummary(cfg), nil
	case "status", "info":
		return c.statusSummary(cfg), nil
	case "show", "on":
		return c.setShown(cfg, true)
	case "off", "hide", "away":
		return c.setShown(cfg, false)
	case "toggle":
		return c.setShown(cfg, !cfg.GetBool(petconfig.Enabled))
	case "list":
		call.Open(slash.OpenView("pet"))
		return c.listPets(cfg)
	case "index", "gallery", "browse", "all":
		call.Open(slash.OpenView("pet").WithArgument("index"))
		return c.listPets(cfg)
	case "use", "select", "choose", "pick":
		if rest == "" {
			call.Open(slash.OpenView("pet"))
			return c.listPets(cfg)
		}
		return c.choosePet(ctx, cfg, rest)
	case "install", "add":
		if rest == "" {
			call.Open(slash.OpenView("pet").WithArgument("index"))
			return c.listPets(cfg)
		}
		return c.installPet(ctx, cfg, rest)
	case "size", "scale":
		return c.setSize(cfg, rest)
	case "draw", "drawing", "mode":
		return c.setDrawing(cfg, rest)
	case "look":
		return c.setLook(cfg, rest)
	case "rename":
		return c.renamePet(cfg, rest)
	case "remove", "uninstall":
		return c.removePet(cfg, rest)
	case "preview", "watch":
		// A preview is the pet drawn and moving, which only a client can show. The text says which pet that is.
		call.Open(slash.OpenView("pet").WithArgument(arg))
		return c.statusSummary(cfg), nil
	default:
		return c.choosePet(ctx, cfg, arg)
	}
}

// hatch opens the hatchery, where a pet is drawn from a description, and says which image service and style it draws with.
func (c commands) hatch(_ context.Context, call *slash.Call) (string, error) {
	call.Open(slash.OpenView("hatch").WithArgument(strings.TrimSpace(call.Argument)))
	service := cmp.Or(strings.TrimSpace(call.Config.GetString(petconfig.HatchService)), "the default image service")
	style := cmp.Or(strings.TrimSpace(call.Config.GetString(petconfig.HatchStyle)), "auto")
	return fmt.Sprintf("The hatchery draws with %s in the %s style and offers %s to pick from. Its image service, style and count are "+
		"the Hatchery settings of /settings.", service, style, strs.Count(max(1, call.Config.GetInt(petconfig.HatchLooks)), "look")), nil
}

func (c commands) setShown(cfg *config.Config, shown bool) (string, error) {
	var title string
	if shown {
		chosen, ok := c.store.Chosen(cfg)
		if !ok {
			return "", errors.New("No pet is installed yet. /pet install <name> installs one, and /hatch creates your own.")
		}
		title = chosen.Title
	}
	if err := cfg.Change(petconfig.Enabled, shown); err != nil {
		return "", fmt.Errorf("Could not update pet visibility: %s", strs.Full(err.Error()))
	}
	c.notify(cfg)
	if !shown {
		return "Pet hidden.", nil
	}
	if title != "" {
		return "Pet shown (" + title + ").", nil
	}
	return "Pet shown.", nil
}

func (c commands) choosePet(ctx context.Context, cfg *config.Config, name string) (string, error) {
	name = strings.TrimSpace(name)
	installed, err := c.store.Find(name)
	if errors.Is(err, store.ErrNoPet) {
		installed, err = c.store.Install(ctx, cfg, name, false)
	}
	if err != nil {
		return "", fmt.Errorf("Could not select pet %s: %s", name, strs.Full(err.Error()))
	}
	if err := cfg.SetAll(map[string]any{petconfig.Chosen: installed.Name, petconfig.Enabled: true}); err != nil {
		return "", fmt.Errorf("Could not save selected pet: %s", strs.Full(err.Error()))
	}
	c.notify(cfg, installed.Name)
	return "Selected pet " + cmp.Or(installed.Title, installed.Name) + ".", nil
}

func (c commands) installPet(ctx context.Context, cfg *config.Config, target string) (string, error) {
	var installed store.Installed
	var err error
	if strings.HasPrefix(target, "https://") || strings.HasPrefix(target, "http://") {
		installed, err = c.store.Fetch(ctx, cfg, target)
	} else {
		installed, err = c.store.Install(ctx, cfg, target, false)
	}
	if err != nil {
		return "", fmt.Errorf("Could not install pet: %s", strs.Full(err.Error()))
	}
	if !cfg.GetBool(petconfig.Enabled) || strings.TrimSpace(cfg.GetString(petconfig.Chosen)) == "" {
		if err := cfg.SetAll(map[string]any{petconfig.Chosen: installed.Name, petconfig.Enabled: true}); err != nil {
			return "", fmt.Errorf("Installed pet %s, but could not activate it: %s", installed.Title, strs.Full(err.Error()))
		}
	}
	c.notify(cfg, installed.Name)
	return "Installed pet " + cmp.Or(installed.Title, installed.Name) + ".", nil
}

func (c commands) setSize(cfg *config.Config, raw string) (string, error) {
	if raw == "" {
		return fmt.Sprintf("Pet size is %.2g (range %.1f to %.1f).", currentSize(cfg), pet.MinScale, pet.MaxScale), nil
	}
	// ParseFloat reads "nan" as a number that no bound below rejects, so it is refused by name.
	scale, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(scale) || scale < pet.MinScale || scale > pet.MaxScale {
		return "", fmt.Errorf("Pet size must be a number between %.1f and %.1f.", pet.MinScale, pet.MaxScale)
	}
	if err := cfg.Change(petconfig.Size, scale); err != nil {
		return "", fmt.Errorf("Could not update pet size: %s", strs.Full(err.Error()))
	}
	c.notify(cfg)
	return "Pet size set to " + raw + ".", nil
}

func (c commands) setDrawing(cfg *config.Config, raw string) (string, error) {
	if raw == "" {
		return "Pet rendering is " + cmp.Or(strings.TrimSpace(cfg.GetString(petconfig.Drawing)), pictures.Auto) + ".", nil
	}
	mode := strings.ToLower(strings.TrimSpace(raw))
	if mode == "blocks" {
		mode = pictures.Blocks
	}
	if !slices.Contains(drawingModes, mode) {
		return "", errors.New("Unknown rendering mode " + raw + ". Use " + strs.Or(drawingModes) + ".")
	}
	if err := cfg.Change(petconfig.Drawing, mode); err != nil {
		return "", fmt.Errorf("Could not update pet rendering: %s", strs.Full(err.Error()))
	}
	c.notify(cfg)
	return "Pet rendering set to " + mode + ".", nil
}

func (c commands) setLook(cfg *config.Config, raw string) (string, error) {
	now := cfg.GetBool(petconfig.Look)
	if strings.EqualFold(raw, "status") || strings.EqualFold(raw, "show") {
		return "Pet activity tracking is " + onOff(now) + ".", nil
	}
	next, ok := display.Flag(raw, now)
	if !ok {
		return "", errors.New("Usage: /pet look [on|off|toggle|status].")
	}
	if err := cfg.Change(petconfig.Look, next); err != nil {
		return "", fmt.Errorf("Could not update pet activity tracking: %s", strs.Full(err.Error()))
	}
	c.notify(cfg)
	return "Pet activity tracking is " + onOff(next) + ".", nil
}

func (c commands) renamePet(cfg *config.Config, rest string) (string, error) {
	if rest == "" {
		return "", errors.New("Usage: /pet rename <name> <new title>.")
	}
	first, title, hasTwo := strings.Cut(rest, " ")
	title = strings.TrimSpace(title)
	oldName := strings.TrimSpace(first)
	if !hasTwo {
		chosen, ok := c.store.Chosen(cfg)
		if !ok {
			return "", errors.New("Usage: /pet rename <name> <new title>.")
		}
		oldName, title = chosen.Name, rest
	} else if _, err := c.store.Find(oldName); err != nil {
		chosen, ok := c.store.Chosen(cfg)
		if !ok {
			return "", errors.New("No pet named " + oldName + " is installed.")
		}
		oldName, title = chosen.Name, rest
	}
	newName, err := c.store.Rename(oldName, title)
	if err != nil {
		return "", fmt.Errorf("Could not rename pet: %s", strs.Full(err.Error()))
	}
	if newName != oldName {
		if names, err := profile.Names(cfg); err == nil {
			for _, each := range names {
				settings := cfg.In(each)
				if strings.TrimSpace(settings.GetString(petconfig.Chosen)) == oldName {
					_ = settings.Change(petconfig.Chosen, newName)
				}
			}
		}
	}
	c.notify(nil, oldName, newName)
	return "Renamed pet to " + title + ".", nil
}

func (c commands) removePet(cfg *config.Config, name string) (string, error) {
	target := strings.TrimSpace(name)
	if target == "" {
		chosen, ok := c.store.Chosen(cfg)
		if !ok {
			return "", errors.New("No pet is installed.")
		}
		target = chosen.Name
	}
	removed, err := c.store.Remove(target)
	if err != nil {
		return "", fmt.Errorf("Could not remove pet %s: %s", target, strs.Full(err.Error()))
	}
	if !removed {
		return "", errors.New("No pet named " + target + " is installed.")
	}
	if names, err := profile.Names(cfg); err == nil {
		for _, each := range names {
			settings := cfg.In(each)
			if strings.TrimSpace(settings.GetString(petconfig.Chosen)) == target {
				_ = settings.SetAll(map[string]any{petconfig.Chosen: "", petconfig.Enabled: false})
			}
		}
	}
	c.notify(nil, target)
	return "Removed pet " + target + ".", nil
}

func (c commands) statusSummary(cfg *config.Config) string {
	shown := onOff(cfg.GetBool(petconfig.Enabled))
	drawing := cmp.Or(strings.TrimSpace(cfg.GetString(petconfig.Drawing)), pictures.Auto)
	look := onOff(cfg.GetBool(petconfig.Look))
	size := currentSize(cfg)
	installed, _, _ := c.store.List()
	chosen, ok := c.store.Chosen(cfg)
	if !ok {
		return fmt.Sprintf("No pet is installed yet (display %s, rendering %s, size %.2g). /pet install <name> installs one, and /hatch creates your own.",
			shown, drawing, size)
	}
	return fmt.Sprintf("Pet: %s (%s), display %s, rendering %s, size %.2g, follow activity %s (%s installed).",
		cmp.Or(chosen.Title, chosen.Name), chosen.Name, shown, drawing, size, look, strs.Count(len(installed), "pet"))
}

func (c commands) listPets(cfg *config.Config) (string, error) {
	installed, _, err := c.store.List()
	if err != nil {
		return "", fmt.Errorf("Could not list pets: %s", strs.Full(err.Error()))
	}
	if len(installed) == 0 {
		return "No pets are installed yet. Use /pet install <name> or /hatch to create a pet.", nil
	}
	active := ""
	if chosen, ok := c.store.Chosen(cfg); ok {
		active = chosen.Name
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Installed pets (%d):\n", len(installed))
	for _, p := range installed {
		mark := ""
		if p.Name == active {
			mark = " [active]"
		}
		line := fmt.Sprintf("- %s (%s)%s", cmp.Or(p.Title, p.Name), p.Name, mark)
		if p.About != "" {
			line += ": " + p.About
		}
		out.WriteString(line + "\n")
	}
	return strings.TrimRight(out.String(), "\n"), nil
}

func (c commands) values(_ context.Context, ask slash.Ask) []slash.Value {
	installedValues := func() []slash.Value {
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
	switch len(ask.Words) {
	case 0:
		return append([]slash.Value{
			{Text: "on", About: "Show your companion pet"},
			{Text: "off", About: "Hide your companion pet"},
			{Text: "toggle", About: "Toggle pet visibility"},
			{Text: "status", About: "Show current pet status"},
			{Text: "list", About: "List installed pets"},
			{Text: "index", About: "Browse the pet gallery"},
			{Text: "use", About: "Select an installed pet"},
			{Text: "install", About: "Install a pet from the index or a URL"},
			{Text: "size", About: "Set pet scale"},
			{Text: "draw", About: "Set rendering protocol"},
			{Text: "look", About: "Toggle activity tracking"},
			{Text: "rename", About: "Rename an installed pet"},
			{Text: "remove", About: "Remove an installed pet"},
			{Text: "preview", About: "Preview pet animations"},
		}, installedValues()...)
	case 1:
		switch strings.ToLower(ask.Words[0]) {
		case "use", "select", "choose", "pick", "rename", "remove", "uninstall":
			return installedValues()
		case "draw", "drawing", "mode":
			return []slash.Value{
				{Text: pictures.Auto, About: "Best supported graphics protocol"},
				{Text: pictures.Kitty, About: "Kitty graphics protocol"},
				{Text: pictures.ITerm, About: "iTerm2 inline images"},
				{Text: pictures.Sixel, About: "Sixel graphics"},
				{Text: pictures.Blocks, About: "Colored text blocks"},
				{Text: pictures.Off, About: "Hide the pet"},
			}
		case "look":
			return []slash.Value{
				{Text: "on", About: "Follow pointer and window activity"},
				{Text: "off", About: "Stay centered"},
				{Text: "status", About: "Show current tracking mode"},
			}
		}
	}
	return nil
}

func (c commands) notify(cfg *config.Config, names ...string) {
	who := ""
	if cfg != nil {
		who = cfg.Profile()
	}
	c.changes.Raise(hooks.Change{Topic: hooks.ChangedPet, Profile: who, IDs: names})
}

func currentSize(cfg *config.Config) float64 {
	raw := cfg.Get(petconfig.Size)
	switch v := raw.(type) {
	case float64:
		return pet.Clamp(v)
	case float32:
		return pet.Clamp(float64(v))
	case int:
		return pet.Clamp(float64(v))
	}
	return pet.DefaultScale
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}
