package generate

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/openai/shaping"
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/xai/config"
	xaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Services makes xAI's images and videos, with the models xAI's own image and video listings give.
type Services struct {
	providers *provider.Registry
	creds     *credentials.Registry
}

// Register adds the service and returns it, for the settings that offer what its listings state and for the video tools.
func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry) *Services {
	s := &Services{providers: providers, creds: creds}
	registry.Register(s)
	return s
}

// pickerLimit bounds how long a picker, a setting or a tool schema waits for a model list that is read again.
const pickerLimit = 10 * time.Second

// waiting returns a context that a picker, a setting or a tool schema reads a list under.
func waiting() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), pickerLimit)
}

func (s *Services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  xaiconfig.Name,
		Title: "xAI",
		Ready: s.Ready,
		Setup: generation.Setup{Badge: "paid", Providers: []string{xaiprovider.OAuthName, xaiprovider.XAIName}, Link: "https://console.x.ai/"},
		Images: &generation.Images{
			About:   "Images and edits from xAI, needs an xAI API key or a Grok sign-in",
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
			About:   "Videos from xAI that you can edit and extend, needs an xAI key or sign-in",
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

// viewed returns the stored xAI bearer for the pickers, with nothing renewed.
func (s *Services) viewed(cfg *config.Config) web.XAI {
	bearer, _ := web.ViewXAIBearer(s.providers, s.creds, cfg, false)
	return bearer
}

// bearer returns the bearer for direct xAI calls under the context, the Grok sign-in first.
func (s *Services) bearer(ctx context.Context, cfg *config.Config) (web.XAI, bool) {
	return web.XAIBearer(ctx, s.providers, s.creds, cfg, false)
}

// Ready reports whether the profile has an xAI key or a Grok sign-in, for the pages and tool checks that show xAI's availability. The
// stored bearer is read, and nothing is renewed while they wait.
func (s *Services) Ready(cfg *config.Config) bool {
	_, ok := web.ViewXAIBearer(s.providers, s.creds, cfg, false)
	return ok
}

// headers returns an xAI call's headers.
func headers(key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", "User-Agent": generation.Agent}
}

// storage is xAI's storage setting for one kind of media.
type storage struct {
	enabled, public bool
	// Whole seconds it keeps them, zero for until they are deleted
	expires int
}

// Storage settings of pictures or videos
func storageOf(cfg *config.Config, key string) storage {
	return storage{enabled: cfg.GetBool(key + xaiconfig.StorageEnabled), public: cfg.GetBool(key + xaiconfig.StoragePublic),
		expires: int(cfg.GetDuration(key+xaiconfig.StorageExpires) / time.Second)}
}

// storage_options of a request, nil when storage is off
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

// notice returns the storage notice. It is empty when storage is off.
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

// once returns the notice on the profile's first stored media in the section, and is empty after that.
func (st storage) once(cfg *config.Config, section string) string {
	notice := st.notice(section)
	if notice == "" {
		return ""
	}
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "state")
	if os.MkdirAll(dir, 0o755) != nil {
		return notice
	}
	marker := filepath.Join(dir, section+"_xai_storage_notice_seen")
	if fsx.Exists(marker) {
		return ""
	}
	os.WriteFile(marker, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o644)
	return notice
}

// The notice as lines, none when it is empty
func notes(notice string) []string {
	if notice == "" {
		return nil
	}
	return []string{notice}
}

// fileOutput lists the file_output keys that a result's extras copy.
var fileOutput = []string{"filename", "expires_at", "public_url_expires_at", "public_url_error", "storage_error"}
