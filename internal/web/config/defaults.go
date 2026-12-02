package config

import "github.com/nickheyer/icebath/v2/internal/config"

// Registers the web settings, the backend choices offered from the backends of the profile whose settings are read serving the capability,
// every backend for none
func Register(cfg *config.Config, backends func(values *config.Config, capability string) []config.Option) {
	cfg.Register(config.Sections{
		{
			Key:   Key,
			Title: "Web search",
			About: "Which service searches the web and reads pages",
			Group: config.GroupAbilities,
			Order: 30,
			Settings: []config.Setting{
				{Key: Backend, Title: "Service", About: "Which service searches the web and reads pages for the agent.", Default: "", Slash: "web",
					OptionsOf: func(values *config.Config) []config.Option { return backends(values, "") }, Custom: true},
				{Key: FreeFallback, Title: "Free", About: "Use free services when you have no API key for web search.", Default: true},
				{Key: FreeRescue, Title: "Fallback", About: "Try a free service when the chosen service fails.",
					Help: "Needs Free to be on.", Default: true},
				{Key: SearchBackend, Title: "Search", About: "Which service answers searches, when it differs from the main one.", Default: "",
					Slash: "web", OptionsOf: func(values *config.Config) []config.Option { return backends(values, "search") }, Custom: true},
				{Key: ExtractBackend, Title: "Reading", About: "Which service reads pages, when it differs from the main one.", Default: "",
					Slash: "web", OptionsOf: func(values *config.Config) []config.Option { return backends(values, "extract") }, Custom: true},
				{Key: ProviderTier, Title: "Plans", About: "The plan that each service is used on.", Default: map[string]any{}, Slash: "web", Custom: true,
					Entry: &config.Entry{Noun: "service", Name: "Service name", Fields: []config.Setting{
						{Title: "Plan", About: "Which plan of the service is used.", Default: Auto, Options: config.Options(
							config.Option{Value: Auto, Title: "Automatic", About: "The free plan without a key, your own plan with one"},
							config.Option{Value: Free, Title: "Free", About: "The free plan, even when you have a key"},
							config.Option{Value: Paid, Title: "Paid", About: "Only with your API key"},
						)},
					}}},
				{Key: HostedParsing, Title: "Scans", About: "Read scanned PDF pages through a web service, such as Firecrawl.",
					Help: "Scanned pages are read only by a service whose API key is set.", Default: true},
				{Key: PrivateURLs, Title: "Private", About: "Let web searches and page reads reach local and private network addresses.",
					Help: "The browser has a switch of its own for the pages it opens.", Default: false},
				{Key: FakeIPRanges, Title: "Fake IP ranges", About: "Address ranges that a local DNS proxy hands out for real sites.",
					Help: "Web tools check the real address instead of these.", Default: []string{}, Advanced: true},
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
				{Key: BlocklistEnabled, Title: "On", About: "Refuse to open the sites of the list and of the list files.", Default: false},
				{Key: BlocklistDomains, Title: "Sites", About: "Sites that web tools and the browser refuse to open.",
					Help: "A site blocks its subdomains as well, such as example.com. Write *.example.com to block only the subdomains.", Default: []string{},
					Entry: &config.Entry{Noun: "site"}},
				{Key: BlocklistSharedFiles, Title: "Files", About: "Files of more sites to block, one site per line.", Default: []string{},
					Entry: &config.Entry{Noun: "file"}, Path: &config.Path{Kind: config.PathFile, Exists: true}},
			},
		},
	})
}
