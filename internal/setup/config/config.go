package config

const (
	Key = "setup"
	// Open enables opening setup automatically at startup when required settings are missing.
	Open = Key + ".open"
	// ProfileOffer controls whether the agent offers user personalization on the first message: ProfileAsk or ProfileOff.
	ProfileOffer = Key + ".profile_offer"
	// Seen records tip identifiers already shown to the user.
	Seen = Key + ".seen"
)

// Values for ProfileOffer.
const (
	ProfileAsk = "ask"
	ProfileOff = "off"
)

// Tip identifiers tracked in Seen.
const (
	TipProfile  = "profile_offer"
	TipProgress = "tool_progress"
	TipBusy     = "busy_input"
)
