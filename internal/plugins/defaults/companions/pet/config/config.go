package config

const (
	Key = "pet"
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
