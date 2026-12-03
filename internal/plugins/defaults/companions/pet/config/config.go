package config

import "time"

// DefaultSleep is how long nothing happens before the pet falls asleep, unless Sleep says otherwise.
const DefaultSleep = 10 * time.Minute

const (
	Key = "pet"
	// The pet shows, which installed pet it is, how it is drawn, how large and how wide in text blocks, how long nothing happens before it
	// falls asleep, and whether it looks toward the pointer and what happens
	Enabled = Key + ".enabled"
	Chosen  = Key + ".chosen"
	Drawing = Key + ".drawing"
	Size    = Key + ".size"
	Width   = Key + ".width"
	Sleep   = Key + ".sleep"
	Look    = Key + ".look"
	// Address of the index of pets that can be installed
	Index = Key + ".index"
	// How /hatch draws a pet: the image service it draws with, the style it asks for, the first looks drawn to pick from, and whether it
	// draws the ways the pet looks too
	Hatch        = Key + ".hatch"
	HatchService = Hatch + ".service"
	HatchStyle   = Hatch + ".style"
	HatchLooks   = Hatch + ".looks"
	HatchLooking = Hatch + ".looking"
)

// Most first looks a hatch draws to pick from
const MostLooks = 4

// Ways Drawing draws the pet: the best the terminal is found to draw, one way named, text blocks, or not at all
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
