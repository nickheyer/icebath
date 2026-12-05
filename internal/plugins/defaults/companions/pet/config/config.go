package config

import "time"

// DefaultSleep is how long nothing happens before the pet falls asleep, unless Sleep says otherwise.
const DefaultSleep = 10 * time.Minute

const (
	Key = "pet"
	// Enabled through Look are the pet's settings: whether it shows, the chosen pet, its rendering, its size and text width, its sleep
	// delay, and whether it follows activity.
	Enabled = Key + ".enabled"
	Chosen  = Key + ".chosen"
	Drawing = Key + ".drawing"
	Size    = Key + ".size"
	Width   = Key + ".width"
	Sleep   = Key + ".sleep"
	Look    = Key + ".look"
	// Index is the pet index's address, the source for installing pets.
	Index = Key + ".index"
	// Hatch has the /hatch settings: the image service, the style, the first looks to pick from, and the looking poses.
	Hatch        = Key + ".hatch"
	HatchService = Hatch + ".service"
	HatchStyle   = Hatch + ".style"
	HatchLooks   = Hatch + ".looks"
	HatchLooking = Hatch + ".looking"
)

// MostLooks is the limit for a hatch's first looks.
const MostLooks = 4

// Rendering setting values: the best method the terminal supports, one named protocol, text blocks, or no drawing.
const (
	DrawAuto  = "auto"
	DrawKitty = "kitty"
	DrawITerm = "iterm"
	DrawSixel = "sixel"
	DrawText  = "unicode"
	DrawOff   = "off"
)

// Kind of thing Chosen names, which the Pets screen registers its picker under: the installed pets
const PickPet = "pet"
