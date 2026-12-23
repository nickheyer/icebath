package config

import terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"

const (
	Key = terminalconfig.Key + ".vercel_sandbox"
	// Base container image or VCR repository[:tag] for new sandboxes.
	Image = Key + ".image"
	// Deprecated language runtime setting; overrides Image when set.
	Runtime = Key + ".runtime"
	// Authentication token, project ID, and team ID.
	Token     = Key + ".token"
	ProjectID = Key + ".project_id"
	TeamID    = Key + ".team_id"
	// Development OIDC token containing project and team claims.
	OIDCToken = Key + ".oidc_token"
)

// DefaultImage is the base image used when Image is unset.
const DefaultImage = "vercel/sandbox/universal:latest"

// Runtimes lists supported values for the deprecated Runtime setting.
var Runtimes = []string{"node24", "node22", "python3.13"}
