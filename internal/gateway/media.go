package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/mediacache"
	mediacacheconfig "github.com/lotekrelay/icebath/v2/internal/mediacache/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Retry and timeout parameters for downloading incoming user attachments.
var (
	fetchIdle  = 30 * time.Second
	fetchAgain = 2
	fetchWait  = 1500 * time.Millisecond
)

// tidyEvery is how often expired files are purged from profile media caches.
const tidyEvery = time.Hour

// privateAddress is returned when a file URL resolves to a private network and PrivateURLs is disabled.
const privateAddress = "The file URL is on a private network. Turn on Private in /settings web to allow that."

// errStalled indicates no bytes arrived before fetchIdle elapsed.
var errStalled = errors.New("the download stalled")

// StatusError indicates an HTTP download returned a non-2xx status code.
type StatusError struct {
	// Redacted URL (without userinfo, query, or fragment) and HTTP status.
	Address string
	Code    int
	Status  string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("The file URL returned %s.", e.Status)
}

// keyless strips credentials, query parameters, and fragments from address for safe logging and error messages.
func keyless(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return "the address"
	}
	parsed.User, parsed.RawQuery, parsed.Fragment = nil, "", ""
	return parsed.String()
}

// Open opens a local file or downloads file.URL, enforcing private-network guards unless the host matches configured app servers.
func (l *Link) Open(ctx context.Context, file File) (io.ReadCloser, int64, error) {
	if file.Path != "" {
		f, err := os.Open(file.Path)
		if err != nil {
			return nil, 0, err
		}
		info, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, 0, err
		}
		return f, info.Size(), nil
	}
	if file.URL == "" {
		return nil, 0, errors.New("The file has neither a path nor a URL.")
	}
	client := l.Client(0)
	if !l.own(file.URL) {
		if !web.SafeURL(l.Config, file.URL) {
			return nil, 0, Refuse(errors.New(privateAddress))
		}
		// Enforce private-network checks on all connections and redirects.
		client = web.Client(l.Config, 0, true)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, file.URL, nil)
	if err != nil {
		return nil, 0, err
	}
	// Set a User-Agent because some media hosts reject requests without one.
	request.Header.Set("User-Agent", provider.UserAgent("icebath"))
	request.Header.Set("Accept", "*/*")
	response, err := client.Do(request)
	if err != nil {
		if _, blocked := errors.AsType[*web.BlockedError](err); blocked {
			return nil, 0, Refuse(errors.New(privateAddress))
		}
		// Strip query secrets from *url.Error URLs.
		if failed, ok := errors.AsType[*url.Error](err); ok {
			failed.URL = keyless(file.URL)
		}
		return nil, 0, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, 0, &StatusError{Address: keyless(file.URL), Code: response.StatusCode, Status: response.Status}
	}
	return response.Body, response.ContentLength, nil
}

// hostPort extracts the normalized host and port from a URL or host[:port] string, or empty strings if invalid.
func hostPort(value string) (host, port string) {
	value = strings.TrimSpace(value)
	if value == "" || strings.ContainsAny(value, " \t\r\n") {
		return "", ""
	}
	if !strings.Contains(value, "://") {
		// Reject bare tokens or nicknames without a dot unless they are valid IP addresses.
		named := value
		if h, p, err := net.SplitHostPort(value); err == nil {
			named, port = h, p
		}
		named = strings.TrimSuffix(strings.TrimPrefix(named, "["), "]")
		if _, err := netip.ParseAddr(named); err != nil && (!strings.Contains(named, ".") || strings.ContainsAny(named, "/@?#")) {
			return "", ""
		}
		return strings.ToLower(strings.TrimSuffix(named, ".")), port
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" {
		return "", ""
	}
	port = parsed.Port()
	if port == "" {
		switch strings.ToLower(parsed.Scheme) {
		case "https", "wss":
			port = "443"
		case "http", "ws":
			port = "80"
		}
	}
	return strings.ToLower(strings.TrimSuffix(parsed.Hostname(), ".")), port
}

// own reports whether address targets a server configured in this platform's non-secret settings.
func (l *Link) own(address string) bool {
	host, port := hostPort(address)
	if host == "" || !strings.Contains(address, "://") {
		return false
	}
	section, ok := l.Config.Section(gatewayconfig.Platform(l.Platform.Name))
	if !ok {
		return false
	}
	for _, setting := range section.Settings {
		// Skip secret fields so API keys are never treated as hostnames.
		if setting.Secret {
			continue
		}
		var values []string
		switch value := l.Config.Get(setting.Key).(type) {
		case string:
			values = []string{value}
		case []string:
			values = value
		case []any:
			for _, one := range value {
				if text, ok := one.(string); ok {
					values = append(values, text)
				}
			}
		}
		for _, value := range values {
			if named, at := hostPort(value); named == host && (at == "" || at == port) {
				return true
			}
		}
	}
	return false
}

// take downloads incoming message files into the profile media cache, skipping oversized or invalid entries with error messages.
func (g *Gateway) take(ctx context.Context, link *Link, files []File) (kept []File, problems []string) {
	if len(files) == 0 {
		return nil, nil
	}
	limit := int64(link.Config.GetInt(gatewayconfig.MaxInbound))
	conn, _ := link.connection()
	var total int64
	for _, file := range files {
		called := strs.Filled(file.Name, "a "+strs.Filled(file.Kind, "file"))
		// A skipped attachment of the message being replied to says so, so it is never taken for one the user sent now.
		if file.Replied {
			called = "The replied-to " + strs.Filled(file.Name, strs.Filled(file.Kind, "file"))
		}
		if limit > 0 && file.Size > limit {
			problems = append(problems, fmt.Sprintf("%s was skipped: it is %s, over the %s limit for chat app files.", called,
				strs.Size(float64(file.Size)), strs.Size(float64(limit))))
			continue
		}
		together := fmt.Sprintf("%s was skipped: one message's files are limited to %s in total.", called, strs.Size(float64(limit)))
		if limit > 0 && total >= limit {
			problems = append(problems, together)
			continue
		}
		got, err := g.cache(ctx, link, conn, file, max(limit-total, 0))
		if large, ok := errors.AsType[*mediacache.TooLargeError](err); ok {
			if large.Limit < limit {
				problems = append(problems, together)
			} else {
				problems = append(problems, fmt.Sprintf("%s was skipped: it is over the %s limit for chat app files.", called,
					strs.Size(float64(limit))))
			}
			continue
		}
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s was skipped: %s", called, strs.Full(err.Error())))
			continue
		}
		total += got.Size
		kept = append(kept, got)
	}
	return kept, problems
}

// class maps a platform attachment kind to a mediacache kind for content validation.
func class(kind string) string {
	switch kind {
	case Image, Sticker:
		return mediacache.Image
	case Audio, Voice:
		return mediacache.Audio
	case Video, Animation:
		return mediacache.Video
	}
	return ""
}

// settled returns the final File.Kind from the platform hint and detected media kind.
func settled(app, bytes string) string {
	switch {
	case app == Voice && bytes == mediacache.Audio, app == Sticker && bytes == mediacache.Image,
		app == Animation && (bytes == mediacache.Video || bytes == mediacache.Image):
		return app
	case bytes == mediacache.Image:
		return Image
	case bytes == mediacache.Audio:
		return Audio
	case bytes == mediacache.Video:
		return Video
	}
	return Document
}

// cache stores an incoming attachment in the media cache, retrying transient download failures.
func (g *Gateway) cache(ctx context.Context, link *Link, conn Connection, file File, limit int64) (File, error) {
	for attempt := 0; ; attempt++ {
		kept, err := g.cacheOnce(ctx, link, conn, file, limit)
		if err == nil || attempt >= fetchAgain || !passing(err) || ctx.Err() != nil {
			return kept, err
		}
		link.Log().Debug().Str("file", file.Name).Int("try", attempt+2).Err(err).Msg("Retrying user file download")
		select {
		case <-ctx.Done():
			return File{}, err
		case <-time.After(time.Duration(attempt+1) * fetchWait):
		}
	}
}

// passing reports whether err is a transient download failure worth retrying.
func passing(err error) bool {
	if errors.Is(err, errStalled) {
		return true
	}
	if _, refused := errors.AsType[*Refusal](err); refused {
		return false
	}
	if status, ok := errors.AsType[*StatusError](err); ok {
		return status.Code == http.StatusTooManyRequests || status.Code >= 500
	}
	timeout, ok := errors.AsType[net.Error](err)
	return ok && timeout.Timeout()
}

// patient resets an idle deadline timer whenever Read receives bytes.
type patient struct {
	io.ReadCloser
	timer *time.Timer
}

func (p *patient) Read(into []byte) (int, error) {
	n, err := p.ReadCloser.Read(into)
	if n > 0 {
		p.timer.Reset(fetchIdle)
	}
	return n, err
}

// cacheOnce performs a single attempt to copy or download file into the profile media cache.
func (g *Gateway) cacheOnce(ctx context.Context, link *Link, conn Connection, file File, limit int64) (File, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stalled atomic.Bool
	timer := time.AfterFunc(fetchIdle, func() {
		stalled.Store(true)
		cancel()
	})
	defer timer.Stop()
	var body io.ReadCloser
	var err error
	fetcher, fetches := conn.(Fetcher)
	own := file.Path != "" && fsx.Within(file.Path, link.Folder())
	switch {
	case file.Path != "":
		// Enforce file-read guards on local paths outside the link's own staging folder.
		if refusal := g.unreadable(link.Config, file.Path); refusal != "" && !own {
			return File{}, Refuse(errors.New(refusal))
		}
		if !fsx.IsFile(file.Path) {
			return File{}, Refuse(errors.New("the app does not have that file"))
		}
		body, err = os.Open(file.Path)
	case fetches && (file.ID != "" || file.URL == ""):
		body, err = fetcher.Fetch(ctx, file)
	case file.URL != "":
		body, _, err = link.Open(ctx, file)
	default:
		err = Refuse(errors.New("the app did not provide a download link"))
	}
	var kept mediacache.Kept
	if err == nil {
		kept, err = mediacache.Keep(link.Config, mediacache.Source{Name: file.Name, MIME: file.MIME, Kind: class(file.Kind)},
			&patient{ReadCloser: body, timer: timer}, limit)
		body.Close()
	}
	if err != nil {
		if stalled.Load() {
			return File{}, errStalled
		}
		return File{}, err
	}
	if own {
		os.Remove(file.Path)
		// Remove the temporary per-file directory if empty.
		os.Remove(filepath.Dir(file.Path))
	}
	file.Path, file.Size, file.MIME = kept.Path, kept.Size, kept.MIME
	file.Name, file.Kind = strs.Filled(strings.TrimSpace(file.Name), kept.Name), settled(file.Kind, kept.Kind)
	return file, nil
}

// shown returns a mapper converting host cache paths to sandbox-visible paths when sandboxed.
func (g *Gateway) shown(cfg *config.Config) func(path string) string {
	return func(path string) string {
		if g.terminal == nil {
			return path
		}
		return g.terminal.Visible(cfg, path)
	}
}

// tidy sweeps expired media cache files across all scheduled profiles.
func (g *Gateway) tidy() {
	if g.runner == nil {
		return
	}
	for _, profile := range g.runner.Scheduled() {
		if removed := tidied(g.settings(profile)); removed > 0 {
			log.Info().Str("profile", profile).Int("files", removed).Msg("Evicted expired files from media cache")
		}
		// Retained attachments go once nothing needs them (retain.go).
		if removed := g.unretain(g.ctx, g.settings(profile)); removed > 0 {
			log.Info().Str("profile", profile).Int("files", removed).Msg("Removed retained attachments nothing needs any more")
		}
	}
}

// tidied sweeps expired media cache files for cfg and returns the number deleted.
func tidied(cfg *config.Config) int {
	return mediacache.Sweep(cfg, cfg.GetDuration(mediacacheconfig.Retention))
}
