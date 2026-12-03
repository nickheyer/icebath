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

// Plans web.provider_tier pins a backend to. Free and Auto are web.backend's own choices too, which no backend takes as its name
const (
	Free = "free"
	Paid = "paid"
	Auto = "auto"
)
