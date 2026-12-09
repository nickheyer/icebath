package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the web settings, the backend choices offered from the backends of the profile whose settings are read serving the capability,
// every backend for none
func Register(cfg *config.Config, backends func(values *config.Config, capability string) []config.Option) {
	cfg.Register(config.Sections{
		{
			Key:   Key,
			Title: "Web search",
			About: "Search and page retrieval services",
			Group: config.GroupAbilities,
			Order: 30,
			Settings: []config.Setting{
				{Key: Backend, Title: "Service", About: "Default service for web searches and page retrieval.", Default: Free, Slash: "web",
					OptionsOf: func(values *config.Config) []config.Option { return backends(values, "") }, Custom: true},
				{Key: FreeRescue, Title: "Fallback", About: "Try the free services when the chosen service fails.",
					Help: "Each failed call is tried once more on the free services. The next call goes to the chosen service again.", Default: true},
				{Key: SearchBackend, Title: "Search", About: "Override the service used for searches.", Default: "",
					Empty: true, Help: "Leave empty to use the default service.", Slash: "web",
					OptionsOf: func(values *config.Config) []config.Option { return backends(values, "search") }, Custom: true},
				{Key: ExtractBackend, Title: "Reading", About: "Override the service used for page retrieval.", Default: "",
					Empty: true, Help: "Leave empty to use the default service.", Slash: "web",
					OptionsOf: func(values *config.Config) []config.Option { return backends(values, "extract") }, Custom: true},
				{Key: ProviderTier, Title: "Plans", About: "Service plans to use.", Default: map[string]any{}, Slash: "web", Custom: true,
					Entry: &config.Entry{Noun: "service", Name: "Service name", Fields: []config.Setting{
						{Title: "Plan", About: "Plan to use for this service.", Default: Auto, Options: config.Options(
							config.Option{Value: Auto, Title: "Automatic", About: "Free without an API key, your plan with one"},
							config.Option{Value: Free, Title: "Free", About: "Use the free plan even with an API key"},
							config.Option{Value: Paid, Title: "Paid", About: "Require your API key"},
						)},
					}}},
				{Key: HostedParsing, Title: "Scanned PDFs", About: "Use a hosted document service to read scanned PDFs.",
					Help: "Requires an API key for the document service.", Default: true},
				{Key: PrivateURLs, Title: "Private addresses", About: "Allow web tools to access local and private network addresses.",
					Help: "Browser access has a separate setting.", Default: false},
				{Key: FakeIPRanges, Title: "Fake IP ranges", About: "Synthetic IP ranges assigned by a local DNS proxy.",
					Help: "Web tools check the site's real address instead.", Default: []string{}, Advanced: true},
			},
		},
	})
	cfg.Register(config.Sections{
		{
			Key:    Blocklist,
			Parent: Key,
			Title:  "Blocklist",
			About:  "Sites that web tools refuse to open",
			Order:  110,
			Settings: []config.Setting{
				{Key: BlocklistEnabled, Title: "Enabled", About: "Block sites listed here or in blocklist files.", Default: false},
				{Key: BlocklistDomains, Title: "Sites", About: "Domains blocked in web tools and the browser.",
					Help: "A domain also blocks its subdomains. Prefix with *. to block only subdomains.", Default: []string{},
					Entry: &config.Entry{Noun: "site"}},
				{Key: BlocklistSharedFiles, Title: "Files", About: "Additional blocklist files, with one domain per line.", Default: []string{},
					Entry: &config.Entry{Noun: "file"}, Path: &config.Path{Kind: config.PathFile, Exists: true}, Split: config.SplitLines},
			},
		},
	})
}
