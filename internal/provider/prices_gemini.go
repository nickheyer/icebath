package provider

import "time"

// Pages the Gemini prices are published on, the last the one Google's older addresses lead to now
const (
	geminiPublished  = "https://ai.google.dev/gemini-api/docs/pricing"
	geminiPublished2 = "https://ai.google.dev/pricing"
	geminiPriced     = "https://aistudio.google.com/docs/pricing"
)

// Last moment of the prices Gemini 3.8 Flash and 3.6 Flash have "through December 31, 2026", before those "starting January 1, 2027"
var geminiRise = time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)

// Prices of a Gemini Flash model that change on January 1, 2027, as the pricing page has them for both periods
func geminiRising(input, output, cacheRead, inputThen, outputThen, cacheReadThen, version string) Price {
	return Price{Input: input, Output: output, CacheRead: cacheRead, URL: geminiPriced, Version: version, Until: geminiRise,
		Then: &Price{Input: inputThen, Output: outputThen, CacheRead: cacheReadThen, URL: geminiPriced, Version: version}}
}

// Prices Google publishes for its Gemini models, on AI Studio and Vertex alike. Standard tier, text, image and video input. The rows of
// geminiPriced fetched Dec 1, 2026
var GeminiPrices = map[string]Price{
	"gemini-4-carbon":               {Input: "4.00", Output: "20.00", CacheRead: "0.20", URL: geminiPriced, Version: "google-pricing-2026-12-01"},
	"gemini-4-argon":                {Input: "4.00", Output: "20.00", CacheRead: "0.20", URL: geminiPriced, Version: "google-pricing-2026-12-01"},
	"gemini-4-neon":                 {Input: "3.00", Output: "15.00", CacheRead: "0.15", URL: geminiPriced, Version: "google-pricing-2026-12-01"},
	"gemini-4-hydrogen":             {Input: "1.50", Output: "7.50", CacheRead: "0.075", URL: geminiPriced, Version: "google-pricing-2026-12-01"},
	"gemini-3.8-flash":              geminiRising("0.75", "3.75", "0.075", "1.50", "7.50", "0.15", "google-pricing-2026-12-01"),
	"gemini-3.7-flash":              {Input: "0.75", Output: "3.75", CacheRead: "0.075", URL: geminiPublished, Version: "google-pricing-2026-09-02"},
	"gemini-3.6-flash":              geminiRising("0.75", "3.75", "0.075", "1.50", "7.50", "0.15", "google-pricing-2026-12-01"),
	"gemini-3.5-flash-lite":         {Input: "0.30", Output: "2.50", CacheRead: "0.03", URL: geminiPriced, Version: "google-pricing-2026-12-01"},
	"gemini-3.5-flash":              {Input: "1.50", Output: "9.00", CacheRead: "0.15", URL: geminiPublished2, Version: "google-pricing-2026-07-07"},
	"gemini-3.1-flash-lite":         {Input: "0.25", Output: "1.50", CacheRead: "0.025", URL: geminiPriced, Version: "google-pricing-2026-12-01"},
	"gemini-3-pro-preview":          {Input: "2.00", Output: "12.00", CacheRead: "0.20", URL: geminiPublished2, Version: "google-pricing-2026-07-07"},
	"gemini-3-flash-preview":        {Input: "0.50", Output: "3.00", CacheRead: "0.05", URL: geminiPriced, Version: "google-pricing-2026-12-01"},
	"gemini-2.5-flash":              {Input: "0.15", Output: "0.60", CacheRead: "0.015", URL: geminiPublished2, Version: "google-pricing-2026-07-07"},
	"gemini-2.5-flash-lite":         {Input: "0.10", Output: "0.40", CacheRead: "0.01", URL: geminiPriced, Version: "google-pricing-2026-12-01"},
	"gemini-2.0-flash":              {Input: "0.10", Output: "0.40", CacheRead: "0.01", URL: geminiPublished2, Version: "google-pricing-2026-07-07"},
	"gemini-3.1-pro":                {Input: "2.00", Output: "12.00", CacheRead: "0.20", Threshold: 200000, Above: &Price{Input: "4.00", Output: "18.00", CacheRead: "0.40"}, URL: geminiPublished2, Version: "google-pricing-2026-07-07"},
	"gemini-2.5-pro":                {Input: "1.25", Output: "10.00", CacheRead: "0.125", Threshold: 200000, Above: &Price{Input: "2.50", Output: "15.00"}, URL: geminiPublished2, Version: "google-pricing-2026-07-07"},
	"gemini-3.1-pro-preview":        {Input: "2.00", Output: "12.00", CacheRead: "0.20", Threshold: 200000, Above: &Price{Input: "4.00", Output: "18.00", CacheRead: "0.40"}, URL: geminiPriced, Version: "google-pricing-2026-12-01"},
	"gemini-3.1-flash-lite-preview": {Input: "0.25", Output: "1.50", CacheRead: "0.025", URL: geminiPublished2, Version: "google-pricing-2026-07-07"},
}

// Prices of the Gemini API's flex and priority tiers, by the tier as the answer names it and then by model id: the Flex and Priority tabs
// of geminiPriced, fetched Dec 1, 2026, text, image and video input. Where the page gives a Flex model's context caching as "Same as
// Standard", the standard price. Gemini 3 Pro Image and Gemini 2.5 Flash Image take the tiers but bill by image, so a request of theirs
// at a tier costs what the page does not give per token, not known here
var GeminiTierPrices = map[string]map[string]Price{
	"flex": {
		"gemini-4-carbon":        {Input: "2.00", Output: "10.00", CacheRead: "0.10", URL: geminiPriced, Version: "google-flex-2026-12-01"},
		"gemini-4-argon":         {Input: "2.00", Output: "10.00", CacheRead: "0.10", URL: geminiPriced, Version: "google-flex-2026-12-01"},
		"gemini-4-neon":          {Input: "1.50", Output: "7.50", CacheRead: "0.075", URL: geminiPriced, Version: "google-flex-2026-12-01"},
		"gemini-4-hydrogen":      {Input: "0.75", Output: "3.75", CacheRead: "0.0375", URL: geminiPriced, Version: "google-flex-2026-12-01"},
		"gemini-3.8-flash":       geminiRising("0.375", "1.875", "0.0375", "0.75", "3.75", "0.075", "google-flex-2026-12-01"),
		"gemini-3.6-flash":       geminiRising("0.375", "1.875", "0.0375", "0.75", "3.75", "0.075", "google-flex-2026-12-01"),
		"gemini-3.5-flash-lite":  {Input: "0.15", Output: "1.25", CacheRead: "0.02", URL: geminiPriced, Version: "google-flex-2026-12-01"},
		"gemini-3.1-flash-lite":  {Input: "0.125", Output: "0.75", CacheRead: "0.0125", URL: geminiPriced, Version: "google-flex-2026-12-01"},
		"gemini-3.1-pro-preview": {Input: "1.00", Output: "6.00", CacheRead: "0.20", Threshold: 200000, Above: &Price{Input: "2.00", Output: "9.00", CacheRead: "0.40"}, URL: geminiPriced, Version: "google-flex-2026-12-01"},
		"gemini-3-flash-preview": {Input: "0.25", Output: "1.50", CacheRead: "0.05", URL: geminiPriced, Version: "google-flex-2026-12-01"},
		"gemini-2.5-flash-lite":  {Input: "0.05", Output: "0.20", CacheRead: "0.01", URL: geminiPriced, Version: "google-flex-2026-12-01"},
	},
	"priority": {
		"gemini-4-carbon":        {Input: "7.20", Output: "36.00", CacheRead: "0.36", URL: geminiPriced, Version: "google-priority-2026-12-01"},
		"gemini-4-argon":         {Input: "7.20", Output: "36.00", CacheRead: "0.36", URL: geminiPriced, Version: "google-priority-2026-12-01"},
		"gemini-4-neon":          {Input: "5.40", Output: "27.00", CacheRead: "0.27", URL: geminiPriced, Version: "google-priority-2026-12-01"},
		"gemini-4-hydrogen":      {Input: "2.70", Output: "13.50", CacheRead: "0.135", URL: geminiPriced, Version: "google-priority-2026-12-01"},
		"gemini-3.8-flash":       geminiRising("1.35", "6.75", "0.135", "2.70", "13.50", "0.27", "google-priority-2026-12-01"),
		"gemini-3.6-flash":       geminiRising("1.35", "6.75", "0.135", "2.70", "13.50", "0.27", "google-priority-2026-12-01"),
		"gemini-3.5-flash-lite":  {Input: "0.54", Output: "4.50", CacheRead: "0.05", URL: geminiPriced, Version: "google-priority-2026-12-01"},
		"gemini-3.1-flash-lite":  {Input: "0.45", Output: "2.70", CacheRead: "0.045", URL: geminiPriced, Version: "google-priority-2026-12-01"},
		"gemini-3.1-pro-preview": {Input: "3.60", Output: "21.60", CacheRead: "0.36", Threshold: 200000, Above: &Price{Input: "7.20", Output: "32.40", CacheRead: "0.72"}, URL: geminiPriced, Version: "google-priority-2026-12-01"},
		"gemini-3-flash-preview": {Input: "0.90", Output: "5.40", CacheRead: "0.09", URL: geminiPriced, Version: "google-priority-2026-12-01"},
		"gemini-2.5-flash-lite":  {Input: "0.18", Output: "0.72", CacheRead: "0.018", URL: geminiPriced, Version: "google-priority-2026-12-01"},
	},
}
