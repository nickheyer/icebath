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
	xaiconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/generators/xai/config"
	xaiprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/xai/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// xAI's images and videos, with the live list of its picture models kept per address and key
type Services struct {
	providers *provider.Registry
	creds     *credentials.Registry
	live      generation.Catalogs[catalog]
}

func Register(registry *generation.Registry, providers *provider.Registry, creds *credentials.Registry) *Services {
	s := &Services{providers: providers, creds: creds, live: generation.Catalogs[catalog]{Retry: generation.Retry}}
	registry.Register(s)
	return s
}

func (s *Services) Services(*config.Config) []generation.Service {
	return []generation.Service{{
		Name:  xaiconfig.Name,
		Title: "xAI",
		Ready: s.Ready,
		Setup: generation.Setup{Badge: "paid", Providers: []string{xaiprovider.OAuthName, xaiprovider.XAIName}, Link: "https://console.x.ai/"},
		Images: &generation.Images{
			About:   "Grok images and edits, needs an xAI API key or a Grok sign-in",
			Section: xaiconfig.ImageKey,
			Model:   xaiconfig.ImageModel,
			Models:  s.imageModels,
			Default: func(context.Context, *config.Config) string { return xaiconfig.DefaultImageModel },
			Takes: func(cfg *config.Config) generation.ImageTakes {
				return generation.ImageTakes{Edits: true, References: maxSources, Notes: notes(storageOf(cfg, xaiconfig.ImageKey).notice("image_gen"))}
			},
			Generate: s.draw,
		},
		Videos: &generation.Videos{
			About:   "Grok videos you can edit and extend, needs an xAI key or sign-in",
			Section: xaiconfig.VideoKey,
			Model:   xaiconfig.VideoModel,
			Models:  func(context.Context, *config.Config) []generation.Model { return videoModels },
			Default: func(context.Context, *config.Config) string { return textVideoModel },
			Takes: func(cfg *config.Config) generation.VideoTakes {
				lines := []string{"chaining: for edit/extend pass the public HTTPS MP4 in `video` or `public_url` from the prior Imagine result (files-cdn). For " +
					"image-to-video / reference-to-video pass public image URLs the same way"}
				if notice := storageOf(cfg, xaiconfig.VideoKey).notice("video_gen"); notice != "" {
					lines = append(lines, "storage: "+notice)
				}
				return generation.VideoTakes{Modalities: []string{"text", "image"}, Aspects: videoAspects, Resolutions: videoResolutions, MinDuration: 1,
					MaxDuration: 15, Seed: true, References: maxVideoReferences, Notes: lines}
			},
			Generate: s.Generate,
		},
	}}
}

// Bearer of direct calls to xAI under the context given, the Grok sign-in first
func (s *Services) bearer(ctx context.Context, cfg *config.Config) (web.XAI, bool) {
	return web.XAIBearer(ctx, s.providers, s.creds, cfg, false)
}

// Whether the profile has xAI's key or Grok sign-in, for the pages and the checks of tools that show whether xAI can be used: the bearer
// read as it is kept, nothing renewed while they wait
func (s *Services) Ready(cfg *config.Config) bool {
	_, ok := web.ViewXAIBearer(s.providers, s.creds, cfg, false)
	return ok
}

// Headers of a call to xAI
func headers(key string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + key, "Content-Type": "application/json", "User-Agent": generation.Agent}
}

// How xAI keeps what it makes of a kind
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

// Notice of what storage means, empty when it is off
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
	return fmt.Sprintf("xAI Imagine storage is enabled so generated media gets %s %s. xAI may bill for %s. "+
		"Disable this with `%s.xai.storage.enabled: false` or set `expires_after` to change the retention.", kept, retention, billed, section)
}

// The notice the first time the profile stores media of the section, empty after that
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

// Keys of file_output an answer's extras carry over
var fileOutput = []string{"filename", "expires_at", "public_url_expires_at", "public_url_error", "storage_error"}
