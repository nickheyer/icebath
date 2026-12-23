package wire

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// MediaLimit mirrors the connector's media store cap, so an oversized file fails here instead of after an upload.
const MediaLimit = 25 << 20

// mediaWait bounds one media request.
const mediaWait = 30 * time.Second

// mediaAgent identifies media requests; some public hosts refuse a default client user agent.
const mediaAgent = "icebath-connector/1 (+https://github.com/lotekrelay/icebath)"

// uploadDelays are the waits before each extra upload attempt. A transient hop failure usually clears within seconds, and a dropped
// attachment is worse than a short wait.
var uploadDelays = []time.Duration{2 * time.Second, 5 * time.Second}

// retriedStatuses are the upload answers worth another attempt. The connector never answers 403 on its media route, so a 403 is an
// intermediary refusing on its own; 400, 401, 413 and 415 are final.
var retriedStatuses = []int{http.StatusForbidden, http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
	http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout}

// MediaClient talks to the connector's /relay/media routes. Media crosses the link by reference: inbound events name connector
// re-hosts and outbound send_media ops name a URL the connector resolves back to bytes.
type MediaClient struct {
	connector   Connector
	credentials Credentials
	log         *zerolog.Logger

	mu sync.Mutex
	// Origins already warned about serving a /relay/media/ path without being the connector.
	warned map[string]bool
}

// NewMediaClient returns a media client for connector authenticated with credentials.
func NewMediaClient(connector Connector, credentials Credentials, log *zerolog.Logger) *MediaClient {
	return &MediaClient{connector: connector, credentials: credentials, log: log, warned: map[string]bool{}}
}

// Ready reports whether the client can authenticate.
func (m *MediaClient) Ready() bool {
	return m != nil && m.connector.Base != "" && m.credentials.Ready()
}

// Rehosted reports whether address is a connector re-host that needs the link's bearer. Inbound media URLs are influenced by chat
// apps, so only a URL on the connector's own origin under its base path qualifies: userinfo, backslashes and dot segments are refused
// so no parser difference can hand the bearer to another host.
func (m *MediaClient) Rehosted(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil || parsed.User != nil || strings.Contains(parsed.Host, "\\") || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return false
	}
	if !httpx.SameBaseOrigin(address, m.connector.Base) {
		return false
	}
	unescaped, err := url.PathUnescape(parsed.EscapedPath())
	if err != nil || slices.Contains(strings.Split(strings.ReplaceAll(unescaped, "\\", "/"), "/"), "..") {
		return false
	}
	base, err := url.Parse(m.connector.Base)
	return err == nil && strings.HasPrefix(parsed.EscapedPath(), strings.TrimRight(base.EscapedPath(), "/")+"/relay/media/")
}

// Foreign warns once per origin when a URL shaped like a re-host is not on the connector's origin and so is fetched without the
// bearer. The connector mints re-hosts from its own public base, which a deployment can set apart from the URL this link dials; those
// downloads then fail, so both origins are named instead of losing attachments quietly.
func (m *MediaClient) Foreign(address string) {
	parsed, err := url.Parse(address)
	if err != nil || !strings.Contains(parsed.Path, "/relay/media/") || httpx.SameBaseOrigin(address, m.connector.Base) {
		return
	}
	origin := parsed.Scheme + "://" + parsed.Host
	m.mu.Lock()
	seen := m.warned[origin]
	m.warned[origin] = true
	m.mu.Unlock()
	if !seen && m.log != nil {
		m.log.Warn().Str("origin", origin).Str("connector", m.connector.Base).
			Msg("A host serves a /relay/media/ path but is not on the connector's origin, so its media is fetched without the agent's bearer. If it is the connector, its public base URL must share the relay URL's origin")
	}
}

// Moved reports a connector re-host that redirected off the connector's origin, for example to a storage service. The bearer stays
// with the connector, so the caller fetches the new address as it fetches any public URL, with its own private-network guard.
type Moved struct {
	URL string
}

func (m *Moved) Error() string {
	return "the connector moved the attachment to " + m.URL
}

// Open fetches a connector re-host with the agent's bearer. Redirects within the connector's origin are followed with the bearer; a
// redirect that leaves it returns *Moved instead of being followed, so neither the bearer nor an unguarded request leaves the
// connector. The body is capped at MediaLimit.
func (m *MediaClient) Open(ctx context.Context, address string) (io.ReadCloser, error) {
	if !m.Rehosted(address) {
		return nil, errors.New("the attachment is not one of the connector's re-hosted files")
	}
	if !m.Ready() {
		return nil, errors.New("the connector's media needs this agent's credentials, which it does not hold yet")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	bearer := m.credentials.Bearer()
	request.Header.Set("User-Agent", mediaAgent)
	request.Header.Set("Authorization", "Bearer "+bearer)
	client := httpx.Client(m.connector.Env, mediaWait)
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !httpx.SameBaseOrigin(next.URL.String(), m.connector.Base) {
			return http.ErrUseLastResponse
		}
		return httpx.Redirect(next, via)
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 == 3 {
		defer response.Body.Close()
		location, err := response.Location()
		if err != nil {
			return nil, fmt.Errorf("the connector redirected the attachment without a usable address: %w", err)
		}
		return nil, &Moved{URL: location.String()}
	}
	if response.StatusCode/100 != 2 {
		defer response.Body.Close()
		return nil, answered(response, bearer, m.credentials.Secret)
	}
	if response.ContentLength > MediaLimit {
		response.Body.Close()
		return nil, fmt.Errorf("the attachment is larger than %d MB", MediaLimit>>20)
	}
	return &capped{ReadCloser: response.Body, left: MediaLimit}, nil
}

// capped fails a read that runs past the media cap.
type capped struct {
	io.ReadCloser
	left int64
}

func (c *capped) Read(into []byte) (int, error) {
	n, err := c.ReadCloser.Read(into)
	if c.left -= int64(n); c.left < 0 {
		return n, fmt.Errorf("the attachment is larger than %d MB", MediaLimit>>20)
	}
	return n, err
}

// Upload posts a local file to /relay/media and returns the reference a send_media op names. Transient failures are retried after
// uploadDelays; a final answer from the connector is not. The error says why the last attempt failed.
func (m *MediaClient) Upload(ctx context.Context, file, name string) (string, error) {
	if !m.Ready() {
		return "", errors.New("the media client holds no credentials")
	}
	// The size is checked before reading, and the read stops past the cap, so a huge file is never loaded whole.
	opened, err := os.Open(file)
	if err != nil {
		return "", errors.New("the attachment file is unreadable")
	}
	defer opened.Close()
	info, err := opened.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("the attachment file is unreadable")
	}
	if info.Size() == 0 || info.Size() > MediaLimit {
		return "", fmt.Errorf("the attachment size %d is outside 1 to %d bytes", info.Size(), MediaLimit)
	}
	data, err := io.ReadAll(io.LimitReader(opened, MediaLimit+1))
	if err != nil {
		return "", errors.New("the attachment file is unreadable")
	}
	if len(data) == 0 || len(data) > MediaLimit {
		return "", fmt.Errorf("the attachment size %d is outside 1 to %d bytes", len(data), MediaLimit)
	}
	if name = strings.TrimSpace(name); name == "" {
		name = filepath.Base(file)
	}
	name = cut(name, 255)
	kind := mime.TypeByExtension(strings.ToLower(path.Ext(name)))
	if kind == "" {
		kind = mime.TypeByExtension(strings.ToLower(filepath.Ext(file)))
	}
	if kind == "" {
		kind = "application/octet-stream"
	}
	var reason error
	for attempt := 0; ; attempt++ {
		reference, again, err := m.upload(ctx, data, kind, name)
		if err == nil {
			if attempt > 0 && m.log != nil {
				m.log.Info().Str("file", name).Int("attempt", attempt+1).Msg("Connector media upload succeeded after a retry")
			}
			return reference, nil
		}
		reason = err
		if !again || attempt >= len(uploadDelays) {
			break
		}
		if m.log != nil {
			m.log.Warn().Str("file", name).Int("attempt", attempt+1).Err(err).Dur("again", uploadDelays[attempt]).Msg("Connector media upload failed")
		}
		timer := time.NewTimer(uploadDelays[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		case <-timer.C:
		}
	}
	return "", reason
}

// upload makes one attempt and reports whether a failure is worth retrying. The bearer is minted per attempt so a retry never
// presents a token that aged during the wait.
func (m *MediaClient) upload(ctx context.Context, data []byte, kind, name string) (string, bool, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, m.connector.Base+"/relay/media", bytes.NewReader(data))
	if err != nil {
		return "", false, err
	}
	bearer := m.credentials.Bearer()
	request.Header.Set("User-Agent", mediaAgent)
	request.Header.Set("Authorization", "Bearer "+bearer)
	request.Header.Set("Content-Type", kind)
	request.Header.Set("X-Media-Filename", name)
	response, err := httpx.Client(m.connector.Env, mediaWait).Do(request)
	if err != nil {
		return "", ctx.Err() == nil, fmt.Errorf("transport error: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode/100 != 2 {
		return "", slices.Contains(retriedStatuses, response.StatusCode), answered(response, bearer, m.credentials.Secret)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<16))
	if err != nil {
		return "", false, fmt.Errorf("unreadable connector answer: %w", err)
	}
	answer := parse(body)
	if answer == nil {
		return "", false, errors.New("unreadable connector answer: it is not a JSON object")
	}
	// A numeric ID keeps its JSON spelling; zero, blank and missing IDs are no ID at all.
	id := strings.TrimSpace(answer.text("id"))
	if id == "" || id == "0" {
		return "", false, errors.New("the connector answered without a media ID")
	}
	return m.connector.Base + "/relay/media/" + url.PathEscape(id), false, nil
}
