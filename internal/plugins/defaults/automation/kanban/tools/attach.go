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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/board"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most redirects a download of kanban_attach_url follows, the longest a hop of it may go with the server sending nothing, and the longest
// the whole download may take, so a server that sends a little now and then never holds the call for good
const (
	redirects  = 5
	hopIdle    = 30 * time.Second
	fetchLimit = 10 * time.Minute
)

// Why a download that went on past fetchLimit was stopped
var errSlow = fmt.Errorf("the download took longer than %d minutes", int(fetchLimit.Minutes()))

// Names of a board's file and of the two files beside it that SQLite keeps while it is open
var boardFiles = []string{"kanban.db", "kanban.db-wal", "kanban.db-shm"}

// Keeps the bytes a call hands over inline, as base64, as an attachment of the task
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
		log.Debug().Str("task", id).Err(err).Msg("The content of an attachment is not base64")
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

// Bytes of base64 text written loosely: either alphabet, space anywhere, padding left out, in excess or closing a quantum so texts joined
// end to end read as one. Text that holds more than AttachmentLimit is refused before it is decoded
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

// Downloads the file a link serves and keeps it as an attachment of the task, under the name given, otherwise the title, otherwise the last
// part of the link's path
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
	// A task that is not on the board is told before the download, which may take long, rather than after it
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

// Keeps the bytes as an attachment of the task on the board, the caller's profile its uploader
func keep(ctx context.Context, c *call, store *board.Store, id, name, kind string, data []byte) (string, error) {
	kept, err := store.Attach(ctx, id, name, kind, bytes.NewReader(data), c.actor)
	if err != nil {
		return "", err
	}
	return succeeded(field{"task_id", id}, field{"attachment_id", kept.ID}, field{"size", kept.Size}), nil
}

// The file the link serves and the type the server gives it, at most AttachmentLimit within fetchLimit: redirects followed by hand, the
// address of each hop checked against private and internal addresses first, every connection checked again as it is made. A refusal the
// model reads for anything that stops it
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
			return nil, "", refused("kanban_attach_url: the URL has no scheme, and only http/https are allowed")
		case scheme != "http" && scheme != "https":
			return nil, "", refused(fmt.Sprintf("kanban_attach_url: unsupported URL scheme %s, only http/https are allowed", scheme))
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
			// The host alone is logged, as the rest of a link may carry a key
			log.Warn().Str("host", parsed.Host).Err(err).Msg("A linked file could not be downloaded for a task")
			return nil, "", refused(fmt.Sprintf("kanban_attach_url: failed to fetch %s: %s", address, err.Error()))
		}
		if next == "" {
			return data, served, nil
		}
		current = next
	}
	return nil, "", refused("kanban_attach_url: too many redirects fetching " + address)
}

// One request of a download: the body and the type the server gives it, or the address a redirect points at. Each phase may go 30 seconds
// with the server sending nothing. An error that is no refusal says in plain words why the hop failed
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
			return fmt.Errorf("the server sent nothing for %d seconds", int(hopIdle.Seconds()))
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
		answer := "the server answered " + cmp.Or(response.Status, fmt.Sprintf("%d %s", response.StatusCode,
			http.StatusText(response.StatusCode)))
		if response.StatusCode >= 300 && response.StatusCode <= 399 {
			answer += " without a Location header"
		}
		return nil, "", "", errors.New(answer)
	}
	// A body the server says is larger than an attachment holds is refused before any of it is read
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

// Why a hop could not reach the server or read its answer, in plain words: a name that does not resolve, what the system said, otherwise
// the error itself
func unreached(err error) error {
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return errors.New("the host name " + dns.Name + " does not resolve")
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errors.New(errno.Error())
	}
	if request, ok := errors.AsType[*url.Error](err); ok && request.Err != nil {
		return request.Err
	}
	return err
}

// The files kept with a task, each as kanban_attachments lists it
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

// Attachments as a result lists them
func files(kept []board.Attachment) []ordered {
	out := make([]ordered, len(kept))
	for i, attachment := range kept {
		out[i] = ordered{{"id", attachment.ID}, {"filename", attachment.Name}, {"content_type", strs.Nullable(attachment.Type)},
			{"size", attachment.Size}, {"uploaded_by", strs.Nullable(attachment.By)}, {"stored_path", attachment.Path},
			{"created_at", attachment.At.Unix()}}
	}
	return out
}

// Refusal of a write to a board's file by a tool of another plugin, which only the kanban tools and /kanban change
func (r registrant) Unwritable(cfg *config.Config, path string) string {
	return r.guarded(cfg, path)
}

// Refusal of a read of a board's file by a tool of another plugin, which only the kanban tools and /kanban read
func (r registrant) Unreadable(cfg *config.Config, path string) string {
	return r.guarded(cfg, path)
}

// Refusal of a path that is the file of a board, or one of the two SQLite keeps beside it, in the folder of a board under the folder of
// the boards in use or the one the settings name, links followed and names compared as a file system that ignores case compares them;
// empty for any other path, such as a file of that name a worker makes in its workspace, which lies in the board's folder too
func (r registrant) guarded(cfg *config.Config, path string) string {
	place := fsx.ExpandHome(strings.TrimSpace(path))
	if abs, err := filepath.Abs(place); err == nil {
		place = abs
	}
	// A file SQLite has not made yet, such as its log while the board is closed, is reached through the links of its folder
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
		// The file of a board lies right in the board's folder, boards/<slug>/kanban.db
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
