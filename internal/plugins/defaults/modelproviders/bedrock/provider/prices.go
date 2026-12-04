package provider

import "github.com/nickheyer/icebath/v2/internal/provider"

// Pages the prices are published on
const (
	published = "https://aws.amazon.com/bedrock/pricing/"
)

// Prices of the tiers a request asks Bedrock for, as shares of the model's standard price: "Priority tier pricing is at 75% premium to
// Standard tier pricing" and "Flex tier pricing is at 50% discount to Standard tier pricing" (https://aws.amazon.com/bedrock/pricing/,
// fetched Dec 1, 2026). Default is the standard tier by its name in the answer
var tierShares = map[string]string{"priority": "1.75", "flex": "0.5"}

// Prices Amazon publishes for the models Bedrock serves
var prices = map[string]provider.Price{
	"anthropic.claude-opus-4-8":   {Input: "5.00", Output: "25.00", CacheRead: "0.50", CacheWrite: "6.25", URL: published, Version: "anthropic-list-2026-07"},
	"anthropic.claude-opus-4-7":   {Input: "5.00", Output: "25.00", CacheRead: "0.50", CacheWrite: "6.25", URL: published, Version: "anthropic-list-2026-07"},
	"anthropic.claude-opus-4-6":   {Input: "5.00", Output: "25.00", CacheRead: "0.50", CacheWrite: "6.25", URL: published, Version: "anthropic-list-2026-07"},
	"anthropic.claude-opus-5":     {Input: "5.00", Output: "25.00", CacheRead: "0.50", CacheWrite: "6.25", URL: published, Version: "anthropic-list-2026-09"},
	"anthropic.claude-opus-5-5":   {Input: "4.00", Output: "20.00", CacheRead: "0.20", CacheWrite: "5.00", URL: published, Version: "anthropic-list-2026-09"},
	"anthropic.claude-sonnet-5":   {Input: "3.00", Output: "15.00", CacheRead: "0.30", CacheWrite: "3.75", URL: published, Version: "bedrock-pricing-2026-06"},
	"anthropic.claude-sonnet-4-6": {Input: "3.00", Output: "15.00", CacheRead: "0.30", CacheWrite: "3.75", URL: published, Version: "bedrock-pricing-2026-04"},
	"anthropic.claude-sonnet-4-5": {Input: "3.00", Output: "15.00", CacheRead: "0.30", CacheWrite: "3.75", URL: published, Version: "bedrock-pricing-2026-04"},
	"anthropic.claude-haiku-4-5":  {Input: "0.80", Output: "4.00", CacheRead: "0.08", CacheWrite: "1.00", URL: published, Version: "bedrock-pricing-2026-04"},
	"amazon.nova-pro":             {Input: "0.80", Output: "3.20", URL: published, Version: "bedrock-pricing-2026-04"},
	"amazon.nova-lite":            {Input: "0.06", Output: "0.24", URL: published, Version: "bedrock-pricing-2026-04"},
	"amazon.nova-micro":           {Input: "0.035", Output: "0.14", URL: published, Version: "bedrock-pricing-2026-04"},
}
