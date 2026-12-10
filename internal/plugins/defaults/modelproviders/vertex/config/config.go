package config

import "github.com/nickheyer/icebath/v2/internal/config"

const (
	Name    = "vertex"
	Title   = "Google Vertex AI"
	BaseURL = "https://aiplatform.googleapis.com"
)

// Account field keys.
const CredentialsPath = "credentials_path"

// KeyFile configures the service account JSON key file path for an account.
var KeyFile = config.Setting{Key: CredentialsPath, Title: "Key", About: "Google service account JSON key file.",
	Default: "", Path: &config.Path{Kind: config.PathFile, Exists: true}}

// AccountProject overrides the provider Google Cloud project ID for a single account.
var AccountProject = config.Setting{Key: Project, Title: "Project", About: "Google Cloud project ID for this account.",
	Help: "Leave blank to fall back to the provider project or the project in the key file.", Default: "", Empty: true, Custom: true}

// Provider setting keys.
const (
	Project = "project_id"
	Region  = "region"
)

const DefaultRegion = "global"

const (
	CredentialsPathEnv = "VERTEX_CREDENTIALS_PATH"
	ProjectEnv         = "VERTEX_PROJECT_ID"
	RegionEnv          = "VERTEX_REGION"
)
