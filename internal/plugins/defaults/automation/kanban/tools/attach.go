package tools

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Redirect limit, per-hop idle timeout, and total download timeout for kanban_attach_url.
const (
	redirects  = 5
	hopIdle    = 30 * time.Second
	fetchLimit = 10 * time.Minute
)

// slowDownload is the error a download ends with when it outlasts fetchLimit. Its message is built only when read.
type slowDownload struct{}

func (slowDownload) Error() string {
	return fmt.Sprintf("the download took longer than %d minutes", int(fetchLimit.Minutes()))
}

// Error returned when a download exceeds fetchLimit.
var errSlow error = slowDownload{}

// SQLite files for a board database that must not be read or written directly by other plugins.
var boardFiles = []string{"kanban.db", "kanban.db-wal", "kanban.db-shm"}

// attach decodes base64 file bytes and stores them as a task attachment.
func (r registrant) attach(ctx context.Context, c *call) (string, error) {
	id, err := c.task(noTask)
	if err != nil {
		return "", err
	}
	if err := c.own(id); err != nil {
		return "", err
	}
	name := c.text("filename")
	if name == "" {
		return "", refused("filename is required")
	}
	content := c.text("content_base64")
	if content == "" {
		return "", refused("content_base64 is required")
	}
	data, err := decoded(content)
	if _, plain := errors.AsType[refused](err); plain {
		return "", err
	}
	if err != nil {
		log.Debug().Str("task", id).Err(err).Msg("Invalid base64 in attachment payload")
		return "", refused("content_base64 is not valid base64")
	}
	if len(data) > board.AttachmentLimit {
		return "", refused(fmt.Sprintf("attachment exceeds %d MB limit", board.AttachmentLimit>>20))
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	return keep(ctx, c, store, id, name, c.text("content_type"), data)
}

// decoded decodes standard or URL-safe base64 ignoring whitespace and padding, rejecting inputs larger than AttachmentLimit before decoding.
func decoded(text string) ([]byte, error) {
	clean := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return -1
		case r == '-':
			return '+'
		case r == '_':
			return '/'
		}
		return r
	}, text)
	if (len(clean)-strings.Count(clean, "="))/4*3 > board.AttachmentLimit {
		return nil, refused(fmt.Sprintf("attachment exceeds %d MB limit", board.AttachmentLimit>>20))
	}
	out := make([]byte, 0, base64.RawStdEncoding.DecodedLen(len(clean)))
	for part := range strings.SplitSeq(clean, "=") {
		data, err := base64.RawStdEncoding.DecodeString(part)
		if err != nil {
			return nil, err
		}
		out = append(out, data...)
	}
	return out, nil
}

// attachURL downloads a file over HTTP(S) and stores it as a task attachment.
func (r registrant) attachURL(ctx context.Context, c *call) (string, error) {
	id, err := c.task(noTask)
	if err != nil {
		return "", err
	}
	if err := c.own(id); err != nil {
		return "", err
	}
	target := c.text("url")
	if target == "" {
		return "", refused("url is required")
	}
	name := c.text("filename")
	if name == "" {
		name = c.text("title")
	}
	if name == "" {
		parsed, err := url.Parse(target)
		if err != nil {
			return "", err
		}
		name = parsed.Path
		if at := strings.LastIndex(name, "/"); at >= 0 {
			name = name[at+1:]
		}
		if name = strings.TrimSpace(name); name == "" {
			name = "download"
		}
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	// Verify the task exists before starting a potentially slow download.
	if _, err := store.Task(ctx, id); err != nil {
		return "", absent(err, id)
	}
	data, served, err := download(ctx, c.Env.Config, target)
	if err != nil {
		return "", err
	}
	kind := c.text("content_type")
	if kind == "" {
		kind = served
	}
	return keep(ctx, c, store, id, name, kind, data)
}

// keep writes attachment bytes to the board store under the caller's profile.
func keep(ctx context.Context, c *call, store *board.Store, id, name, kind string, data []byte) (string, error) {
	kept, err := store.Attach(ctx, id, name, kind, bytes.NewReader(data), c.actor)
	if err != nil {
		return "", err
	}
	return succeeded(field{"task_id", id}, field{"attachment_id", kept.ID}, field{"size", kept.Size}), nil
}

// download fetches up to AttachmentLimit bytes from address within fetchLimit, checking SSRF rules on each redirect hop.
func download(ctx context.Context, cfg *config.Config, address string) ([]byte, string, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, fetchLimit, errSlow)
	defer cancel()
	client := web.Client(cfg, 0, false)
	defer client.CloseIdleConnections()
	current := address
	for range redirects + 1 {
		parsed, err := url.Parse(current)
		if err != nil {
			return nil, "", refused("kanban_attach_url: " + err.Error())
		}
		switch scheme := strings.ToLower(parsed.Scheme); {
		case scheme == "":
			return nil, "", refused("kanban_attach_url: missing URL scheme. Only http and https are allowed")
		case scheme != "http" && scheme != "https":
			return nil, "", refused(fmt.Sprintf("kanban_attach_url: unsupported URL scheme %s. Only http and https are allowed", scheme))
		case !web.SafeURL(cfg, current):
			return nil, "", refused("kanban_attach_url: URL blocked by SSRF protection (private/internal address): " + current)
		}
		data, served, next, err := hop(ctx, client, current)
		if err != nil {
			if _, blocked := errors.AsType[*web.BlockedError](err); blocked {
				return nil, "", refused("kanban_attach_url: URL blocked by SSRF protection (private/internal address): " + current)
			}
			if _, plain := errors.AsType[refused](err); plain {
				return nil, "", err
			}
			// Log only the host because the URL path or query may contain credentials.
			log.Warn().Str("host", parsed.Host).Err(err).Msg("Failed to download linked attachment for task")
			return nil, "", refused(fmt.Sprintf("kanban_attach_url: failed to fetch %s: %s", address, err.Error()))
		}
		if next == "" {
			return data, served, nil
		}
		current = next
	}
	return nil, "", refused("kanban_attach_url: too many redirects fetching " + address)
}

// hop performs a single HTTP GET request with per-read idle timeouts, returning either body bytes and MIME type or a redirect target.
func hop(ctx context.Context, client *http.Client, address string) ([]byte, string, string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var idle atomic.Bool
	watch := time.AfterFunc(hopIdle, func() {
		idle.Store(true)
		cancel()
	})
	defer watch.Stop()
	why := func(err error) error {
		switch {
		case idle.Load():
			return fmt.Errorf("the server sent no data for %d seconds", int(hopIdle.Seconds()))
		case errors.Is(context.Cause(ctx), errSlow):
			return errSlow
		}
		return unreached(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, "", "", refused("kanban_attach_url: " + err.Error())
	}
	request.Header.Set("User-Agent", "icebath-kanban/attach")
	request.Header.Set("Accept", "*/*")
	response, err := client.Do(request)
	if err != nil {
		if _, blocked := errors.AsType[*web.BlockedError](err); blocked {
			return nil, "", "", err
		}
		return nil, "", "", why(err)
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		if locations := response.Header.Values("Location"); len(locations) > 0 {
			location := strings.Join(locations, ", ")
			if strings.TrimSpace(location) == "" {
				return nil, "", "", refused("kanban_attach_url: redirect without Location header from " + address)
			}
			next, err := response.Request.URL.Parse(location)
			if err != nil {
				return nil, "", "", refused("kanban_attach_url: " + err.Error())
			}
			return nil, "", next.String(), nil
		}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		answer := "server returned HTTP " + cmp.Or(response.Status, fmt.Sprintf("%d %s", response.StatusCode,
			http.StatusText(response.StatusCode)))
		if response.StatusCode >= 300 && response.StatusCode <= 399 {
			answer += " without a Location header"
		}
		return nil, "", "", errors.New(answer)
	}
	// Reject oversized payloads early when Content-Length is provided.
	if response.ContentLength > board.AttachmentLimit {
		return nil, "", "", refused(fmt.Sprintf("kanban_attach_url: attachment exceeds %d MB limit", board.AttachmentLimit>>20))
	}
	served, _, _ := strings.Cut(strings.Join(response.Header.Values("Content-Type"), ", "), ";")
	var data []byte
	chunk := make([]byte, 1<<20)
	for {
		watch.Reset(hopIdle)
		n, err := response.Body.Read(chunk)
		if len(data)+n > board.AttachmentLimit {
			return nil, "", "", refused(fmt.Sprintf("kanban_attach_url: attachment exceeds %d MB limit", board.AttachmentLimit>>20))
		}
		data = append(data, chunk[:n]...)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", "", why(err)
		}
	}
	return data, strings.TrimSpace(served), "", nil
}

// unreached extracts a concise DNS, errno, or underlying transport error from a failed HTTP call.
func unreached(err error) error {
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return errors.New("host name " + dns.Name + " failed to resolve")
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errors.New(errno.Error())
	}
	if request, ok := errors.AsType[*url.Error](err); ok && request.Err != nil {
		return request.Err
	}
	return err
}

// attachments lists stored attachments for a task.
func (r registrant) attachments(ctx context.Context, c *call) (string, error) {
	id, err := c.task(noTask)
	if err != nil {
		return "", err
	}
	store, err := r.store(c)
	if err != nil {
		return "", err
	}
	if _, err := store.Task(ctx, id); err != nil {
		return "", absent(err, id)
	}
	kept, err := store.Attachments(ctx, id)
	if err != nil {
		return "", err
	}
	return succeeded(field{"task_id", id}, field{"attachments", files(kept)}), nil
}

// files formats stored attachments into ordered JSON output entries.
func files(kept []board.Attachment) []ordered {
	out := make([]ordered, len(kept))
	for i, attachment := range kept {
		out[i] = ordered{{"id", attachment.ID}, {"filename", attachment.Name}, {"content_type", strs.Nullable(attachment.Type)},
			{"size", attachment.Size}, {"uploaded_by", strs.Nullable(attachment.By)}, {"stored_path", attachment.Path},
			{"created_at", attachment.At.Unix()}}
	}
	return out
}

// Unwritable blocks direct writes to board SQLite files from other tool plugins.
func (r registrant) Unwritable(cfg *config.Config, path string) string {
	return r.guarded(cfg, path)
}

// Unreadable blocks direct reads of board SQLite files from other tool plugins.
func (r registrant) Unreadable(cfg *config.Config, path string) string {
	return r.guarded(cfg, path)
}

// guarded checks whether path resolves to a board's kanban.db (or WAL/SHM sidecar) directly under the boards root.
// Files of the same name inside task scratch workspaces are permitted.
func (r registrant) guarded(cfg *config.Config, path string) string {
	place := fsx.ExpandHome(strings.TrimSpace(path))
	if abs, err := filepath.Abs(place); err == nil {
		place = abs
	}
	// Resolve parent symlinks so not-yet-created WAL/SHM files are also caught.
	places := []string{place, fsx.Resolved(place)}
	var roots []string
	for _, root := range []string{filepath.Dir(r.boards.Folder(board.Default)), filepath.Join(board.Home(cfg), "boards")} {
		if abs, err := filepath.Abs(root); err == nil {
			root = abs
		}
		roots = append(roots, root)
		if resolved := fsx.Resolved(root); resolved != root {
			roots = append(roots, resolved)
		}
	}
	for _, candidate := range places {
		name := filepath.Base(candidate)
		if !slices.ContainsFunc(boardFiles, func(file string) bool { return strings.EqualFold(file, name) }) {
			continue
		}
		// Board databases live directly at boards/<slug>/kanban.db.
		above := filepath.Dir(filepath.Dir(candidate))
		for _, root := range roots {
			if strings.EqualFold(above, root) {
				return fmt.Sprintf("Access denied: %s is a task board file and can only be read through the kanban tools and /kanban.",
					path)
			}
		}
	}
	return ""
}
