package config

import (
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

const (
	Name  = "alibaba"
	Title = "Alibaba Cloud"
)

const (
	IntlBaseURL         = "https://dashscope-intl.aliyuncs.com/compatible-mode/v1"
	CNBaseURL           = "https://dashscope.aliyuncs.com/compatible-mode/v1"
	CodingPlanBaseURL   = "https://coding-intl.dashscope.aliyuncs.com/v1"
	CodingPlanCNBaseURL = "https://coding.dashscope.aliyuncs.com/v1"
	TokenPlanBaseURL    = "https://token-plan.ap-southeast-1.maas.aliyuncs.com/compatible-mode/v1"
	TokenPlanCNBaseURL  = "https://token-plan.cn-beijing.maas.aliyuncs.com/compatible-mode/v1"
	OAuthBaseURL        = "https://portal.qwen.ai/v1"
)

const (
	DashScopeAPIKeyEnv     = "DASHSCOPE_API_KEY"
	DashScopeBaseURLEnv    = "DASHSCOPE_BASE_URL"
	DashScopeCNBaseURLEnv  = "DASHSCOPE_CN_BASE_URL"
	CodingPlanAPIKeyEnv    = "ALIBABA_CODING_PLAN_API_KEY"
	CodingPlanBaseURLEnv   = "ALIBABA_CODING_PLAN_BASE_URL"
	CodingPlanCNAPIKeyEnv  = "ALIBABA_CODING_PLAN_CN_API_KEY"
	CodingPlanCNBaseURLEnv = "ALIBABA_CODING_PLAN_CN_BASE_URL"
	TokenPlanAPIKeyEnv     = "ALIBABA_TOKEN_PLAN_API_KEY"
	TokenPlanBaseURLEnv    = "ALIBABA_TOKEN_PLAN_BASE_URL"
	TokenPlanCNAPIKeyEnv   = "ALIBABA_TOKEN_PLAN_CN_API_KEY"
	TokenPlanCNBaseURLEnv  = "ALIBABA_TOKEN_PLAN_CN_BASE_URL"
	QwenAPIKeyEnv          = "QWEN_API_KEY"
	QwenBaseURLEnv         = "QWEN_BASE_URL"
)

const IntlModelsURL = IntlBaseURL + "/models"

// Account field keys stored under each Alibaba Cloud account.
const (
	AccountType  = "account_type"
	Region       = "region"
	AccessToken  = "access_token"
	RefreshToken = "refresh_token"
	ResourceURL  = "resource_url"
	// Expiry stores token expiration in Unix milliseconds.
	Expiry = "expiry"
)

// Account type values and auth add --type identifiers.
const (
	TypeAPIKey     = "api-key"
	TypeCodingPlan = "coding-plan"
	TypeTokenPlan  = "token-plan"
	TypeQwenOAuth  = "qwen-oauth"
	TypeQwenCLI    = "qwen-cli"
)

// Region values for DashScope, Coding Plan, and Token Plan accounts.
const (
	RegionIntl = "intl"
	RegionCN   = "cn"
)

// NormalizeRegion normalizes user input to RegionIntl or RegionCN.
func NormalizeRegion(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case RegionCN, "china":
		return RegionCN
	default:
		return RegionIntl
	}
}

// Endpoint returns the API base URL for accountType and region, honoring matching base URL environment variables.
func Endpoint(accountType, region string, lookup func(string) (string, bool)) string {
	env := func(name, fallback string) string {
		if lookup != nil && name != "" {
			if value, ok := lookup(name); ok && strings.TrimSpace(value) != "" {
				return strings.TrimRight(strings.TrimSpace(value), "/")
			}
		}
		return fallback
	}
	cn := NormalizeRegion(region) == RegionCN
	switch strings.ToLower(strings.TrimSpace(accountType)) {
	case TypeCodingPlan:
		if cn {
			return env(CodingPlanCNBaseURLEnv, CodingPlanCNBaseURL)
		}
		return env(CodingPlanBaseURLEnv, CodingPlanBaseURL)
	case TypeTokenPlan:
		if cn {
			return env(TokenPlanCNBaseURLEnv, TokenPlanCNBaseURL)
		}
		return env(TokenPlanBaseURLEnv, TokenPlanBaseURL)
	case TypeQwenOAuth:
		return env(QwenBaseURLEnv, OAuthBaseURL)
	default:
		if cn {
			return env(DashScopeCNBaseURLEnv, CNBaseURL)
		}
		return env(DashScopeBaseURLEnv, IntlBaseURL)
	}
}

// ModelsDevID returns the models.dev catalog identifier matching base.
func ModelsDevID(base string) string {
	switch httpx.BaseHost(base) {
	case httpx.BaseHost(CNBaseURL):
		return "alibaba-cn"
	case httpx.BaseHost(CodingPlanBaseURL):
		return "alibaba-coding-plan"
	case httpx.BaseHost(CodingPlanCNBaseURL):
		return "alibaba-coding-plan-cn"
	case httpx.BaseHost(TokenPlanBaseURL):
		return "alibaba-token-plan"
	case httpx.BaseHost(TokenPlanCNBaseURL):
		return "alibaba-token-plan-cn"
	default:
		return Name
	}
}
