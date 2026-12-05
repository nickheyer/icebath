package transport

import (
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/credentials/aws"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// MiniMax's Anthropic endpoints, global and China
var minimaxPrefixes = []string{"https://api.minimax.io/anthropic", "https://api.minimaxi.com/anthropic"}

var trailingV1 = regexp.MustCompile(`/v1/?$`)

// Base URL without surrounding space, a trailing slash or a trailing /v1
func normalized(base string) string {
	return trailingV1.ReplaceAllString(strings.TrimRight(strings.TrimSpace(base), "/"), "")
}

func lower(base string) string {
	return strings.ToLower(strings.TrimRight(strings.TrimSpace(base), "/"))
}

// Any endpoint off anthropic.com, which takes its own keys and is no subscription's
func thirdParty(base string) bool {
	n := lower(base)
	return n != "" && !strings.Contains(n, "anthropic.com")
}

func nativeHost(base string) bool {
	return strings.TrimSpace(base) == "" || provider.BaseHost(base) == "api.anthropic.com"
}

func kimiCoding(base string) bool {
	return strings.HasPrefix(lower(base), "https://api.kimi.com/coding")
}

func minimax(base string) bool {
	n := lower(base)
	return slices.ContainsFunc(minimaxPrefixes, func(p string) bool { return strings.HasPrefix(n, p) })
}

// Endpoints that take the key as a bearer token rather than x-api-key
func bearer(base string) bool {
	n := lower(base)
	return strings.Contains(n, "azure.com") || minimax(base) || provider.BaseHostMatches(n, "palantirfoundry.com") ||
		provider.BaseHostMatches(n, "api.commandcode.ai")
}

// Azure's Anthropic endpoints, which take an api-version query and gate the 1M window behind its beta
func azureAnthropic(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return false
	}
	host := "." + strings.TrimSuffix(strings.ToLower(u.Hostname()), ".") + "."
	return (strings.Contains(host, ".services.ai.azure.") || strings.Contains(host, ".openai.azure.")) && strings.Contains(strings.ToLower(u.Path), "/anthropic")
}

// A host of Bedrock's runtime under a domain of AWS: ordinary, FIPS or dual-stack in any partition, or a VPC endpoint of it
func bedrockRuntime(base string) bool {
	host := provider.BaseHost(base)
	labeled := slices.ContainsFunc(strings.Split(host, "."), func(label string) bool { return strings.HasPrefix(label, "bedrock-runtime") })
	return labeled && aws.Domain(host)
}

func vertexEndpoint(base string) bool {
	host := provider.BaseHost(base)
	return host == "aiplatform.googleapis.com" || strings.HasSuffix(host, "-aiplatform.googleapis.com")
}

// Setup tokens and OAuth tokens of a Claude subscription, never the Console's API key families
func oauthToken(key string) bool {
	if key == "" {
		return false
	}
	for _, p := range []string{"sk-ant-api", "sk-ant-usr", "sk-ant-svc", "sk-ant-admin"} {
		if strings.HasPrefix(key, p) {
			return false
		}
	}
	return strings.HasPrefix(key, "sk-ant-") || strings.HasPrefix(key, "eyJ") || strings.HasPrefix(key, "cc-")
}
