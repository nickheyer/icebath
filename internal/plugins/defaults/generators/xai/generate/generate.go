package generate

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/internal/generation/shaping"
	xaiconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/xai/config"
	xaiprovider "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Services implements xAI image and video generation.
type Services struct {
	providers *provider.Registry
	creds     *credentials.Registry
}

// Register registers the xAI generation service and returns it for settings and tools.
func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry) *Services {
	s := &Services{providers: providers, creds: creds}
	registry.Register(s)
	return s
}

// pickerLimit bounds model list fetches for pickers, settings, and tool schemas.
const pickerLimit = 10 * time.Second

// waiting returns a timeout context bounded by pickerLimit.
func waiting() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), pickerLimit)
}

func (s *Services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  xaiconfig.Name,
		Title: "xAI",
		Ready: s.Ready,
		Setup: generation.Setup{Badge: "paid", Providers: []string{xaiprovider.Name}, Link: "https://console.x.ai/"},
		Images: &generation.Images{
			About:   "Image generation and editing using an xAI API key or Grok sign-in",
			Section: xaiconfig.ImageKey,
			Model:   xaiconfig.ImageModel,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				rows, _ := generation.Listed(ctx, cfg, s.imageList(cfg, s.viewed(cfg)), false)
				return shaping.Offered(cfg, xaiconfig.Name, rows, generation.Image)
			},
			Default: func(ctx context.Context, cfg *config.Config) string {
				return generation.Default(ctx, cfg, s.imageList(cfg, s.viewed(cfg)), shaping.Fits(cfg, xaiconfig.Name, generation.Image))
			},
			Takes: func(cfg *config.Config) generation.ImageTakes {
				ctx, cancel := waiting()
				defer cancel()
				row := s.imageRow(ctx, cfg, s.viewed(cfg), "")
				return generation.ImageTakes{Edits: true, References: shaping.References(row), Notes: notes(storageOf(cfg, xaiconfig.ImageKey).notice("image_gen"))}
			},
			Generate: s.draw,
		},
		Videos: &generation.Videos{
			About:   "Video generation, editing, and extension using an xAI key or sign-in",
			Section: xaiconfig.VideoKey,
			Model:   xaiconfig.VideoModel,
			Models: func(ctx context.Context, cfg *config.Config) []generation.Model {
				rows, _ := generation.Listed(ctx, cfg, s.videoList(cfg, s.viewed(cfg)), false)
				return shaping.Offered(cfg, xaiconfig.Name, rows, generation.Video)
			},
			Default: func(ctx context.Context, cfg *config.Config) string {
				fits := shaping.Fits(cfg, xaiconfig.Name, generation.Video)
				return generation.Default(ctx, cfg, s.videoList(cfg, s.viewed(cfg)), func(row generation.Model) bool { return fits(row) && inputs("text")(row) })
			},
			Takes:    s.videoTakes,
			Generate: s.Generate,
		},
	}}
}

// viewed reads stored xAI credentials for pickers without refreshing tokens.
func (s *Services) viewed(cfg *config.Config) web.Bearer {
	bearer, _ := web.ViewBorrowed(s.providers, s.creds, cfg, xaiprovider.Name, false)
	return bearer
}

// bearer resolves xAI credentials for API calls, preferring Grok OAuth if configured.
func (s *Services) bearer(ctx context.Context, cfg *config.Config) (web.Bearer, bool) {
	return web.Borrow(ctx, s.providers, s.creds, cfg, xaiprovider.Name, false)
}

// Ready reports whether stored xAI credentials exist without triggering token refresh.
func (s *Services) Ready(cfg *config.Config) bool {
	_, ok := web.ViewBorrowed(s.providers, s.creds, cfg, xaiprovider.Name, false)
	return ok
}

// headers returns standard HTTP headers for xAI API requests.
func headers(key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", "User-Agent": generation.Agent()}
}

// routeHeaders returns xAI API request headers including any custom headers or key formatting on the profile's xAI route.
func (s *Services) routeHeaders(cfg *config.Config, bearer web.Bearer) map[string]string {
	out := headers(bearer.Key)
	if s.providers == nil || s.creds == nil || cfg == nil {
		return out
	}
	if route, ok := s.creds.KindView(s.providers, cfg, xaiprovider.Name); ok {
		maps.Copy(out, route.Headers)
		if !bearer.OAuth && bearer.Key != "" {
			delete(out, "Authorization")
			maps.Copy(out, route.KeyForm().Headers(bearer.Key))
		}
	}
	return out
}

// storage stores xAI remote media storage preferences.
type storage struct {
	enabled, public bool
	// Retention duration in seconds. Zero disables automatic expiration.
	expires int
}

// storageOf loads xAI storage settings under key.
func storageOf(cfg *config.Config, key string) storage {
	return storage{enabled: cfg.GetBool(key + xaiconfig.StorageEnabled), public: cfg.GetBool(key + xaiconfig.StoragePublic),
		expires: int(cfg.GetDuration(key+xaiconfig.StorageExpires) / time.Second)}
}

// options builds xAI storage_options payload fields, or returns nil when disabled.
func (st storage) options(prefix, extension string) map[string]any {
	if !st.enabled {
		return nil
	}
	options := map[string]any{"filename": fmt.Sprintf("%s-%s-%s.%s", prefix, time.Now().UTC().Format("20060102-150405"), strs.Random(4), extension),
		"public_url": st.public}
	if st.expires > 0 {
		options["expires_after"] = st.expires
	}
	return options
}

// notice returns a user-facing billing and retention notice when xAI storage is enabled.
func (st storage) notice(section string) string {
	if !st.enabled {
		return ""
	}
	retention := "without an automatic expiry"
	if st.expires > 0 {
		retention = "for about " + strs.Counted(float64(st.expires)/(24*60*60), "days")
	}
	kept, billed := "a reusable link", "stored files"
	if st.public {
		kept, billed = "a reusable public URL", "stored files and public URL hosting"
	}
	return fmt.Sprintf("xAI storage is enabled so generated media gets %s %s. xAI may bill for %s. "+
		"Disable this with `%s.xai.storage.enabled: false` or set `expires_after` to change the retention.", kept, retention, billed, section)
}

// once returns the storage notice the first time media is stored for section in the profile.
func (st storage) once(cfg *config.Config, section string) string {
	notice := st.notice(section)
	if notice == "" {
		return ""
	}
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "state")
	if os.MkdirAll(dir, 0o700) != nil {
		return notice
	}
	marker := filepath.Join(dir, section+"_xai_storage_notice_seen")
	if fsx.Exists(marker) {
		return ""
	}
	if fsx.Write(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600) == nil {
		_ = fsx.TightenFile(marker)
	}
	return notice
}

// notes wraps a non-empty notice into a single-element slice.
func notes(notice string) []string {
	if notice == "" {
		return nil
	}
	return []string{notice}
}

// fileOutput lists xAI file_output fields copied into generation result extras.
var fileOutput = []string{"filename", "expires_at", "public_url_expires_at", "public_url_error", "storage_error"}
