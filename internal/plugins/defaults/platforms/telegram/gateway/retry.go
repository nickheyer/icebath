package gateway

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// sameRequest is how many times one media upload is tried while each failure proves nothing was posted.
const sameRequest = 3

// fetchDelays are the waits before each further attempt of one inbound file fetch, a pure read that is always safe to replay.
var fetchDelays = []time.Duration{2 * time.Second, 5 * time.Second}

// Send failure kinds: Telegram refused the request, the request never left, Telegram answered with its own server error, or the request
// left and no readable answer came back.
const (
	sendRefused = iota
	sendUnsent
	sendServer
	sendLost
)

// unconfirmed is an upload whose request left without a readable answer: it may already be in the chat, so it is never resent in any
// shape.
type unconfirmed struct {
	err error
}

func (u *unconfirmed) Error() string { return u.err.Error() }

func (u *unconfirmed) Unwrap() error { return u.err }

// sendKind classifies a failed send for resending: a dial, DNS, or proxy connection failure never left; Telegram's own 5xx JSON answer
// posted nothing; a timeout, a reset after the write, a 504, or a 5xx page that is not Telegram's JSON may already be in the chat.
func sendKind(err error) int {
	if refused, ok := errors.AsType[*failure](err); ok {
		switch {
		case refused.Code == http.StatusGatewayTimeout:
			return sendLost
		case refused.Code >= http.StatusInternalServerError:
			return sendServer
		}
		return sendRefused
	}
	if _, local := errors.AsType[*unread](err); local || errors.Is(err, context.Canceled) {
		return sendRefused
	}
	if _, resolving := errors.AsType[*net.DNSError](err); resolving {
		return sendUnsent
	}
	if dialing, ok := errors.AsType[*net.OpError](err); ok && (dialing.Op == "dial" || dialing.Op == "proxyconnect") {
		return sendUnsent
	}
	return sendLost
}

// retrying runs one media upload, repeating the same request up to sameRequest times while the failure proves Telegram posted nothing,
// and marks a failure after the request left as unconfirmed so no caller resends it or falls back to another shape.
func (b *bot) retrying(ctx context.Context, what string, send func() error) error {
	for attempt := 0; ; attempt++ {
		err := send()
		if err == nil {
			return nil
		}
		kind := sendKind(err)
		if kind == sendLost {
			return &unconfirmed{err: err}
		}
		if attempt >= sameRequest-1 || kind != sendUnsent && kind != sendServer {
			return err
		}
		wait := time.Duration(1<<attempt) * time.Second
		b.link.Log().Warn().Err(err).Str("method", what).Int("attempt", attempt+1).Str("again", wait.String()).
			Msg("Telegram upload was not sent; retrying")
		if !wire.Sleep(ctx, wait) {
			return ctx.Err()
		}
	}
}

// fetchAgain reports whether an inbound file fetch failure is worth replaying: a transport failure or a server error, never a Bot API
// refusal or an oversized file.
func fetchAgain(err error) bool {
	if _, refused := errors.AsType[*gateway.Refusal](err); refused {
		return false
	}
	if refused, ok := errors.AsType[*failure](err); ok {
		return refused.Code == http.StatusTooManyRequests || refused.Code >= http.StatusInternalServerError
	}
	if status, ok := errors.AsType[*gateway.StatusError](err); ok {
		return status.Code == http.StatusTooManyRequests || status.Code >= http.StatusInternalServerError
	}
	return !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)
}

// tokenSegment matches a bot token as a path segment: a self-hosted Bot API server stores every file under <dir>/<token>/<kind>/.
var tokenSegment = regexp.MustCompile(`^\d+:[A-Za-z0-9_-]+$`)

// mounted returns the copy of a self-hosted Bot API server's file under root (Server file folder), where the server's storage is mounted
// on this host: the part of the reported path after the token segment is looked up as root/<token>/<rest>, then root/<rest>. A path
// with .. never escapes root.
func mounted(reported, root string) (string, bool) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", false
	}
	raw := reported
	if parsed, err := url.Parse(reported); err == nil && parsed.Path != "" {
		raw = parsed.Path
	}
	if unescaped, err := url.PathUnescape(raw); err == nil {
		raw = unescaped
	}
	parts := strings.FieldsFunc(strings.ReplaceAll(raw, `\`, "/"), func(r rune) bool { return r == '/' })
	at := slices.IndexFunc(parts, tokenSegment.MatchString)
	if at < 0 || at == len(parts)-1 || slices.Contains(parts, "..") {
		return "", false
	}
	root = fsx.ExpandHome(root)
	rest := filepath.Join(parts[at+1:]...)
	for _, candidate := range []string{filepath.Join(root, parts[at], rest), filepath.Join(root, rest)} {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, true
		}
	}
	return "", false
}

// localRoot returns the configured Server file folder.
func (b *bot) localRoot() string {
	return b.link.Config.GetString(telegramconfig.LocalRoot)
}
