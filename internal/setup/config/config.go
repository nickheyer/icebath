package config

const (
	Key = "setup"
	// ProfileOffer controls whether the agent offers user personalization on the first message: ProfileAsk or ProfileOff.
	ProfileOffer = Key + ".profile_offer"
	// Seen records the one-time offers the agent already made in this profile.
	Seen = Key + ".seen"
)

// Values for ProfileOffer.
const (
	ProfileAsk = "ask"
	ProfileOff = "off"
)

// One-time offers tracked in Seen.
const (
	OfferProfile = "profile_offer"
)
