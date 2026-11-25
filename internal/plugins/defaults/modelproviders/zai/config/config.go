package config

const (
	Name         = "zai"
	Title        = "Z.AI (GLM)"
	BaseURL      = "https://api.z.ai/api/paas/v4"
	DefaultModel = "glm-4.5-flash"
)

const (
	APIKeyEnv       = "GLM_API_KEY"
	ZAIAPIKeyEnv    = "ZAI_API_KEY"
	ZDotAIAPIKeyEnv = "Z_AI_API_KEY"
	BaseURLEnv      = "GLM_BASE_URL"
	ModelsURL       = "https://api.z.ai/api/paas/v4/models"
)

// One of Z.AI's billing endpoints, with the models a probe of a key tries on it in order
type Endpoint struct {
	ID, Base, Label string
	Models          []string
}

var codingModels = []string{"glm-5.3", "glm-5.3-flash", "glm-5.2", "glm-5.1", "glm-5v-turbo", "glm-4.7"}

// Z.AI's endpoints in the order a key that works on several is given the first
var Endpoints = []Endpoint{
	{"global", BaseURL, "Global", []string{"glm-5"}},
	{"cn", "https://open.bigmodel.cn/api/paas/v4", "China", []string{"glm-5"}},
	{"coding-global", "https://api.z.ai/api/coding/paas/v4", "Global (Coding Plan)", codingModels},
	{"coding-cn", "https://open.bigmodel.cn/api/coding/paas/v4", "China (Coding Plan)", codingModels},
}
