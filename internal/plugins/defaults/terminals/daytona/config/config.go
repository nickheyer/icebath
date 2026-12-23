package config

import terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"

const (
	Key = terminalconfig.Key + ".daytona"
	// Base image for sandboxes.
	Image = Key + ".image"
	// Daytona API key.
	APIKey = Key + ".api_key"
	APIURL = Key + ".api_url"
	// Region for new sandboxes (empty uses the account default).
	Target = Key + ".target"
)

// StandardURL is the default Daytona API URL.
const StandardURL = "https://app.daytona.io/api"
