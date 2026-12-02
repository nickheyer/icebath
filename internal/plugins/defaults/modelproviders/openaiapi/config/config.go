package config

import "github.com/nickheyer/icebath/v2/internal/provider"

const (
	Name         = "openai-api"
	Title        = "OpenAI API"
	BaseURL      = "https://api.openai.com/v1"
	DefaultModel = ""
)

const (
	APIKeyEnv  = "OPENAI_API_KEY"
	BaseURLEnv = "OPENAI_BASE_URL"
	// Organization and project OpenAI's own API counts a request's usage for, as OpenAI's SDKs read them
	OrganizationEnv = "OPENAI_ORG_ID"
	ProjectEnv      = "OPENAI_PROJECT_ID"
)

// Settings of a provider, below its name: the organization and the project its requests are counted for, over the variables
const (
	Organization = "organization"
	Project      = "project"
)

// Host of OpenAI's own API, the one host the variables' organization and project go to
const Host = "api.openai.com"

// Headers OpenAI's own service takes from the variables and a provider's settings: OpenAI-Organization and OpenAI-Project, the variables'
// sent to OpenAI's own host alone, a provider's setting wherever the provider sends
var Headers = []provider.HeaderSource{
	{Header: "OpenAI-Organization", Variable: OrganizationEnv, Setting: Organization, Hosts: []string{Host}},
	{Header: "OpenAI-Project", Variable: ProjectEnv, Setting: Project, Hosts: []string{Host}},
}
