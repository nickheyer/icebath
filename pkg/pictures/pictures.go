// Package pictures decodes images and encodes them for terminal graphics protocols (kitty, sixel, iTerm2, and colored text blocks),
// and defines the shared terminal image rendering mode and protocol identifiers.
package pictures

// Configured rendering mode values stored in user settings.
const (
	Auto   = "auto"
	Kitty  = "kitty"
	Sixel  = "sixel"
	ITerm  = "iterm"
	Blocks = "unicode"
	Off    = "off"
)

// Terminal graphics protocol identifiers reported by clients (ProtocolKittyCells shares the "kitty" value with Kitty).
const (
	ProtocolKittyCells  = "kitty"
	ProtocolKittyPlaced = "kitty placed"
	ProtocolSixel       = "sixel"
	ProtocolITerm       = "iterm2"
	ProtocolNone        = "none"
)

// Fallback rendering mode identifiers reported when no graphics protocol is used.
const (
	WayBlocks = "blocks"
	WayOff    = "off"
)
