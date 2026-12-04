package config

import "github.com/nickheyer/icebath/v2/internal/config"

const (
	Name         = "vertex"
	Title        = "Google Vertex AI"
	BaseURL      = "https://aiplatform.googleapis.com"
	DefaultModel = "google/gemini-3.6-flash"
)

// Fields of an account, below its name
const CredentialsPath = "credentials_path"

// Field of an account that names its service account key: the file its sign-in reads, which the account keeps by its whole path
var KeyFile = config.Setting{Key: CredentialsPath, Title: "Key", About: "Google service account JSON key file.",
	Default: "", Path: &config.Path{Kind: config.PathFile, Exists: true}}

// Field of an account that names the Google Cloud project its requests are made for, over the provider's
var AccountProject = config.Setting{Key: Project, Title: "Project", About: "Google Cloud project ID for this account.",
	Help: "Leave empty to use the provider project, then the key's project as a fallback.", Default: "", Empty: true, Custom: true}

// Settings of a provider, below its name. The project also of each account, which wins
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
