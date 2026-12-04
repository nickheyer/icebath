package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access Weixin has: group chats, and people known by the ids the iLink service gives them
var Shape = access.Shape{Env: "WEIXIN", Groups: true, ID: "an iLink user ID"}

func Register(cfg *config.Config) {
	settings := gatewayconfig.Common(Name, "Weixin", gatewayconfig.Has{Off: true, Tier: gatewayconfig.TierLow})
	settings = append(settings,
		config.Setting{Key: AccountID, Title: "Account ID", About: "ID of an account linked outside icebath.",
			Help:    "Leave the ID and token empty to link an account. icebath provides a page with a code to scan in WeChat.",
			Default: "", Empty: true, Env: []string{"WEIXIN_ACCOUNT_ID"}, Advanced: true},
		config.Setting{Key: Token, Title: "Token", About: "Token for an account linked outside icebath.", Default: "", Secret: true,
			Empty: true, Env: []string{"WEIXIN_TOKEN"}, Advanced: true},
		config.Setting{Key: SplitLines, Title: "Split lines", About: "Send each line of a reply as a separate message.",
			Help: "Short conversational replies are split into lines regardless of this setting.", Default: false, Advanced: true},
		config.Setting{Key: PartGap, Title: "Send delay", About: "Delay between parts of a long reply.",
			Default: 1500 * time.Millisecond, Min: config.Bound(0), Advanced: true,
			Env: []string{"WEIXIN_SEND_CHUNK_DELAY_SECONDS"}},
		config.Setting{Key: Retries, Title: "Retries", About: "Maximum retries for a failed message.", Default: 4,
			Counts: "tries", Least: config.Num(0), Env: []string{"WEIXIN_SEND_CHUNK_RETRIES"}, Advanced: true},
		config.Setting{Key: RetryGap, Title: "Retry delay", About: "Initial delay before retrying a failed message.",
			Help: "The delay increases after each retry.", Default: time.Second, Min: config.Bound(0),
			Env: []string{"WEIXIN_SEND_CHUNK_RETRY_DELAY_SECONDS"}, Advanced: true},
		config.Setting{Key: LimitCount, Title: "Rate-limit threshold",
			About:   "Rate-limit errors before pausing outgoing messages.",
			Default: 1, Counts: "refusals", Least: config.Num(1), Env: []string{"WEIXIN_RATE_LIMIT_CIRCUIT_THRESHOLD"}, Advanced: true},
		config.Setting{Key: LimitWindow, Title: "Rate-limit window", About: "Time window for counting rate-limit errors.",
			Default: 30 * time.Second, Min: config.Bound(time.Second), Advanced: true,
			Env: []string{"WEIXIN_RATE_LIMIT_CIRCUIT_WINDOW_SECONDS"}},
		config.Setting{Key: LimitPause, Title: "Rate-limit cooldown", About: "Pause outgoing messages for this long after reaching the threshold.",
			Default: 30 * time.Second, Empty: true, Min: config.Bound(time.Second), Advanced: true,
			Env: []string{"WEIXIN_RATE_LIMIT_CIRCUIT_OPEN_SECONDS"}},
		config.Setting{Key: BaseURL, Title: "Address", About: "iLink service URL.",
			Default: DefaultBaseURL, Starts: []string{"http://", "https://"}, Env: []string{"WEIXIN_BASE_URL"}, Advanced: true},
		config.Setting{Key: CDNURL, Title: "File address", About: "File storage base URL.", Default: DefaultCDNURL,
			Starts: []string{"http://", "https://"}, Env: []string{"WEIXIN_CDN_BASE_URL"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Weixin",
		About:    "Your linked WeChat account",
		Order:    160,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}
