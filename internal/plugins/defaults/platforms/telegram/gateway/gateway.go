package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/packages"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Telegram Bot API limits: UTF-16 message/caption lengths, callback alert length, short description length, buttons, and album size.
const (
	messageLimit     = 4096
	captionLimit     = 1024
	answerLimit      = 200
	shortDescription = 120
	buttonsMost      = 100
	albumMost        = 10
)

// Long-polling timeout and HTTP request slack.
const (
	pollSeconds = 50
	pollSlack   = 15 * time.Second
)

// settleWait bounds the getUpdates call that confirms the fetched updates before a restart.
const settleWait = 30 * time.Second

// API request timeouts for standard calls and file uploads.
const (
	callLimit   = 30 * time.Second
	uploadLimit = 5 * time.Minute
)

// albumWait bounds how long the bot waits for additional photos in a Telegram media group.
const albumWait = 1200 * time.Millisecond

// Split pastes: a text chunk of at least pasteFloor UTF-16 units is part of a long paste Telegram split, and waits at least pasteWait for
// its continuation.
const (
	pasteFloor = 4000
	pasteWait  = 2 * time.Second
)

// Maximum short flood-wait duration and retry count handled inline per API call.
const (
	floodWait  = 5
	floodTries = 3
)

// File size caps for official Bot API servers vs. self-hosted local Bot API servers.
const (
	fetchLimit      = 20 << 20
	sendLimit       = 50 << 20
	localSendLimit  = 2000 << 20
	localFetchLimit = 2000 << 20
)

// Identity refresh interval and max age for persisted update offsets.
const (
	refreshEvery = 5 * time.Minute
	offsetFor    = 6 * 24 * time.Hour
)

// updates lists the Bot API update types requested during polling or webhook setup.
var updates = []string{"message", "edited_message", "channel_post", "edited_channel_post", "callback_query", "stopped_message_generation",
	"business_connection", "business_message", "edited_business_message", "deleted_business_messages", "inline_query", "message_reaction"}

const hint = "You are on Telegram. Standard Markdown renders as rich text: bold, italic, strikethrough, inline code, code blocks, links, " +
	"and quotes are formatted, while tables render as plain text blocks, so prefer short lists over wide tables. Keep replies conversational, " +
	"and long messages are split automatically. To send a file, put MEDIA:/absolute/path on its own line: images send as photos, audio " +
	"plays inline (or as a voice note with [[audio_as_voice]]), and other files send as documents."

// Hosts holds the core services the Telegram connection uses beyond the gateway: speech for media probing and spoken mentions, and the
// provider, credential, model, session, and command registries behind the inline /model and choice pickers, and the terminal whose
// filtered environment gmail triage scripts run with. Any of them may be nil.
type Hosts struct {
	Speech      *speech.Speech
	Providers   *provider.Registry
	Credentials *credentials.Registry
	Models      *models.Registry
	Sessions    *sessions.Registry
	Slash       *slash.Registry
	Terminal    *terminal.Terminal
	// Packages finds the bash that runs gmail triage scripts on Windows.
	Packages *packages.Packages
}

// tokenShape is the form of a Telegram bot token: the bot's numeric ID, a colon, and a secret of at least 30 characters.
var tokenShape = regexp.MustCompile(`^\d+:[A-Za-z0-9_-]{30,}$`)

// Register adds the Telegram platform and its button actions to the gateway registry.
func Register(registry *gateway.Registry, hosts *Hosts) {
	if hosts == nil {
		hosts = &Hosts{}
	}
	registry.Register(triage{})
	registry.Register(gateway.Platform{
		Name:        telegramconfig.Name,
		IDFree:      true,
		Title:       "Telegram",
		About:       "Your Telegram bot",
		VoiceFormat: "ogg",
		Limit:       messageLimit,
		Measure:     markup.UTF16,
		Render:      render,
		Buttons:     true,
		MostButtons: buttonsMost,
		MostFiles:   albumMost,
		MostParts:   splitMost,
		Hint:        hint,
		HintOf: func(cfg *config.Config) string {
			if cfg.GetBool(telegramconfig.Rich) {
				return hint + " " + richHint
			}
			return hint
		},
		Access: telegramconfig.Shape,
		// A malformed token counts as missing, so setup shows the app as incomplete instead of a connection that keeps failing.
		Ready: func(cfg *config.Config) bool {
			return tokenShape.MatchString(strings.TrimSpace(cfg.GetString(telegramconfig.Token)))
		},
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, hosts)
		},
		SharedThreads: true,
	})
}

// bot manages a profile's Telegram Bot API connection.
type bot struct {
	link *gateway.Link
	// base and files embed the bot token, and token is scrubbed from all returned errors.
	base, files, token string
	client             *http.Client
	id                 int64
	// local is true when talking to a self-hosted Bot API server.
	local  bool
	speech *speech.Speech
	hosts  *Hosts

	topics *topics
	riches *sayings

	// Latched when the Bot API server rejects rich message methods so they are not retried.
	plain, plainDrafts atomic.Bool

	mu             sync.Mutex
	username, name string
	threaded       bool
	// Pending batched media/paste messages and aliased joined message IDs (receive.go).
	held    map[string]*held
	joined  map[string]string
	joining []string
	// Newly created direct-chat topics and lobby reminder timestamps (topics.go).
	opened   map[string]opening
	reminded map[string]time.Time
	// Business connection reply permissions keyed by business_connection_id.
	answering map[string]bool
	// Per-chat rate pacing and typing backoff state (pace.go, send.go).
	turns   map[string]*turn
	rests   map[string]time.Time
	retyped map[string]time.Time
	// Slash-command menu state and sanitized-to-original command name mapping (menu.go).
	commands []gateway.Command
	menu     []listing
	spelled  map[string]string
	forums   map[int64]bool
	// Old group chat IDs mapped to their migrated supergroup chat IDs.
	moved map[string]string
	// Short callback tokens mapped to full button payload data (exceeding Telegram's 64-byte limit).
	carried  map[string]string
	carrying []string
	// Callback query metadata keyed by token for long acknowledgement replies (send.go).
	presses map[string]pressed
	// Parts of long replies already delivered, keyed by delivery, so a retry sends only the rest (parts.go).
	resumes map[string]*resumed
	// Buttons of posted cards, binding each press to the message that carries its button (cards.go).
	cards *cards
	// Live location shares and the position of the last refresh that became input (location.go).
	shares  map[string]share
	sharing []string
	// Open /model and choice pickers keyed by chat and message (picker.go).
	pickers map[string]*picker
	// Pending one-time code cards for the browser vault (vault.go).
	codes *codes
	// arrivals numbers held inbound messages so they are redispatched in arrival order (held.go).
	arrivals int64
	// keeping serializes reading and rewriting the file of held inbound messages (held.go).
	keeping sync.Mutex
	// ready is closed once connect has redispatched held messages, so a webhook update never overtakes them.
	ready chan struct{}
	// checked is when an out-of-band identity recheck last ran (addressing.go).
	checked time.Time
	// Whether incoming messages need a reply, keyed by chat and message, oldest first (addressing.go).
	expects   map[string]bool
	expecting []string
	stop      context.CancelFunc
	// done is closed once the current poll returned, or at connect for a webhook. Guarded by mu, since a poll stopped for a restart
	// cutover is started again when the restart does not go ahead.
	done   chan struct{}
	hooks  bool
	secret string
	// running is the context of the connection, which a resumed poll runs under.
	running context.Context
	// pollStop stops the current poll alone, offset is the next update ID it fetches, settled is set while a restart cutover holds the
	// poll stopped, and quit is set once the poll ended for good (token revoked or taken over). All guarded by mu.
	pollStop context.CancelFunc
	offset   int64
	settled  bool
	quit     bool
}

// answer is the JSON envelope returned by Telegram Bot API calls.
type answer struct {
	OK          bool            `json:"ok"`
	Result      json.RawMessage `json:"result"`
	Description string          `json:"description"`
	Code        int             `json:"error_code"`
	Parameters  struct {
		RetryAfter int   `json:"retry_after"`
		Migrated   int64 `json:"migrate_to_chat_id"`
	} `json:"parameters"`
}

// failure represents an error response from the Telegram Bot API.
type failure struct {
	Method      string
	Code        int
	Description string
	RetryAfter  int
	Migrated    int64
}

// Error formats the Bot API method name and error description.
func (f *failure) Error() string {
	return fmt.Sprintf("Telegram refused %s: %s", f.Method, strs.Sentence(strs.Filled(f.Description, strconv.Itoa(f.Code))))
}

// final reports whether retrying the failed Bot API call will not succeed.
func (f *failure) final() bool {
	said := strings.ToLower(f.Description)
	switch {
	case f.Code == http.StatusForbidden, f.Code == http.StatusRequestEntityTooLarge:
		return true
	case f.Code == http.StatusBadRequest:
		for _, gone := range []string{"chat not found", "user not found", "bot was blocked", "user is deactivated", "have no rights",
			"not enough rights", "peer_id_invalid", "chat_write_forbidden", "topic_closed", "topic_deleted", "message thread not found",
			"file is too big", "wrong file identifier", "failed to get http url content", "wrong type of the web page content",
			"wrong remote file", "reaction_invalid"} {
			if strings.Contains(said, gone) {
				return true
			}
		}
	}
	return false
}

// gone reports whether the failure proves the bot lost the whole chat for good: it was blocked or removed, the user is deactivated, it
// may not post there, or the chat does not exist. A missing topic, thread or message leaves the chat itself reachable.
func (f *failure) gone() bool {
	said := strings.ToLower(f.Description)
	has := func(marks ...string) bool {
		return slices.ContainsFunc(marks, func(mark string) bool { return strings.Contains(said, mark) })
	}
	switch {
	case f.Code == http.StatusForbidden:
		return true
	case f.Code != http.StatusBadRequest:
		return false
	case has("bot was blocked", "blocked by the user", "user is deactivated", "not enough rights", "have no rights", "not a member",
		"forbidden"):
		return true
	}
	return has("chat not found") && !has("message to edit not found", "message to reply not found", "thread not found", "topic_deleted",
		"message_id_invalid")
}

// topicless reports whether the failure indicates a deleted or missing forum topic.
func (f *failure) topicless() bool {
	said := strings.ToLower(f.Description)
	return f.Code == http.StatusBadRequest && (strings.Contains(said, "message thread not found") || strings.Contains(said, "topic_deleted"))
}

// call invokes a Telegram Bot API JSON method and decodes its result into out.
func (b *bot) call(ctx context.Context, method string, params, out any) error {
	return b.do(ctx, method, callLimit, func(ctx context.Context, into *answer) error {
		return wire.JSON(ctx, b.client, http.MethodPost, b.base+"/"+method, nil, params, into)
	}, out)
}

// enclosure pairs a multipart form field definition with a factory to reopen the file across retries.
type enclosure struct {
	part wire.Part
	open func() (io.ReadCloser, error)
}

// upload invokes a Bot API method using multipart/form-data file uploads.
func (b *bot) upload(ctx context.Context, method string, fields map[string]string, files []enclosure, out any) error {
	return b.do(ctx, method, uploadLimit, func(ctx context.Context, into *answer) error {
		parts := make([]wire.Part, 0, len(files))
		for _, file := range files {
			body, err := file.open()
			if err != nil {
				return &unread{err: err}
			}
			defer body.Close()
			part := file.part
			part.Body = uploading{body}
			parts = append(parts, part)
		}
		return wire.Form(ctx, b.client, b.base+"/"+method, nil, fields, parts, into)
	}, out)
}

// unread wraps local file open/read errors during upload so they are not reported as Telegram network errors.
type unread struct {
	err error
}

func (u *unread) Error() string { return u.err.Error() }

func (u *unread) Unwrap() error { return u.err }

// uploading wraps an upload io.Reader to tag non-EOF read errors as *unread.
type uploading struct {
	io.Reader
}

// Read delegates to the underlying reader while preserving io.EOF by identity for io.Copy.
func (r uploading) Read(into []byte) (int, error) {
	n, err := r.Reader.Read(into)
	if err != nil && err != io.EOF {
		err = &unread{err: err}
	}
	return n, err
}

// do executes a Bot API call within limit, handling short inline flood waits and scrubbing the bot token from all errors.
func (b *bot) do(ctx context.Context, method string, limit time.Duration, send func(ctx context.Context, into *answer) error, out any) error {
	for try := 0; ; try++ {
		bounded, cancel := context.WithTimeout(ctx, limit)
		var got answer
		err := send(bounded, &got)
		cancel()
		// Telegram returns JSON error details even on non-2xx HTTP statuses.
		if failed, ok := errors.AsType[*wire.Error](err); ok && json.Unmarshal([]byte(failed.Body), &got) == nil && got.Description != "" {
			err = nil
		}
		if _, local := errors.AsType[*unread](err); local {
			return scrub(err, b.token)
		}
		if err != nil {
			return fmt.Errorf("Telegram could not be reached for %s: %w", method, scrub(redirected(err, b.base), b.token))
		}
		if got.OK {
			if out == nil || len(got.Result) == 0 {
				return nil
			}
			if err := json.Unmarshal(got.Result, out); err != nil {
				return fmt.Errorf("Telegram returned an unreadable result for %s: %w", method, scrub(err, b.token))
			}
			return nil
		}
		refused := &failure{Method: method, Code: got.Code, Description: got.Description, RetryAfter: got.Parameters.RetryAfter,
			Migrated: got.Parameters.Migrated}
		if refused.Code == http.StatusTooManyRequests && refused.RetryAfter > 0 && refused.RetryAfter <= floodWait && try < floodTries {
			wait := time.Duration(refused.RetryAfter)*time.Second + time.Second
			// Return the rate-limit error immediately if waiting would exceed the caller's deadline.
			if deadline, set := ctx.Deadline(); !set || time.Until(deadline) > wait {
				if !wire.Sleep(ctx, wait) {
					return ctx.Err()
				}
				continue
			}
		}
		// Scrub in case a proxy or server echoes the request path containing the bot token.
		return scrub(refused, b.token)
	}
}

// later wraps a 429 failure in *gateway.Later so the host retries after the requested RetryAfter delay.
func later(err error) error {
	if refused, ok := errors.AsType[*failure](err); ok && refused.Code == http.StatusTooManyRequests && refused.RetryAfter > 0 {
		return &gateway.Later{Err: err, Until: time.Now().Add(time.Duration(refused.RetryAfter) * time.Second)}
	}
	return err
}

// caller returns an HTTP client for Bot API requests that disables redirects so the token in the path is never leaked.
func caller(env httpx.Env, ways *paths) *http.Client {
	transport := httpx.Transport(env)
	if ways != nil {
		transport = transport.Clone()
		transport.DialContext = ways.dial(transport.DialContext)
	}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// redirected formats a 3xx Bot API response into an actionable error showing only scheme, host, and port.
func redirected(err error, base string) error {
	failed, ok := errors.AsType[*wire.Error](err)
	if !ok || failed.Status/100 != 3 {
		return err
	}
	where := "another address"
	if location := failed.Header.Get("Location"); location != "" {
		if from, parsed := url.Parse(base); parsed == nil {
			if to, parsed := from.Parse(location); parsed == nil && to.Host != "" {
				where = to.Scheme + "://" + to.Host
			}
		}
	}
	return fmt.Errorf("the Bot API server redirected the request to %s with status %d. Redirects are never followed because the bot token "+
		"is in the URL. Set Address in /settings telegram to the redirect target.", where, failed.Status)
}

// secretLeast is the minimum secret length after ':' required to scrub only the secret while preserving the public bot ID.
const secretLeast = 8

// scrub removes the bot token (and its URL-escaped variants) from error URLs, bodies, descriptions, and paths while preserving error types.
func scrub(err error, token string) error {
	if err == nil || token == "" {
		return err
	}
	secret := token
	if _, after, ok := strings.Cut(token, ":"); ok && len(after) >= secretLeast {
		secret = after
	}
	hide := strings.NewReplacer(secret, "...", (&url.URL{Path: secret}).EscapedPath(), "...", url.PathEscape(secret), "...",
		url.QueryEscape(secret), "...")
	if failed, ok := errors.AsType[*url.Error](err); ok {
		failed.URL = hide.Replace(failed.URL)
	}
	if failed, ok := errors.AsType[*wire.Error](err); ok {
		failed.Body = hide.Replace(failed.Body)
	}
	if failed, ok := errors.AsType[*failure](err); ok {
		failed.Description = hide.Replace(failed.Description)
	}
	if failed, ok := errors.AsType[*fs.PathError](err); ok {
		failed.Path = hide.Replace(failed.Path)
	}
	if shown := err.Error(); hide.Replace(shown) != shown {
		return &cloaked{text: hide.Replace(shown), cause: err}
	}
	return err
}

// cloaked wraps an error with a pre-formatted message that contained the bot token, preserving its unwrap chain.
type cloaked struct {
	text  string
	cause error
}

// Error returns the token-scrubbed error string.
func (c *cloaked) Error() string { return c.text }

// Unwrap returns the underlying error.
func (c *cloaked) Unwrap() error { return c.cause }

// connect authenticates the Telegram bot and starts either webhook serving or long polling.
func connect(ctx context.Context, link *gateway.Link, hosts *Hosts) (gateway.Connection, error) {
	token := strings.TrimSpace(link.Config.GetString(telegramconfig.Token))
	base, files := addresses(link.Config.GetString(telegramconfig.BaseURL), link.Config.GetString(telegramconfig.FileURL), token)
	own := telegrams(base)
	discover := link.Config.GetBool(telegramconfig.Discover)
	// Reuse the Telegram proxy and fallback IP routes across both API calls and webhooks.
	env, ways := reach(link.Config, link.Env(), base, link.Log())
	b := &bot{link: link, base: base, files: files, token: token, client: caller(env, ways), local: !own, speech: hosts.Speech, hosts: hosts,
		held: map[string]*held{}, joined: map[string]string{}, opened: map[string]opening{}, reminded: map[string]time.Time{},
		answering: map[string]bool{}, turns: map[string]*turn{}, rests: map[string]time.Time{}, retyped: map[string]time.Time{},
		spelled: map[string]string{}, forums: map[int64]bool{}, moved: map[string]string{}, carried: map[string]string{},
		resumes: map[string]*resumed{}, cards: &cards{}, shares: map[string]share{}, pickers: map[string]*picker{}, codes: &codes{},
		done: make(chan struct{}), ready: make(chan struct{}), topics: book(ctx, link), riches: recall(filepath.Join(link.Folder(), "rich.json"))}
	// Webhook updates wait until held messages are redispatched, and never wait past connect, which closes ready on every path.
	defer close(b.ready)
	id, err := b.who(ctx)
	if err != nil {
		if refused, ok := errors.AsType[*failure](err); ok && (refused.Code == http.StatusUnauthorized || refused.Code == http.StatusNotFound) {
			return nil, errors.New("Telegram rejected the bot token. Copy it again from @BotFather into Token in /settings telegram.")
		}
		// Offer DNS-over-HTTPS fallback discovery when api.telegram.org is unreachable.
		if _, answered := errors.AsType[*failure](err); !answered && own && !discover && ctx.Err() == nil {
			link.Offers(gateway.Remedy{Key: telegramconfig.Discover, State: "Can't reach Telegram",
				Ask: "Telegram does not answer from this network. Ask Google and Cloudflare for its addresses, and connect again?"})
		}
		return nil, later(err)
	}
	b.id = id
	running, stop := context.WithCancel(link.Context())
	b.stop, b.running = stop, running
	drop := link.Config.GetBool(telegramconfig.DropPending)
	// Inbound messages a previous connection held when it closed are older than any update fetched from here on, so they are redispatched
	// once nothing can fail the connection any more and before the first new update is taken.
	if hook := strings.TrimSpace(link.Config.GetString(telegramconfig.WebhookURL)); hook != "" {
		if err := b.hooked(ctx, hook, drop); err != nil {
			stop()
			return nil, later(err)
		}
		close(b.done)
		b.redispatch()
	} else {
		// Polling requires clearing any previously registered webhook.
		if err := b.call(ctx, "deleteWebhook", map[string]any{"drop_pending_updates": drop}, nil); err != nil {
			stop()
			return nil, later(err)
		}
		b.redispatch()
		b.polling()
	}
	go b.refresh(running)
	// Create configured topics asynchronously because topic creation can be slow.
	go b.keepTopics(running)
	b.status(ctx, true)
	return b, nil
}

// status updates the bot's short description to indicate online/offline state when enabled.
func (b *bot) status(ctx context.Context, online bool) {
	cfg := b.link.Config
	if !cfg.GetBool(telegramconfig.Status) {
		return
	}
	said := cfg.GetString(telegramconfig.StatusOffline)
	if online {
		said = cfg.GetString(telegramconfig.StatusOnline)
	}
	// Truncate to Telegram's 120-character short description limit.
	if err := b.call(ctx, "setMyShortDescription", map[string]any{"short_description": strs.Fit(strs.Line(said), shortDescription, "...")},
		nil); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to update bot short description")
	}
}

// who queries getMe to refresh the bot's username, display name, and direct-chat topic capability.
func (b *bot) who(ctx context.Context) (int64, error) {
	var me struct {
		ID        int64  `json:"id"`
		Username  string `json:"username"`
		FirstName string `json:"first_name"`
		Topics    bool   `json:"has_topics_enabled"`
	}
	if err := b.call(ctx, "getMe", nil, &me); err != nil {
		return 0, err
	}
	b.mu.Lock()
	b.username, b.name, b.threaded = me.Username, me.FirstName, me.Topics
	b.mu.Unlock()
	return me.ID, nil
}

// refresh periodically polls getMe so username changes made in @BotFather are picked up.
func (b *bot) refresh(ctx context.Context) {
	tick := time.NewTicker(refreshEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if _, err := b.who(ctx); err != nil && ctx.Err() == nil {
			b.link.Log().Debug().Err(err).Msg("Failed to refresh bot profile")
		}
	}
}

// handle returns the bot's current Telegram username without a leading '@'.
func (b *bot) handle() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.username
}

// offsetPath returns the file storing the last processed update offset for this bot ID.
func (b *bot) offsetPath() string {
	return filepath.Join(b.link.Folder(), "offset-"+strconv.FormatInt(b.id, 10))
}

// polling starts a long poll of getUpdates under the connection's context, one that a restart cutover can stop on its own. A poll
// started before is stopped, and the new one starts only once it returned, so two polls never ask Telegram at once, which it refuses
// with a conflict. done then closes once both returned.
func (b *bot) polling() {
	polled, stop := context.WithCancel(b.running)
	done := make(chan struct{})
	b.mu.Lock()
	previous, ending := b.done, b.pollStop
	b.pollStop, b.done = stop, done
	b.mu.Unlock()
	if ending == nil {
		go b.poll(polled, done)
		return
	}
	ending()
	go func() {
		<-previous
		b.poll(polled, done)
	}()
}

// poll long-polls Telegram getUpdates until ctx is canceled or the token is revoked or conflicted, and closes done when it returns.
func (b *bot) poll(ctx context.Context, done chan struct{}) {
	defer close(done)
	b.mu.Lock()
	offset := b.offset
	b.mu.Unlock()
	if offset == 0 {
		if info, err := os.Stat(b.offsetPath()); err == nil && time.Since(info.ModTime()) < offsetFor {
			if data, err := os.ReadFile(b.offsetPath()); err == nil {
				offset, _ = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
			}
		}
	}
	failed := 0
	for ctx.Err() == nil {
		var batch []update
		err := b.do(ctx, "getUpdates", pollSeconds*time.Second+pollSlack, func(ctx context.Context, into *answer) error {
			return wire.JSON(ctx, b.client, http.MethodPost, b.base+"/getUpdates", nil,
				map[string]any{"offset": offset, "timeout": pollSeconds, "allowed_updates": updates}, into)
		}, &batch)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if refused, ok := errors.AsType[*failure](err); ok {
				switch refused.Code {
				case http.StatusUnauthorized:
					b.quitPolling()
					b.link.Lost(errors.New("Telegram revoked the bot token. Copy a new token from @BotFather into Token in /settings telegram."))
					return
				case http.StatusConflict:
					b.quitPolling()
					// Usually icebath's own earlier long poll, which Telegram ends by itself; the gateway waits it out before giving up.
					b.link.Lost(gateway.Contend(errors.New("Another client is already polling Telegram for this bot token. Stop it or " +
						"configure a separate bot token.")))
					return
				}
			}
			failed++
			b.link.Log().Warn().Err(err).Msg("Failed to poll Telegram updates")
			// Honor Telegram's retry_after when it exceeds exponential backoff.
			wait := wire.Backoff(failed, time.Minute)
			if refused, ok := errors.AsType[*failure](err); ok && refused.Code == http.StatusTooManyRequests {
				wait = max(wait, time.Duration(refused.RetryAfter)*time.Second)
			}
			if !wire.Sleep(ctx, wait) {
				return
			}
			continue
		}
		failed = 0
		for _, u := range batch {
			if u.ID >= offset {
				offset = u.ID + 1
			}
			b.took(u)
		}
		if len(batch) > 0 {
			b.mu.Lock()
			b.offset = offset
			b.mu.Unlock()
			fsx.Write(b.offsetPath(), []byte(strconv.FormatInt(offset, 10)), 0o600)
		}
	}
}

// quitPolling records that the poll ends for good, so a restart cutover that does not go ahead starts no new one.
func (b *bot) quitPolling() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.quit = true
}

// SettleInput stops the getUpdates poll for a restart cutover, confirms the offset of the updates fetched so far with one getUpdates
// call, so the next server neither loses nor fetches them again, and hands the messages still batched to their sessions. A poll request
// cut short leaves its updates unconfirmed, and Telegram delivers them to the next poll. A webhook connection only hands over its batches,
// since Telegram delivers an unanswered webhook update again.
func (b *bot) SettleInput(ctx context.Context) error {
	if b.hooks {
		b.flush()
		return nil
	}
	b.mu.Lock()
	stop, done, settled := b.pollStop, b.done, b.settled
	b.settled = true
	b.mu.Unlock()
	if !settled && stop != nil {
		stop()
	}
	select {
	case <-done:
	case <-ctx.Done():
		// The stopped poll may still be returning: the resumed one waits for it.
		b.ResumeInput(context.WithoutCancel(ctx))
		return ctx.Err()
	}
	b.mu.Lock()
	offset := b.offset
	b.mu.Unlock()
	if offset > 0 {
		// The returned update, if any, is not confirmed by this call and stays with Telegram for the next poll.
		var ignored []update
		if err := b.do(ctx, "getUpdates", settleWait, func(ctx context.Context, into *answer) error {
			return wire.JSON(ctx, b.client, http.MethodPost, b.base+"/getUpdates", nil,
				map[string]any{"offset": offset, "limit": 1, "timeout": 0, "allowed_updates": updates}, into)
		}, &ignored); err != nil {
			b.ResumeInput(context.WithoutCancel(ctx))
			return fmt.Errorf("Telegram did not confirm the updates fetched before the restart: %w", err)
		}
	}
	b.flush()
	return nil
}

// ResumeInput starts the getUpdates poll again after a restart cutover that did not go ahead. Updates that arrived meanwhile are still
// waiting with Telegram, so none is lost.
func (b *bot) ResumeInput(context.Context) error {
	b.mu.Lock()
	settled, quit := b.settled, b.quit
	b.settled = false
	b.mu.Unlock()
	switch {
	case !settled, b.hooks, quit:
		return nil
	case b.running.Err() != nil:
		return errors.New("The Telegram connection closed while its input was settled for a restart, so polling was not resumed.")
	}
	b.polling()
	return nil
}

// hooked starts the local webhook listener and registers the webhook URL and secret token with Telegram.
func (b *bot) hooked(ctx context.Context, hook string, drop bool) error {
	b.secret, b.hooks = strs.Filled(b.link.Config.GetString(telegramconfig.WebhookSecret), strs.Random(16)), true
	path := "/"
	if parsed, err := url.Parse(hook); err == nil && parsed.Path != "" {
		path = parsed.Path
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, b.Posted)
	if _, err := b.link.Serve(b.link.Config.GetString(telegramconfig.WebhookListen), b.link.Written(telegramconfig.WebhookListen),
		mux); err != nil {
		return err
	}
	params := map[string]any{"url": hook, "allowed_updates": updates, "secret_token": b.secret, "drop_pending_updates": drop}
	if err := b.call(ctx, "setWebhook", params, nil); err != nil {
		return err
	}
	b.link.Served(hook)
	return nil
}

// Posted handles an incoming Telegram webhook update after verifying the secret token header.
func (b *bot) Posted(w http.ResponseWriter, r *http.Request) {
	if !b.hooks {
		http.Error(w, "This bot uses long polling and does not accept webhook requests.", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed.", http.StatusMethodNotAllowed)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Telegram-Bot-Api-Secret-Token")), []byte(b.secret)) != 1 {
		http.Error(w, "Invalid webhook secret.", http.StatusForbidden)
		return
	}
	var u update
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&u); err != nil {
		http.Error(w, "Invalid Telegram update payload.", http.StatusBadRequest)
		return
	}
	select {
	case <-b.ready:
	case <-r.Context().Done():
		// Telegram delivers an unanswered update again, so nothing is lost.
		return
	}
	b.took(u)
	w.WriteHeader(http.StatusOK)
}

// Identity returns the bot's Telegram identity.
func (b *bot) Identity() gateway.Person {
	b.mu.Lock()
	defer b.mu.Unlock()
	return gateway.Person{ID: strconv.FormatInt(b.id, 10), Name: b.name, Aliases: []string{"@" + b.username}, Bot: true}
}

// Close stops polling first, so no update is acknowledged after the buffers drain, then dispatches or holds buffered messages, updates
// offline status, and leaves webhooks registered.
func (b *bot) Close() error {
	if b.stop != nil {
		b.stop()
	}
	b.mu.Lock()
	done := b.done
	b.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	b.flush()
	leaving, cancel := context.WithTimeout(context.WithoutCancel(b.link.Context()), 5*time.Second)
	b.status(leaving, false)
	cancel()
	return nil
}
