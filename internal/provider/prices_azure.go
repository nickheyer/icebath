package provider

import "strings"

// Page Microsoft publishes the prices of the models Foundry sells on. The figures below are read from the meters of the Azure Retail Prices
// API (prices.azure.com/api/retail/prices: service Foundry Models, products Azure OpenAI GPT5, Azure OpenAI GPT6, Azure OpenAI and Azure
// OpenAI PP FT GPT4s), whose text the page shows
const azurePublished = "https://azure.microsoft.com/en-us/pricing/details/azure-openai/"

// Input tokens past which a request bills at the long context prices: "For each model, Azure OpenAI uses the same input-token threshold
// between short-context and long-context pricing as OpenAI" (learn.microsoft.com/en-us/azure/foundry/foundry-models/concepts/
// models-sold-directly-by-azure), "Short context: ≤272K input tokens. Long context: >272K input tokens." (developers.openai.com/api/docs/
// pricing), and the pricing page's own rows "GPT-5.4 (<272k context length) Global". All fetched Dec 1, 2026
const azureLong = 272000

// Prices Microsoft lists for the OpenAI models of a Global standard deployment, by the model's id: the meters "<model> inp Gl", "cd inp
// Gl" (cached input), "Cd Wr" (a cache write of the default 30 minutes) and "opt Gl", short and long context where the model has both
// ("ShortCo", "LongCo"), read from the Azure Retail Prices API on Dec 1, 2026
var AzurePrices = map[string]Price{
	"gpt-4.1":            azure("2.00", "8.00", "0.50", ""),
	"gpt-4.1-mini":       azure("0.40", "1.60", "0.10", ""),
	"gpt-4.1-nano":       azure("0.10", "0.40", "0.025", ""),
	"gpt-5":              azure("1.25", "10.00", "0.125", ""),
	"gpt-5-chat":         azure("1.25", "10.00", "0.125", ""),
	"gpt-5-codex":        azure("1.25", "10.00", "0.125", ""),
	"gpt-5-mini":         azure("0.25", "2.00", "0.025", ""),
	"gpt-5-nano":         azure("0.05", "0.40", "0.005", ""),
	"gpt-5-pro":          azure("15.00", "120.00", "", ""),
	"gpt-5.1":            azure("1.25", "10.00", "0.125", ""),
	"gpt-5.1-chat":       azure("1.25", "10.00", "0.125", ""),
	"gpt-5.1-codex":      azure("1.25", "10.00", "0.125", ""),
	"gpt-5.1-codex-max":  azure("1.25", "10.00", "0.125", ""),
	"gpt-5.1-codex-mini": azure("0.25", "2.00", "0.025", ""),
	"gpt-5.2":            azure("1.75", "14.00", "0.175", ""),
	"gpt-5.2-chat":       azure("1.75", "14.00", "0.175", ""),
	"gpt-5.2-codex":      azure("1.75", "14.00", "0.175", ""),
	"gpt-5.2-pro":        azure("21.00", "168.00", "", ""),
	"gpt-5.3-chat":       azure("1.75", "14.00", "0.175", ""),
	"gpt-5.3-codex":      azure("1.75", "14.00", "0.175", ""),
	"gpt-5.4":            azureLonger(azure("2.50", "15.00", "0.25", ""), azure("5.00", "22.50", "0.50", "")),
	"gpt-5.4-mini":       azure("0.75", "4.50", "0.075", ""),
	"gpt-5.4-nano":       azure("0.20", "1.25", "0.02", ""),
	"gpt-5.4-pro":        azureLonger(azure("30.00", "180.00", "", ""), azure("60.00", "270.00", "", "")),
	"gpt-5.5":            azureLonger(azure("5.00", "30.00", "0.50", ""), azure("10.00", "45.00", "1.00", "")),
	"gpt-5.6-sol":        azureLonger(azure("4.00", "20.00", "0.40", "5.00"), azure("8.00", "30.00", "0.80", "10.00")),
	"gpt-5.6-terra":      azureLonger(azure("2.00", "12.00", "0.20", "2.50"), azure("4.00", "18.00", "0.40", "5.00")),
	"gpt-5.6-luna":       azureLonger(azure("0.20", "1.20", "0.02", "0.25"), azure("0.40", "1.80", "0.04", "0.50")),
	"gpt-6-sol":          azureLonger(azure("2.00", "10.00", "0.20", "2.50"), azure("4.00", "15.00", "0.40", "5.00")),
	"gpt-6-luna":         azureLonger(azure("0.10", "0.50", "0.01", "0.125"), azure("0.20", "0.75", "0.02", "0.25")),
	"gpt-6-astra":        azureLonger(azure("10.00", "50.00", "1.00", "12.50"), azure("20.00", "75.00", "2.00", "25.00")),
	"gpt-6.1-sol":        azureLonger(azure("2.00", "10.00", "0.10", "2.50"), azure("4.00", "15.00", "0.20", "5.00")),
	"gpt-6.1-terra":      azureLonger(azure("1.00", "5.00", "0.05", "1.25"), azure("2.00", "7.50", "0.10", "2.50")),
	"gpt-6.2-sol":        azureLonger(azure("2.00", "10.00", "0.10", "2.50"), azure("4.00", "15.00", "0.20", "5.00")),
	"gpt-6.2-astra":      azureLonger(azure("8.00", "40.00", "0.40", "10.00"), azure("16.00", "60.00", "0.80", "20.00")),
}

// AzureTierPrices lists Foundry prices for requests served on a non-standard tier, by the answer's service_tier value and then by model
// id. Priority processing uses the meters with "PP" or "pp" in their names for a Global standard deployment, read from the Azure Retail
// Prices API on Dec 1, 2026. It covers every model that Microsoft meters priority processing for, because a deployment set to priority
// serves every request at that tier, even a request that does not ask for a tier. Microsoft does not meter long context priority for
// GPT-5.5, so a GPT-5.5 request past the threshold has an unknown cost. GPT-5.4 and GPT-4.1 serve a request past 128K tokens at the
// standard tier, "charged at the standard tier rate" (learn.microsoft.com/en-us/azure/foundry/openai/concepts/priority-processing, fetched
// the same day), and the answer then reports the standard tier.
var AzureTierPrices = map[string]map[string]Price{
	"priority": {
		"gpt-4.1":       azure("3.50", "14.00", "0.875", ""),
		"gpt-4.1-mini":  azure("0.70", "2.80", "0.175", ""),
		"gpt-5":         azure("2.50", "20.00", "0.25", ""),
		"gpt-5-mini":    azure("0.45", "3.60", "0.045", ""),
		"gpt-5.1":       azure("2.50", "20.00", "0.25", ""),
		"gpt-5.2":       azure("3.50", "28.00", "0.35", ""),
		"gpt-5.3-codex": azure("3.50", "28.00", "0.35", ""),
		"gpt-5.4":       azure("5.00", "30.00", "0.50", ""),
		"gpt-5.4-mini":  azure("1.50", "9.00", "0.15", ""),
		"gpt-5.5":       azureLonger(azure("12.50", "75.00", "1.25", ""), Price{}),
		"gpt-5.6-sol":   azureLonger(azure("8.00", "40.00", "0.80", "10.00"), azure("16.00", "60.00", "1.60", "20.00")),
		"gpt-5.6-terra": azureLonger(azure("4.00", "24.00", "0.40", "5.00"), azure("8.00", "36.00", "0.80", "10.00")),
		"gpt-5.6-luna":  azureLonger(azure("0.40", "2.40", "0.04", "0.50"), azure("0.80", "3.60", "0.08", "1.00")),
		"gpt-6-sol":     azureLonger(azure("4.00", "20.00", "0.40", "5.00"), azure("8.00", "30.00", "0.80", "10.00")),
	},
}

// Price of a Foundry model of a Global standard deployment for a million tokens: input, output, cached input and cache write
func azure(input, output, cacheRead, cacheWrite string) Price {
	return Price{Input: input, Output: output, CacheRead: cacheRead, CacheWrite: cacheWrite, URL: azurePublished, Version: "azure-retail-2026-12-01"}
}

// The short context price with the long context one past the threshold
func azureLonger(short, long Price) Price {
	long.URL, long.Version = "", ""
	short.Threshold, short.Above = azureLong, &long
	return short
}

// Deployments of Foundry the prices are billed at, beside Global standard, whose are the ones listed
const (
	AzureGlobal = "global_standard"
	AzureZoneUS = "data_zone_us"
	AzureZoneEU = "data_zone_eu"
)

// Share of the Global standard prices a deployment of the type bills at: every meter of a Data Zone deployment in the United States is 1.1
// times its Global one. In the European Union so are those of GPT-4.1 and GPT-5, and those of GPT-6 are 1.2 times (the Azure Retail Prices
// API, the rows of eastus2 and westeurope, Dec 1, 2026). Empty for Global standard
func AzureShare(deployment, model string) string {
	switch deployment {
	case AzureZoneUS:
		return "1.1"
	case AzureZoneEU:
		if strings.HasPrefix(bareModel(model), "gpt-6") {
			return "1.2"
		}
		return "1.1"
	}
	return ""
}
