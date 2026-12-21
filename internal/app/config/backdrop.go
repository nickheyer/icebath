package config

import (
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// PickPicture is the picker kind for backdrop image settings.
const PickPicture = "picture"

// Backdrop layout size buckets, each with separate art and logo settings.
const (
	SizeLarge  = "large"
	SizeMedium = "medium"
	SizeSmall  = "small"
)

// Built-in backdrop values when not using a custom file path.
const (
	PictureOwn  = "icebath"
	PictureNone = ""
)

// Backdrop identifies an art or logo setting for a layout size.
type Backdrop struct {
	Size string
	Logo bool
}

// Backdrop size thresholds ordered largest first (minimum columns and rows).
var sizes = []struct {
	name       string
	cols, rows int
}{{SizeLarge, 112, 21}, {SizeMedium, 72, 14}, {SizeSmall, 0, 0}}

// Sizes returns backdrop size names ordered largest first.
func Sizes() []string {
	names := make([]string, 0, len(sizes))
	for _, size := range sizes {
		names = append(names, size.name)
	}
	return names
}

// BackdropKey returns the config key for a backdrop slot.
func BackdropKey(picture Backdrop) string {
	if picture.Logo {
		return Theme + "." + picture.Size + ".logo"
	}
	return Theme + "." + picture.Size + ".art"
}

// BackdropDefault returns the default value for a backdrop slot ("icebath", except small art which defaults to none).
func BackdropDefault(picture Backdrop) string {
	if !picture.Logo && picture.Size == SizeSmall {
		return PictureNone
	}
	return PictureOwn
}

// Backdrops maps every backdrop setting key to its Backdrop descriptor.
func Backdrops() map[string]Backdrop {
	pictures := map[string]Backdrop{}
	for _, size := range sizes {
		for _, picture := range []Backdrop{{Size: size.name}, {Size: size.name, Logo: true}} {
			pictures[BackdropKey(picture)] = picture
		}
	}
	return pictures
}

// backdrop defines the Theme sub-sections for large, medium, and small art and logos.
func backdrop() config.Sections {
	var sections config.Sections
	for i, size := range sizes {
		title := strs.Capital(size.name)
		help := "Shown when the terminal is smaller than medium."
		if size.cols > 0 {
			help = "Shown when the terminal fits at least " + strconv.Itoa(size.cols) + " columns and " + strconv.Itoa(size.rows) + " rows."
		}
		art, logo := Backdrop{Size: size.name}, Backdrop{Size: size.name, Logo: true}
		sections = append(sections, config.Section{
			Key:     Theme + "." + size.name,
			Parent:  Theme,
			Into:    Theme,
			Order:   i + 1,
			Title:   title,
			About:   "Art and logo for " + size.name + " layouts",
			Clients: []string{config.ClientTUI},
			Settings: []config.Setting{
				{Key: BackdropKey(art), Title: title + " art", About: "Backdrop art for " + size.name + " layouts.",
					Help: help, Default: BackdropDefault(art), Empty: true, Picks: PickPicture},
				{Key: BackdropKey(logo), Title: title + " logo", About: "Logo for " + size.name + " layouts.",
					Help: help, Default: BackdropDefault(logo), Empty: true, Picks: PickPicture},
			},
		})
	}
	return sections
}
