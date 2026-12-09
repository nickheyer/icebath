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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	telegramconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Telegram's documented Bot API limits: 4,096 characters in a message and 1,024 in a caption, counted in UTF-16 units, 200 characters in
// a callback query answer, 120 in the bot's short description, 100 buttons under one message and 10 pictures in one album. The host
// splits a longer reply into several messages.
const (
	messageLimit     = 4096
	captionLimit     = 1024
	answerLimit      = 200
	shortDescription = 120
	buttonsMost      = 100
	albumMost        = 10
)

// Telegram keeps a request for new messages open for pollSeconds, and the request may take pollSlack longer than that
const (
	pollSeconds = 50
	pollSlack   = 15 * time.Second
)

// callLimit bounds an ordinary Bot API call, and uploadLimit bounds a call that uploads a file
const (
	callLimit   = 30 * time.Second
	uploadLimit = 5 * time.Minute
)

// albumWait is how long the bot waits after the latest picture in an album before it passes the album on as one message
const albumWait = 1200 * time.Millisecond

// A text with pasteFloor UTF-16 units or more is likely a part that the Telegram app cut from a longer paste. Such a text waits pasteWait
// for the next part, and once a shorter part arrives, the parts wait pasteSettle more before the bot passes them on together
const (
	pasteFloor  = 4000
	pasteWait   = 1500 * time.Millisecond
	pasteSettle = 300 * time.Millisecond
)

// A call that Telegram asks to wait floodWait seconds or less waits and tries again, up to floodTries times
const (
	floodWait  = 5
	floodTries = 3
)

// fetchLimit and sendLimit cap the files the bot downloads from and uploads to Telegram's servers, and localSendLimit and localFetchLimit
// cap them on a Bot API server that the user runs
const (
	fetchLimit      = 20 << 20
	sendLimit       = 50 << 20
	localSendLimit  = 2000 << 20
	localFetchLimit = 2000 << 20
)

// refreshEvery is how often the bot asks Telegram who it is, because BotFather may give it another handle. offsetFor bounds the age for a
// saved update offset: after a week without updates Telegram numbers them again from a lower number
const (
	refreshEvery = 5 * time.Minute
	offsetFor    = 6 * 24 * time.Hour
)

// updates lists the update kinds the bot asks Telegram for: new and edited messages and channel posts, button presses, the stop button on
// a draft reply, business account connections and their messages, inline queries after the bot's handle, and emoji reactions
var updates = []string{"message", "edited_message", "channel_post", "edited_channel_post", "callback_query", "stopped_message_generation",
	"business_connection", "business_message", "edited_business_message", "deleted_business_messages", "inline_query", "message_reaction"}

const hint = "You are on Telegram. Standard Markdown is shown as rich text: bold, italic, struck text, code, blocks of code, links and " +
	"quotes all render, tables are shown as a block of plain text, so prefer short lists to wide tables. Keep replies conversational. A " +
	"long one is split into several messages. To send a file, put MEDIA:/absolute/path on its own line: images show as photos, audio " +
	"plays in the chat, and when the reply has [[audio_as_voice]], an audio file is sent as a voice message. Other files arrive as documents."

// Register adds Telegram to the chat apps. sounds, nil when the computer has no speech, reads the size and length for each video the bot
// sends and takes the still image that Telegram shows before the video plays
func Register(registry *gateway.Registry, sounds *speech.Speech) {
	registry.Register(gateway.Platform{
		Name:        telegramconfig.Name,
		Title:       "Telegram",
		About:       "Your Telegram bot",
		VoiceFormat: "ogg",
		Limit:       messageLimit,
		Measure:     markup.UTF16,
		Render:      func(markdown string) string { return markup.Render(markdown, markup.HTML) },
		Buttons:     true,
		MostButtons: buttonsMost,
		MostFiles:   albumMost,
		Hint:        hint,
		HintOf: func(cfg *config.Config) string {
			if cfg.GetBool(telegramconfig.Rich) {
				return hint + " " + richHint
			}
			return hint
		},
		Access: telegramconfig.Shape,
		Ready:  func(cfg *config.Config) bool { return strings.TrimSpace(cfg.GetString(telegramconfig.Token)) != "" },
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, sounds)
		},
		SharedThreads: true,
	})
}

// A profile's bot on Telegram
type bot struct {
	link *gateway.Link
	// base starts every call address and files starts every file address, both with the token in them. token stays out of every failure
	base, files, token string
	// client sends every request that carries the token (caller)
	client *http.Client
	// Who the bot is, which never changes
	id int64
	// local is true when the bot talks to a Bot API server that the user runs, which takes larger files and may serve them from its disk
	local bool
	// speech reads the videos the bot sends, and is nil when the computer has no speech
	speech *speech.Speech

	// topics keeps the forum topics the bot knows in its chats, with the direct chats kept for commands, in the profile's session store
	// (topics.go), and riches keeps the text the bot posted in each rich message (rich.go)
	topics *topics
	riches *sayings

	// plain is set once the Bot API refused rich messages, and plainDrafts once it refused rich message drafts. The bot tries neither
	// again while it is connected
	plain, plainDrafts atomic.Bool

	mu sync.Mutex
	// The bot's handle and name, which BotFather may change while the bot runs
	username, name string
	// BotFather gave the bot topics in its direct chats
	threaded bool
	// held keeps messages back for a moment while more parts may join them, by what they wait for. joined maps each message that joined
	// another, by chat and id, to the message id it joined, and joining keeps those keys oldest first (receive.go)
	held    map[string]*held
	joined  map[string]string
	joining []string
	// opened keeps the topics people just made in their direct chats, by chat and person, and reminded keeps when each direct chat kept for
	// commands last got that reminder (topics.go)
	opened   map[string]opening
	reminded map[string]time.Time
	// answering says, by business connection, whether the bot may answer in the chats that the business account owns
	answering map[string]bool
	// turns orders the posts in each chat, rests lists the chats where typing stays hidden for a while with the end time (pace.go), and
	// retyped keeps when each chat place last showed the bot typing again after a post (send.go)
	turns   map[string]*turn
	rests   map[string]time.Time
	retyped map[string]time.Time
	// commands lists the commands a user may run and menu lists those the menu shows. spelled maps each listed command name to the name it
	// has elsewhere, and forums marks the forums that got the menu since it changed (menu.go)
	commands []gateway.Command
	menu     []listing
	spelled  map[string]string
	forums   map[int64]bool
	// moved maps a group's old chat id to its new chat id after Telegram upgraded the group to a supergroup
	moved map[string]string
	// Telegram limits the data a button carries, so a button with longer data carries a short word instead. carried maps each such word to
	// its data, and carrying keeps the words oldest first
	carried  map[string]string
	carrying []string
	// presses has each pressed button's chat and message by its callback query id, for an answer too long for a toast (send.go).
	presses map[string]pressed
	// stop cancels the update requests, and done is closed once they ended
	stop context.CancelFunc
	done chan struct{}
	// hooks is set when Telegram posts updates to the bot's webhook instead of answering requests for them, and secret is the value every
	// post must carry
	hooks  bool
	secret string
}

// answer is the JSON body of every Bot API answer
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

// failure is a call that the Bot API refused
type failure struct {
	Method      string
	Code        int
	Description string
	// RetryAfter is how many seconds Telegram asks the bot to wait, and Migrated is the supergroup chat id after Telegram upgraded a group
	RetryAfter int
	Migrated   int64
}

// Error gives the method and the description, or the code when the description is blank, and ends as a sentence
func (f *failure) Error() string {
	return fmt.Sprintf("Telegram refused %s: %s", f.Method, strs.Sentence(strs.Filled(f.Description, strconv.Itoa(f.Code))))
}

// final reports whether no later try mends the failure: a chat that is gone, a bot that was blocked or removed, a message that no longer
// exists, a file too large for Telegram or a file that Telegram could not read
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

// topicless reports whether the failure says that the topic a post went to is gone
func (f *failure) topicless() bool {
	said := strings.ToLower(f.Description)
	return f.Code == http.StatusBadRequest && (strings.Contains(said, "message thread not found") || strings.Contains(said, "topic_deleted"))
}

// call sends a Bot API method call with its parameters in a JSON body and reads the result into out. A short flood wait is sat out (do)
func (b *bot) call(ctx context.Context, method string, params, out any) error {
	return b.do(ctx, method, callLimit, func(ctx context.Context, into *answer) error {
		return wire.JSON(ctx, b.client, http.MethodPost, b.base+"/"+method, nil, params, into)
	}, out)
}

// enclosure is a file that a call uploads: the form part it goes in, and open, which opens the file bytes again for each try
type enclosure struct {
	part wire.Part
	open func() (io.ReadCloser, error)
}

// upload calls a method that uploads files, with the parameters sent as form fields. A file that can't be opened or read fails the call
// as an unread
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

// unread is a failure to open or read a file that a call uploads. The failure happens on this computer before the call goes out, so do
// returns it without the token and never says that Telegram could not be reached
type unread struct {
	err error
}

func (u *unread) Error() string { return u.err.Error() }

func (u *unread) Unwrap() error { return u.err }

// uploading reads a file that a call uploads and returns each read failure as an unread
type uploading struct {
	io.Reader
}

// Read reads from the file. The end of the file comes back as io.EOF itself, because io.Copy compares the end by value
func (r uploading) Read(into []byte) (int, error) {
	n, err := r.Reader.Read(into)
	if err != nil && err != io.EOF {
		err = &unread{err: err}
	}
	return n, err
}

// do runs one call within the limit and reads the Telegram answer. A flood wait of floodWait seconds or less that ends before the
// context's deadline is sat out, up to floodTries times. A longer wait, or one that would outlast the deadline, fails the call at once with
// Telegram's refusal, because every post to that chat waits on the call, and the host tries again later. Each failure that do returns,
// other than the end of the context, goes through scrub, so no failure text and no log line built from one shows the token
func (b *bot) do(ctx context.Context, method string, limit time.Duration, send func(ctx context.Context, into *answer) error, out any) error {
	for try := 0; ; try++ {
		bounded, cancel := context.WithTimeout(ctx, limit)
		var got answer
		err := send(bounded, &got)
		cancel()
		// Telegram answers a refusal with an unsuccessful status and JSON that says why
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
				return fmt.Errorf("Telegram answered %s with a result that the bot could not read: %w", method, scrub(err, b.token))
			}
			return nil
		}
		refused := &failure{Method: method, Code: got.Code, Description: got.Description, RetryAfter: got.Parameters.RetryAfter,
			Migrated: got.Parameters.Migrated}
		if refused.Code == http.StatusTooManyRequests && refused.RetryAfter > 0 && refused.RetryAfter <= floodWait && try < floodTries {
			wait := time.Duration(refused.RetryAfter)*time.Second + time.Second
			// A wait that would end after the caller's deadline fails the call at once with the refusal, as a longer wait does
			if deadline, set := ctx.Deadline(); !set || time.Until(deadline) > wait {
				if !wire.Sleep(ctx, wait) {
					return ctx.Err()
				}
				continue
			}
		}
		// A server or a proxy in front of it may repeat the call address, and so the token, in the description
		return scrub(refused, b.token)
	}
}

// later marks a flood wait too long for a call to sit out, so the host waits until the time Telegram asked for before it tries again
func later(err error) error {
	if refused, ok := errors.AsType[*failure](err); ok && refused.Code == http.StatusTooManyRequests && refused.RetryAfter > 0 {
		return &gateway.Later{Err: err, Until: time.Now().Add(time.Duration(refused.RetryAfter) * time.Second)}
	}
	return err
}

// caller returns the client for every request that carries the bot token. The token sits in the path for every call and every file, so
// the client refuses every redirect and returns the redirect answer itself: Go's default policy writes the address into the Referer
// header for the next request and keeps the path that the server sends, and either one would give the token to another server.
// Telegram's Bot API never redirects a call or a file download. With ways, the client dials Telegram's own Bot API at the other addresses
// that ways finds when its host name fails
func caller(env httpx.Env, ways *paths) *http.Client {
	transport := httpx.Transport(env)
	if ways != nil {
		transport = transport.Clone()
		transport.DialContext = ways.dial(transport.DialContext)
	}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// redirected returns the failure for a call that the Bot API server at base answered with a redirect, which the client never follows: it
// says where the server sent the call, by scheme, host and port only, and asks the user to set that address. Every other failure comes
// back unchanged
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
	return fmt.Errorf("the Bot API server redirected the call to %s with status %d. The bot never follows a redirect, because its token is "+
		"in every address, so set Address in /settings telegram to where the server redirects.", where, failed.Status)
}

// secretLeast is the minimum length for the secret after the colon in a bot token. scrub hides a secret this long or longer and leaves
// the bot id, and hides the whole token when the secret is shorter, because a short part could match ordinary words in a failure text
const secretLeast = 8

// scrub returns the failure without the token, which every call address and every file address carry. It takes the token out in place
// from the address in an *url.Error, the body in a *wire.Error, the description in a refusal (failure) and the path in an *fs.PathError,
// so the failure keeps its cause: a timeout still counts as a timeout, a refusal keeps its code and a closed file still counts as closed.
// A failure that still shows the token in its text after that becomes its text with the token cut out. scrub hides the secret after the
// colon, which also covers a text that repeats only the secret, and leaves the bot id in place, because the bot id is the bot's public
// user id. scrub hides the whole token when it has no colon or a secret under secretLeast characters. scrub hides the plain form and each
// escaped form that an address path, path segment or query gives it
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

// cloaked is a failure whose own text still showed the bot token after its parts were cleaned, such as a wrapping error that fixed its
// text when it was made. It reads as the text without the token and unwraps to the failure, so a caller still finds the cause and its type
type cloaked struct {
	text  string
	cause error
}

// Error returns the text without the token
func (c *cloaked) Error() string { return c.text }

// Unwrap returns the failure the text came from
func (c *cloaked) Unwrap() error { return c.cause }

// connect signs the bot in and starts its updates: Telegram posts them to the webhook address when the profile sets a webhook address, and
// the bot asks for them otherwise
func connect(ctx context.Context, link *gateway.Link, sounds *speech.Speech) (gateway.Connection, error) {
	token := strings.TrimSpace(link.Config.GetString(telegramconfig.Token))
	base, files := addresses(link.Config.GetString(telegramconfig.BaseURL), link.Config.GetString(telegramconfig.FileURL), token)
	own := telegrams(base)
	discover := link.Config.GetBool(telegramconfig.Discover)
	// The Telegram proxy and the other addresses for Telegram's own Bot API come from reach, which the webhook calls use too
	env, ways := reach(link.Config, link.Env(), base, link.Log())
	b := &bot{link: link, base: base, files: files, token: token, client: caller(env, ways), local: !own, speech: sounds,
		held: map[string]*held{}, joined: map[string]string{}, opened: map[string]opening{}, reminded: map[string]time.Time{},
		answering: map[string]bool{}, turns: map[string]*turn{}, rests: map[string]time.Time{}, retyped: map[string]time.Time{},
		spelled: map[string]string{}, forums: map[int64]bool{}, moved: map[string]string{}, carried: map[string]string{},
		done: make(chan struct{}), topics: book(ctx, link), riches: recall(filepath.Join(link.Folder(), "rich.json"))}
	id, err := b.who(ctx)
	if err != nil {
		if refused, ok := errors.AsType[*failure](err); ok && (refused.Code == http.StatusUnauthorized || refused.Code == http.StatusNotFound) {
			return nil, errors.New("Telegram does not know the bot's token. Copy it again from @BotFather into Token in /settings telegram.")
		}
		// Telegram's own address did not answer at all, so the row offers to look its addresses up
		if _, answered := errors.AsType[*failure](err); !answered && own && !discover && ctx.Err() == nil {
			link.Offers(gateway.Remedy{Key: telegramconfig.Discover, State: "Can't reach Telegram",
				Ask: "Telegram does not answer from this network. Ask Google and Cloudflare for its addresses, and connect again?"})
		}
		return nil, later(err)
	}
	b.id = id
	running, stop := context.WithCancel(link.Context())
	b.stop = stop
	drop := link.Config.GetBool(telegramconfig.DropPending)
	if hook := strings.TrimSpace(link.Config.GetString(telegramconfig.WebhookURL)); hook != "" {
		if err := b.hooked(ctx, hook, drop); err != nil {
			stop()
			return nil, later(err)
		}
		close(b.done)
	} else {
		// Telegram answers update requests only while the bot has no webhook
		if err := b.call(ctx, "deleteWebhook", map[string]any{"drop_pending_updates": drop}, nil); err != nil {
			stop()
			return nil, later(err)
		}
		go b.poll(running)
	}
	go b.refresh(running)
	// The bot makes the topics that the settings list while updates come in, because Telegram may take a while to make each topic
	go b.keepTopics(running)
	b.status(ctx, true)
	return b, nil
}

// status sets the bot's short description to say whether icebath runs, when the settings ask for it
func (b *bot) status(ctx context.Context, online bool) {
	cfg := b.link.Config
	if !cfg.GetBool(telegramconfig.Status) {
		return
	}
	said := cfg.GetString(telegramconfig.StatusOffline)
	if online {
		said = cfg.GetString(telegramconfig.StatusOnline)
	}
	// Telegram limits the short description to 120 characters and it can't be split, so a longer status text is cut to fit
	if err := b.call(ctx, "setMyShortDescription", map[string]any{"short_description": strs.Fit(strs.Line(said), shortDescription, "...")},
		nil); err != nil {
		b.link.Log().Debug().Err(err).Msg("Telegram did not take the status of the bot")
	}
}

// who asks Telegram who the bot is, keeps its handle, its name and whether it has topics in its direct chats, and returns its id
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

// refresh asks Telegram who the bot is every few minutes until the connection ends, so the bot learns a handle that BotFather changed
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
			b.link.Log().Debug().Err(err).Msg("Telegram did not say who the bot is")
		}
	}
}

// handle returns the bot's handle, which people write after an at sign
func (b *bot) handle() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.username
}

// offsetPath returns the profile file that keeps the offset after the last update the bot took, so an update that Telegram sends again
// after a restart is not answered twice. The file name has the bot id, so a profile that gets another bot starts over
func (b *bot) offsetPath() string {
	return filepath.Join(b.link.Folder(), "offset-"+strconv.FormatInt(b.id, 10))
}

// poll asks Telegram for updates until the connection ends, and Telegram keeps each request open until updates arrive. After a failure the
// bot waits before it asks again, longer after each failure in a row. A token that Telegram revoked or another program that asks with
// the same token ends the connection. The saved offset is used again unless it is older than offsetFor
func (b *bot) poll(ctx context.Context) {
	defer close(b.done)
	var offset int64
	if info, err := os.Stat(b.offsetPath()); err == nil && time.Since(info.ModTime()) < offsetFor {
		if data, err := os.ReadFile(b.offsetPath()); err == nil {
			offset, _ = strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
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
					b.link.Lost(errors.New("Telegram took the bot's token away. Copy a new one from @BotFather into Token in /settings telegram."))
					return
				case http.StatusConflict:
					b.link.Lost(errors.New("Another program asks Telegram for this bot's messages. Stop it, or give this profile its own bot."))
					return
				}
			}
			failed++
			b.link.Log().Warn().Err(err).Msg("Telegram could not be asked for messages")
			// When Telegram asks for a longer wait than the backoff, the bot waits that long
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
			fsx.Write(b.offsetPath(), []byte(strconv.FormatInt(offset, 10)), 0o600)
		}
	}
}

// hooked asks Telegram to post the bot's updates to the hook address and serves them at the listen address that the settings give. Every
// post carries a secret, which is the profile secret or a random secret, so nobody else can post as Telegram. With drop, Telegram drops
// the updates that wait for the bot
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
	return b.call(ctx, "setWebhook", params, nil)
}

// Posted accepts one Telegram post, which must have the secret. A bot that asks Telegram for its messages does not accept posts
func (b *bot) Posted(w http.ResponseWriter, r *http.Request) {
	if !b.hooks {
		http.Error(w, "This bot asks Telegram for its messages and does not accept posts.", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Telegram posts here.", http.StatusMethodNotAllowed)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Telegram-Bot-Api-Secret-Token")), []byte(b.secret)) != 1 {
		http.Error(w, "The secret is wrong.", http.StatusForbidden)
		return
	}
	var u update
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&u); err != nil {
		http.Error(w, "That is not a Telegram update.", http.StatusBadRequest)
		return
	}
	b.took(u)
	w.WriteHeader(http.StatusOK)
}

// Identity returns who the bot is on Telegram
func (b *bot) Identity() gateway.Person {
	b.mu.Lock()
	defer b.mu.Unlock()
	return gateway.Person{ID: strconv.FormatInt(b.id, 10), Name: b.name, Aliases: []string{"@" + b.username}, Bot: true}
}

// Close first passes on the messages held back for more parts, because the saved offset counts them as taken, and then ends the update
// requests. A webhook stays set, so updates wait at Telegram until the bot connects again
func (b *bot) Close() error {
	b.flush()
	leaving, cancel := context.WithTimeout(context.WithoutCancel(b.link.Context()), 5*time.Second)
	b.status(leaving, false)
	cancel()
	if b.stop != nil {
		b.stop()
	}
	select {
	case <-b.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}
