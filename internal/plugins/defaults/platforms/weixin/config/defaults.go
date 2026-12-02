package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Weixin has: group chats, and people known by the ids the iLink service gives them
var Shape = access.Shape{Env: "WEIXIN", Groups: true, ID: "the id the iLink service gives a person"}

func Register(cfg *config.Config) {
	settings := gatewayconfig.Common(Name, "Weixin", gatewayconfig.Has{Off: true, Tier: gatewayconfig.TierLow})
	settings = append(settings,
		config.Setting{Key: AccountID, Title: "Account id", About: "The id of an account that was linked elsewhere.",
			Help:    "Leave it and the token out to link an account here: icebath then shows an address whose code you scan with WeChat.",
			Default: "", Zero: "Linked here", Env: []string{"WEIXIN_ACCOUNT_ID"}, Advanced: true},
		config.Setting{Key: Token, Title: "Token", About: "The token of an account that was linked elsewhere.", Default: "", Secret: true,
			Zero: "Linked here", Env: []string{"WEIXIN_TOKEN"}, Advanced: true},
		config.Setting{Key: SplitLines, Title: "Line by line", About: "Send each line of a reply as a separate message.",
			Help: "A short reply of a few chatty lines goes line by line either way.", Default: false, Advanced: true},
		config.Setting{Key: PartGap, Title: "Message gap", About: "How long to wait between the messages that a long reply is sent in.",
			Default: 1500 * time.Millisecond, Zero: "No wait", Min: config.Bound(0), Advanced: true,
			Env: []string{"WEIXIN_SEND_CHUNK_DELAY_SECONDS"}},
		config.Setting{Key: Retries, Title: "Retries", About: "How many more times a message that failed to go out is tried.", Default: 4,
			Counts: "tries", Zero: "None", Least: config.Num(0), Env: []string{"WEIXIN_SEND_CHUNK_RETRIES"}, Advanced: true},
		config.Setting{Key: RetryGap, Title: "Retry wait", About: "How long to wait before a message that failed is tried again.",
			Help: "Each try after the first waits longer.", Default: time.Second, Zero: "No wait", Min: config.Bound(0),
			Env: []string{"WEIXIN_SEND_CHUNK_RETRY_DELAY_SECONDS"}, Advanced: true},
		config.Setting{Key: LimitCount, Title: "Refusals to pause",
			About:   "How many times WeChat may say too much is sent before sending pauses.",
			Default: 1, Counts: "refusals", Least: config.Num(1), Env: []string{"WEIXIN_RATE_LIMIT_CIRCUIT_THRESHOLD"}, Advanced: true},
		config.Setting{Key: LimitWindow, Title: "Refusal window", About: "How far back the refusals for sending too much are counted.",
			Default: 30 * time.Second, Zero: "Only the last", Min: config.Bound(0), Advanced: true,
			Env: []string{"WEIXIN_RATE_LIMIT_CIRCUIT_WINDOW_SECONDS"}},
		config.Setting{Key: LimitPause, Title: "Sending pause", About: "How long all sending pauses once WeChat refused too much of it.",
			Default: 30 * time.Second, Zero: "No pause", Min: config.Bound(0), Advanced: true,
			Env: []string{"WEIXIN_RATE_LIMIT_CIRCUIT_OPEN_SECONDS"}},
		config.Setting{Key: BaseURL, Title: "Address", About: "The address of the iLink service that the account talks to.",
			Default: DefaultBaseURL, Starts: []string{"http://", "https://"}, Env: []string{"WEIXIN_BASE_URL"}, Advanced: true},
		config.Setting{Key: CDNURL, Title: "File address", About: "The address that files are kept at.", Default: DefaultCDNURL,
			Starts: []string{"http://", "https://"}, Env: []string{"WEIXIN_CDN_BASE_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Weixin",
		About:    "A WeChat account linked by a scanned code",
		Order:    160,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
