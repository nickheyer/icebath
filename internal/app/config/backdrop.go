package config

import (
	"strconv"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind for the picker the app registers for a backdrop picture: icebath's picture, no picture, or a file
const PickPicture = "picture"

// Backdrop sizes, picked by the room a window has. Each size has its own art and its own logo
const (
	SizeLarge  = "large"
	SizeMedium = "medium"
	SizeSmall  = "small"
)

// Values for a backdrop picture setting besides a file path: icebath's picture, or no picture
const (
	PictureOwn  = "icebath"
	PictureNone = ""
)

// Backdrop is the picture one backdrop setting keeps: the art or the logo for a size
type Backdrop struct {
	Size string
	Logo bool
}

// Backdrop sizes from the largest, with the cells across and the rows a window needs for each. The smallest size needs no room
var sizes = []struct {
	name       string
	cols, rows int
}{{SizeLarge, 112, 21}, {SizeMedium, 72, 14}, {SizeSmall, 0, 0}}

// Sizes returns the backdrop sizes from the largest
func Sizes() []string {
	names := make([]string, 0, len(sizes))
	for _, size := range sizes {
		names = append(names, size.name)
	}
	return names
}

// BackdropKey returns the setting key for a backdrop picture
func BackdropKey(picture Backdrop) string {
	if picture.Logo {
		return Theme + "." + picture.Size + ".logo"
	}
	return Theme + "." + picture.Size + ".art"
}

// BackdropDefault returns the picture a backdrop setting starts with: icebath's logo at every size, and icebath's art at every size except
// the smallest, which starts with no art
func BackdropDefault(picture Backdrop) string {
	if !picture.Logo && picture.Size == SizeSmall {
		return PictureNone
	}
	return PictureOwn
}

// Backdrops returns the picture for each backdrop setting, by setting key
func Backdrops() map[string]Backdrop {
	pictures := map[string]Backdrop{}
	for _, size := range sizes {
		for _, picture := range []Backdrop{{Size: size.name}, {Size: size.name, Logo: true}} {
			pictures[BackdropKey(picture)] = picture
		}
	}
	return pictures
}

// Returns the backdrop sections, listed on the Theme page: the art and the logo for each size
func backdrop() config.Sections {
	var sections config.Sections
	for i, size := range sizes {
		title := strs.Capital(size.name)
		when := "Used in smaller windows."
		if size.cols > 0 {
			when = "Used when the window fits " + strconv.Itoa(size.cols) + " by " + strconv.Itoa(size.rows) + " cells."
		}
		art, logo := Backdrop{Size: size.name}, Backdrop{Size: size.name, Logo: true}
		sections = append(sections, config.Section{
			Key:    Theme + "." + size.name,
			Parent: Theme,
			Into:   Theme,
			Order:  i + 1,
			Title:  title,
			About:  "Art and logo for " + size.name + " windows",
			Settings: []config.Setting{
				{Key: BackdropKey(art), Title: title + " art", About: when, Default: BackdropDefault(art), Empty: true, Picks: PickPicture},
				{Key: BackdropKey(logo), Title: title + " logo", About: when, Default: BackdropDefault(logo), Empty: true, Picks: PickPicture},
			},
		})
	}
	return sections
}
