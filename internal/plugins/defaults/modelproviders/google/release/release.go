// Package release discovers the Hub version and its build changelist from Google's distribution.
package release

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/install"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

const (
	refreshEvery = 6 * time.Hour
	retryAfter   = 5 * time.Minute
	fetchWait    = 30 * time.Second
	maxArchive   = 1 << 30
	maxBinary    = 384 << 20
	maxDownload  = 160 << 20
	readAhead    = 4 << 20
)

// Identity is one release's version and changelist. They are always replaced together.
type Identity struct {
	Version    string `json:"version"`
	Changelist string `json:"changelist"`
}

type snapshot struct {
	Identity
	Artifact string    `json:"artifact"`
	Checked  time.Time `json:"checked"`
}

type cache struct {
	mu       sync.Mutex
	loaded   bool
	current  snapshot
	next     time.Time
	inflight chan struct{}
	fetch    func(context.Context, httpx.Env, string, snapshot) (snapshot, error)
}

var releases cache

// Latest checks for updates at most once per interval. A failed update retains the last successful identity,
// including across restarts. No requests or filesystem writes happen at package initialization.
func Latest(ctx context.Context, env httpx.Env) Identity {
	return releases.latest(ctx, env, filepath.Join(install.Cache(), "antigravity", "release.json"), googleconfig.ReleaseManifest())
}

func fallback() Identity {
	return Identity{Version: googleconfig.FallbackVersion(), Changelist: googleconfig.FallbackChangelist()}
}

// Release version, changelist and build stamp patterns, compiled on first use.
var (
	versionPattern    = lazyRegexp(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	changelistPattern = lazyRegexp(`^[1-9][0-9]{0,19}$`)
	stampPattern      = lazyRegexp(`changelist ([0-9]+) with baseline [0-9]+ in a mint client based on //depot/branches/antigravity_web_release_branch/`)
)

func valid(identity Identity) bool {
	return versionPattern().MatchString(identity.Version) && changelistPattern().MatchString(identity.Changelist)
}

func older(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := range x {
		if len(x[i]) != len(y[i]) {
			return len(x[i]) < len(y[i])
		}
		if x[i] != y[i] {
			return x[i] < y[i]
		}
	}
	return false
}

func (c *cache) latest(ctx context.Context, env httpx.Env, path, manifest string) Identity {
	if ctx == nil {
		ctx = context.Background()
	}
	for {
		c.mu.Lock()
		if !c.loaded {
			c.loaded = true
			c.current.Identity = fallback()
			if data, err := os.ReadFile(path); err == nil {
				var saved snapshot
				if json.Unmarshal(data, &saved) == nil && valid(saved.Identity) && !older(saved.Version, c.current.Version) &&
					!saved.Checked.After(time.Now().Add(time.Minute)) {
					c.current = saved
					c.next = saved.Checked.Add(refreshEvery)
				}
			}
		}
		previous := c.current
		if time.Now().Before(c.next) || ctx.Err() != nil {
			c.mu.Unlock()
			return previous.Identity
		}
		if pending := c.inflight; pending != nil {
			c.mu.Unlock()
			select {
			case <-pending:
				continue
			case <-ctx.Done():
				return previous.Identity
			}
		}
		c.inflight = make(chan struct{})
		c.mu.Unlock()

		requestCtx, cancel := context.WithTimeout(ctx, fetchWait)
		fetch := c.fetch
		if fetch == nil {
			fetch = func(ctx context.Context, env httpx.Env, address string, previous snapshot) (snapshot, error) {
				return discover(ctx, httpx.Client(env, fetchWait), address, previous)
			}
		}
		fresh, err := fetch(requestCtx, env, manifest, previous)
		cancel()
		if err == nil {
			fresh.Checked = time.Now()
			data, _ := json.Marshal(fresh)
			if writeErr := fsx.Write(path, data, 0o600); writeErr != nil {
				log.Debug().Err(writeErr).Msg("Antigravity's discovered release could not be cached on disk")
			}
		} else if ctx.Err() == nil {
			log.Warn().Err(err).Str("version", previous.Version).Msg("Failed to refresh Antigravity release, retaining last known identity")
		}
		c.mu.Lock()
		if err == nil {
			c.current, c.next = fresh, fresh.Checked.Add(refreshEvery)
		} else if ctx.Err() == nil {
			c.next = time.Now().Add(retryAfter)
		}
		close(c.inflight)
		c.inflight = nil
		identity := c.current.Identity
		c.mu.Unlock()
		return identity
	}
}

type manifestFile struct {
	URL  string `yaml:"url"`
	Size int64  `yaml:"size"`
}

func discover(ctx context.Context, client *http.Client, address string, previous snapshot) (snapshot, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return snapshot{}, err
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := client.Do(req)
	if err != nil {
		return snapshot{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return snapshot{}, fmt.Errorf("Antigravity manifest: HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, (64<<10)+1))
	if err != nil {
		return snapshot{}, err
	}
	if len(data) > 64<<10 {
		return snapshot{}, errors.New("Antigravity manifest exceeds 64 KiB")
	}
	var manifest struct {
		Version string         `yaml:"version"`
		Files   []manifestFile `yaml:"files"`
	}
	if err := yaml.Unmarshal(data, &manifest); err != nil {
		return snapshot{}, err
	}
	if !versionPattern().MatchString(manifest.Version) {
		return snapshot{}, errors.New("Antigravity manifest is missing a valid version")
	}
	if older(manifest.Version, previous.Version) {
		return previous, nil
	}
	for _, file := range manifest.Files {
		u, err := url.Parse(file.URL)
		if err != nil || u.Scheme != "https" || u.Host != "storage.googleapis.com" || u.User != nil || u.RawQuery != "" ||
			!strings.HasPrefix(u.Path, "/antigravity-public/antigravity-hub/"+manifest.Version+"-") || !strings.HasSuffix(u.Path, "/Antigravity.zip") {
			continue
		}
		if file.Size <= 0 || file.Size > maxArchive {
			return snapshot{}, errors.New("Antigravity archive has an invalid size")
		}
		if previous.Version == manifest.Version && previous.Artifact == file.URL {
			return previous, nil
		}
		changelist, err := archiveChangelist(ctx, client, file)
		if err != nil {
			return snapshot{}, err
		}
		identity := Identity{Version: manifest.Version, Changelist: changelist}
		if !valid(identity) {
			return snapshot{}, errors.New("Antigravity archive has an invalid build stamp")
		}
		return snapshot{Identity: identity, Artifact: file.URL}, nil
	}
	return snapshot{}, errors.New("Antigravity manifest is missing an official Hub ZIP")
}

// Read the language server itself: smaller helper binaries are not necessarily built at the same changelist.
// Range requests skip the rest of the application, and scanning stops once the build stamp is found.
func archiveChangelist(ctx context.Context, client *http.Client, file manifestFile) (string, error) {
	reader := &remoteArchive{ctx: ctx, client: client, file: file}
	archive, err := zip.NewReader(reader, file.Size)
	if err != nil {
		return "", fmt.Errorf("read Antigravity ZIP directory: %w", err)
	}
	for _, entry := range archive.File {
		if entry.Name != "Antigravity.app/Contents/Resources/bin/language_server" {
			continue
		}
		if entry.UncompressedSize64 > maxBinary || entry.CompressedSize64 > maxDownload {
			return "", errors.New("Antigravity language server exceeds the discovery size limit")
		}
		body, err := entry.Open()
		if err != nil {
			return "", err
		}
		defer body.Close()
		buffer := make([]byte, 128<<10)
		var tail []byte
		limited := io.LimitReader(body, maxBinary+1)
		stamps := stampPattern()
		for {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			n, readErr := limited.Read(buffer)
			window := append(tail, buffer[:n]...)
			if stamp := stamps.FindSubmatch(window); stamp != nil {
				return string(stamp[1]), nil
			}
			if readErr != nil {
				if readErr != io.EOF {
					return "", readErr
				}
				break
			}
			tail = append(tail[:0], window[max(0, len(window)-512):]...)
		}
		return "", errors.New("Antigravity language server is missing a recognized build stamp")
	}
	return "", errors.New("Antigravity ZIP is missing the language server binary")
}

type remoteArchive struct {
	ctx        context.Context
	client     *http.Client
	file       manifestFile
	offset     int64
	page       []byte
	downloaded int64
}

func (r *remoteArchive) ReadAt(p []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, errors.New("negative ZIP offset")
	}
	n := 0
	for len(p) > 0 {
		if offset >= r.file.Size {
			return n, io.EOF
		}
		if offset < r.offset || offset >= r.offset+int64(len(r.page)) {
			end := min(r.file.Size, offset+readAhead)
			if r.downloaded+end-offset > maxDownload {
				return n, errors.New("Antigravity discovery exceeded its download limit")
			}
			req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.file.URL, nil)
			if err != nil {
				return n, err
			}
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", offset, end-1))
			req.Header.Set("Accept-Encoding", "identity")
			resp, err := r.client.Do(req)
			if err != nil {
				return n, err
			}
			want := fmt.Sprintf("bytes %d-%d/%d", offset, end-1, r.file.Size)
			if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != want {
				resp.Body.Close()
				return n, fmt.Errorf("Antigravity archive returned an invalid range (HTTP %d)", resp.StatusCode)
			}
			page, err := io.ReadAll(io.LimitReader(resp.Body, end-offset+1))
			resp.Body.Close()
			if err != nil {
				return n, err
			}
			if int64(len(page)) != end-offset {
				return n, errors.New("Antigravity archive range has the wrong length: " + strconv.Itoa(len(page)))
			}
			r.offset, r.page = offset, page
			r.downloaded += int64(len(page))
		}
		copied := copy(p, r.page[offset-r.offset:])
		n, offset, p = n+copied, offset+int64(copied), p[copied:]
	}
	return n, nil
}
