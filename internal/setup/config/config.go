package config

const (
	Key = "setup"
	// The steps of setting icebath up open by themselves as the app starts while something icebath needs is not set up
	Open = Key + ".open"
	// Whether the agent offers to learn about the user at the very first message of the install: ProfileAsk or ProfileOff
	ProfileOffer = Key + ".profile_offer"
	// Tips of the first days already told, each by its name, so none is told twice
	Seen = Key + ".seen"
)

// Values of ProfileOffer
const (
	ProfileAsk = "ask"
	ProfileOff = "off"
)

// Names of the tips Seen keeps: the agent's offer at the first message, the tip of the app after a long tool with every tool call shown,
// and the tip after a message sent while a reply was running
const (
	TipProfile  = "profile_offer"
	TipProgress = "tool_progress"
	TipBusy     = "busy_input"
)
