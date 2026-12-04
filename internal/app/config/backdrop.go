package config

import (
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/brand"
)

// Kind of thing a picture of the backdrop is, which the app registers its picker under: icebath's, none, or a file
const PickPicture = "picture"

// Name the pictures of each size of the backdrop are kept under
var sizeNames = map[brand.Size]string{brand.Large: "large", brand.Medium: "medium", brand.Small: "small"}

// Setting that says what a picture of the backdrop is: the art or the logo of a size
func BackdropKey(slot brand.Slot) string {
	if slot.Logo {
		return Theme + "." + sizeNames[slot.Size] + ".logo"
	}
	return Theme + "." + sizeNames[slot.Size] + ".art"
}

// The picture of the backdrop each of its settings is of, by the key of the setting
func Backdrops() map[string]brand.Slot {
	slots := map[string]brand.Slot{}
	for _, size := range brand.Sizes() {
		for _, slot := range []brand.Slot{{Size: size}, {Logo: true, Size: size}} {
			slots[BackdropKey(slot)] = slot
		}
	}
	return slots
}

// Settings of the backdrop, listed on the page of Theme: the art and the logo of each size
func backdrop() config.Sections {
	var sections config.Sections
	for i, size := range brand.Sizes() {
		title := strs.Capital(sizeNames[size])
		when := "Used in smaller windows."
		if cols, rows := size.Room(); cols > 0 {
			when = "Used when the window fits " + strconv.Itoa(cols) + " by " + strconv.Itoa(rows) + " cells."
		}
		art, logo := brand.Slot{Size: size}, brand.Slot{Logo: true, Size: size}
		sections = append(sections, config.Section{
			Key:    Theme + "." + sizeNames[size],
			Parent: Theme,
			Into:   Theme,
			Order:  i + 1,
			Title:  title,
			About:  "Art and logo for " + sizeNames[size] + " windows",
			Settings: []config.Setting{
				{Key: BackdropKey(art), Title: title + " art", About: when, Default: brand.Default(art), Empty: true, Picks: PickPicture},
				{Key: BackdropKey(logo), Title: title + " logo", About: when, Default: brand.Default(logo), Empty: true, Picks: PickPicture},
			},
		})
	}
	return sections
}
