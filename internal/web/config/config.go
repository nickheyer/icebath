package config

const (
	Key            = "web"
	Backend        = Key + ".backend"
	SearchBackend  = Key + ".search_backend"
	ExtractBackend = Key + ".extract_backend"
	FreeRescue     = Key + ".keyless_rescue"
	ProviderTier   = Key + ".provider_tier"
	PrivateURLs    = Key + ".allow_private_urls"
	FakeIPRanges   = Key + ".fake_ip_ranges"
	HostedParsing  = Key + ".hosted_ocr"

	Blocklist            = Key + ".blocklist"
	BlocklistEnabled     = Blocklist + ".enabled"
	BlocklistDomains     = Blocklist + ".domains"
	BlocklistSharedFiles = Blocklist + ".shared_files"
)

// Tier values for web.provider_tier. Free and Auto are also reserved web.backend choices.
const (
	Free = "free"
	Paid = "paid"
	Auto = "auto"
)
