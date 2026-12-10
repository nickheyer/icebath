package config

import "time"

// DefaultSleep is the inactivity timeout before the pet falls asleep.
const DefaultSleep = 10 * time.Minute

const (
	Key = "pet"
	// Companion widget settings.
	Enabled = Key + ".enabled"
	Chosen  = Key + ".chosen"
	Drawing = Key + ".drawing"
	Size    = Key + ".size"
	Width   = Key + ".width"
	Sleep   = Key + ".sleep"
	Look    = Key + ".look"
	// Index is the pet catalog URL.
	Index = Key + ".index"
	// Hatching configuration settings.
	Hatch        = Key + ".hatch"
	HatchService = Hatch + ".service"
	HatchStyle   = Hatch + ".style"
	HatchLooks   = Hatch + ".looks"
	HatchLooking = Hatch + ".looking"
)

// MostLooks is the maximum number of initial look candidates per hatch.
const MostLooks = 4

// PickPet is the picker key registered by the Pets screen.
const PickPet = "pet"
