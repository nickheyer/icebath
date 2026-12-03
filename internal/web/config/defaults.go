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
				{Key: Backend, Title: "Service", About: "Which service searches the web and reads pages for the agent.", Default: Free, Slash: "web",
					OptionsOf: func(values *config.Config) []config.Option { return backends(values, "") }, Custom: true},
				{Key: FreeRescue, Title: "Fallback", About: "Try the free services when the chosen service fails.", Default: false},
				{Key: SearchBackend, Title: "Search", About: "Which service answers searches, when it differs from the main one.", Default: "",
					Empty: true, Help: "Empty uses the main service.", Slash: "web",
					OptionsOf: func(values *config.Config) []config.Option { return backends(values, "search") }, Custom: true},
				{Key: ExtractBackend, Title: "Reading", About: "Which service reads pages, when it differs from the main one.", Default: "",
					Empty: true, Help: "Empty uses the main service.", Slash: "web",
					OptionsOf: func(values *config.Config) []config.Option { return backends(values, "extract") }, Custom: true},
				{Key: ProviderTier, Title: "Plans", About: "The plan that each service is used on.", Default: map[string]any{}, Slash: "web", Custom: true,
					Entry: &config.Entry{Noun: "service", Name: "Service name", Fields: []config.Setting{
						{Title: "Plan", About: "Which plan of the service is used.", Default: Auto, Options: config.Options(
							config.Option{Value: Auto, Title: "Automatic", About: "The free plan without a key, your own plan with one"},
							config.Option{Value: Free, Title: "Free", About: "The free plan, even when you have a key"},
							config.Option{Value: Paid, Title: "Paid", About: "Only with your API key"},
						)},
					}}},
				{Key: HostedParsing, Title: "Scans", About: "Read scanned PDF pages through a web service that reads documents.",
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
					Help: "A site blocks its subdomains as well. A site written after *. blocks only its subdomains.", Default: []string{},
					Entry: &config.Entry{Noun: "site"}},
				{Key: BlocklistSharedFiles, Title: "Files", About: "Files of more sites to block, one site per line.", Default: []string{},
					Entry: &config.Entry{Noun: "file"}, Path: &config.Path{Kind: config.PathFile, Exists: true}, Split: config.SplitLines},
			},
		},
	})
}
