package config

const (
	Name    = "zai"
	Title   = "Z.AI"
	BaseURL = "https://api.z.ai/api/paas/v4"
)

const (
	APIKeyEnv       = "GLM_API_KEY"
	ZAIAPIKeyEnv    = "ZAI_API_KEY"
	ZDotAIAPIKeyEnv = "Z_AI_API_KEY"
	BaseURLEnv      = "GLM_BASE_URL"
	ModelsURL       = "https://api.z.ai/api/paas/v4/models"
)

// Endpoint describes a Z.AI regional or plan API endpoint.
type Endpoint struct {
	ID, Base, Label string
}

// Endpoints lists Z.AI endpoints in probe priority order.
var Endpoints = []Endpoint{
	{"global", BaseURL, "Global"},
	{"cn", "https://open.bigmodel.cn/api/paas/v4", "China"},
	{"coding-global", "https://api.z.ai/api/coding/paas/v4", "Global (Coding Plan)"},
	{"coding-cn", "https://open.bigmodel.cn/api/coding/paas/v4", "China (Coding Plan)"},
}
