// Package pictures lists the ways a terminal can draw pictures. Settings store the way a user asks for, and a terminal app reads it to
// choose how it draws a picture. A terminal app reports the protocols its terminal draws and the way it drew a picture, and the doctor and
// the status report read those names. The package draws nothing, so servers, settings and every client share one set of names.
package pictures

// Ways to draw pictures that a setting asks for: the best protocol the terminal supports, kitty graphics, sixel, iTerm2 images, blocks of
// colored text, or nothing
const (
	Auto   = "auto"
	Kitty  = "kitty"
	Sixel  = "sixel"
	ITerm  = "iterm"
	Blocks = "unicode"
	Off    = "off"
)

// Protocol names that a terminal app reports for its terminal and for each picture it draws: kitty graphics in cells, kitty graphics placed
// by position, sixel, iTerm2 images, and no protocol at all. ProtocolKittyCells reads like the Kitty setting value, which asks for either
// kitty protocol.
const (
	ProtocolKittyCells  = "kitty"
	ProtocolKittyPlaced = "kitty placed"
	ProtocolSixel       = "sixel"
	ProtocolITerm       = "iterm2"
	ProtocolNone        = "none"
)

// Way names for a picture drawn with no protocol, reported beside the protocol names: blocks of colored text, or nothing at all because
// the setting turned pictures off or the picture is hidden
const (
	WayBlocks = "blocks"
	WayOff    = "off"
)
