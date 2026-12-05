package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// Seconds Telegram holds a request for new messages open, and how long the request may take on top of that
const (
	pollSeconds = 50
	pollSlack   = 15 * time.Second
)

// Longest an ordinary call of the Bot API may take, and an upload of a file
const (
	callLimit   = 30 * time.Second
	uploadLimit = 5 * time.Minute
)

// How long the pictures of one album are waited for after the last of them came, before they go on as one message
const albumWait = 1200 * time.Millisecond

// Length of a text in UTF-16 units past which Telegram's app likely cut it from a longer one, how long such a text waits for the rest,
// and how long the whole waits once a shorter part, the last, came
const (
	pasteFloor  = 4000
	pasteWait   = 1500 * time.Millisecond
	pasteSettle = 300 * time.Millisecond
)

// Longest flood wait in seconds a call sits out before it tries again, and how many times it does
const (
	floodWait  = 5
	floodTries = 3
)

// Largest file the bot takes from Telegram's own servers and sends to them, and those of a Bot API server of the user's own
const (
	fetchLimit      = 20 << 20
	sendLimit       = 50 << 20
	localSendLimit  = 2000 << 20
	localFetchLimit = 2000 << 20
)

// How often the bot asks who it is, as BotFather may give it another handle, and how old a kept place in the messages may be: past a
// week without messages Telegram numbers them again, lower than before
const (
	refreshEvery = 5 * time.Minute
	offsetFor    = 6 * 24 * time.Hour
)

// What Telegram tells the bot of: what is written in its chats and changed there, presses of its buttons, the button of a draft that
// stops the reply, what happens in the chats of the business accounts it answers for, what people type after its handle, and the emoji
// people set on messages
var updates = []string{"message", "edited_message", "channel_post", "edited_channel_post", "callback_query", "stopped_message_generation",
	"business_connection", "business_message", "edited_business_message", "deleted_business_messages", "inline_query", "message_reaction"}

const hint = "You are on Telegram. Standard Markdown is shown as rich text: bold, italic, struck text, code, blocks of code, links and " +
	"quotes all render, tables are shown as a block of plain text, so prefer short lists to wide tables. Keep replies conversational. A " +
	"long one is split into several messages. To send a file, put MEDIA:/absolute/path on its own line: images show as photos, audio " +
	"plays in the chat, and when the reply has [[audio_as_voice]], an audio file is sent as a voice message. Other files arrive as documents."

// Registers Telegram with the chat apps. The speech of the computer, when there is any, is what reads how large and how long the videos
// the bot sends are and takes the picture Telegram shows of each before it plays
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
	// Start of every call's address and of every file's, each with the token in it, and the token, which is kept out of every failure
	base, files, token string
	client             *http.Client
	// Who the bot is, which never changes
	id int64
	// The bot talks to a Bot API server of the user's own, which takes larger files and may hand them out from its disk
	local bool
	// The speech of the computer, which reads the videos the bot sends, nil when it has none
	speech *speech.Speech

	// What the bot knows of the topics of its chats (topics.go), and what the rich messages it posted said (rich.go)
	topics *topics
	riches *sayings

	// The Bot API the bot talks to takes no rich messages, or no drafts of them, so none is tried again while the bot is connected
	plain, plainDrafts atomic.Bool

	mu sync.Mutex
	// The bot's handle and name, which BotFather may change while the bot runs
	username, name string
	// BotFather gave the bot topics in its direct chats
	threaded bool
	// Messages held back a moment for what may yet join them, by what they wait for, and the id each message that went on as part of
	// another went on under, by chat and id, the oldest first (receive.go)
	held    map[string]*held
	joined  map[string]string
	joining []string
	// Topics people just made in their direct chats, by chat and person, and when each direct chat kept for commands was last reminded
	// of that (topics.go)
	opened   map[string]opening
	reminded map[string]time.Time
	// Whether the bot may answer in the chats of each business account it is connected to, by the connection
	answering map[string]bool
	// The turn of each chat at being posted to, the chats shown no typing for a while, with until when (pace.go), and when each place of a
	// chat was last shown the bot writing again after a post (send.go)
	turns   map[string]*turn
	rests   map[string]time.Time
	retyped map[string]time.Time
	// The commands a user may run, those the menu lists, the name each listed one has elsewhere by the name it has there, and the forums
	// the menu was set for since it changed (menu.go)
	commands []gateway.Command
	menu     []listing
	spelled  map[string]string
	forums   map[int64]bool
	// Chats that became others, a group upgraded to a supergroup, by the number they had
	moved map[string]string
	// What buttons carry that is longer than Telegram lets a button carry, by the short word the button carries in its place, and
	// those words, the oldest first
	carried  map[string]string
	carrying []string
	// presses has each pressed button's chat and message by its callback query id, for an answer too long for a toast (send.go).
	presses map[string]pressed
	// Ends the asking for messages, and is closed once it ended
	stop context.CancelFunc
	done chan struct{}
	// Telegram posts the bot's messages rather than being asked for them, and the secret every post must carry, when one is set
	hooks  bool
	secret string
}

// What the Bot API answers every call with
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

// A call the Bot API refused
type failure struct {
	Method      string
	Code        int
	Description string
	// Seconds Telegram asks to be left alone, and the chat a group became when it was upgraded
	RetryAfter int
	Migrated   int64
}

func (f *failure) Error() string {
	return fmt.Sprintf("Telegram refused %s: %s", f.Method, strs.Filled(f.Description, strconv.Itoa(f.Code)))
}

// Whether the failure is one no later try mends: a chat that is gone, a bot that was blocked or removed, a message that no longer
// exists, a file too large for Telegram or one Telegram could not read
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

// Whether the failure says the topic a post went to is gone
func (f *failure) topicless() bool {
	said := strings.ToLower(f.Description)
	return f.Code == http.StatusBadRequest && (strings.Contains(said, "message thread not found") || strings.Contains(said, "topic_deleted"))
}

// Calls a method of the Bot API with its parameters as JSON, the result read into out. A flood wait Telegram asks for is sat out once
func (b *bot) call(ctx context.Context, method string, params, out any) error {
	return b.do(ctx, method, callLimit, func(ctx context.Context, into *answer) error {
		return wire.JSON(ctx, b.client, http.MethodPost, b.base+"/"+method, nil, params, into)
	}, out)
}

// A file a call carries: the part of the form it goes in, and what opens its bytes again for each try of the call
type enclosure struct {
	part wire.Part
	open func() (io.ReadCloser, error)
}

// Calls a method that carries files, the parameters as fields of a form
func (b *bot) upload(ctx context.Context, method string, fields map[string]string, files []enclosure, out any) error {
	return b.do(ctx, method, uploadLimit, func(ctx context.Context, into *answer) error {
		parts := make([]wire.Part, 0, len(files))
		for _, file := range files {
			body, err := file.open()
			if err != nil {
				return err
			}
			defer body.Close()
			part := file.part
			part.Body = body
			parts = append(parts, part)
		}
		return wire.Form(ctx, b.client, b.base+"/"+method, nil, fields, parts, into)
	}, out)
}

// Runs one call within the limit and reads what Telegram answered. A flood wait of a few seconds is sat out, a few times at most; a
// longer one fails the call at once, as a chat whose posting waits on it waits for everything else too, and the host tries again later
func (b *bot) do(ctx context.Context, method string, limit time.Duration, send func(ctx context.Context, into *answer) error, out any) error {
	for try := 0; ; try++ {
		bounded, cancel := context.WithTimeout(ctx, limit)
		var got answer
		err := send(bounded, &got)
		cancel()
		// A refusal comes as a status that is no success, its JSON saying why
		if failed, ok := errors.AsType[*wire.Error](err); ok && json.Unmarshal([]byte(failed.Body), &got) == nil && got.Description != "" {
			err = nil
		}
		if err != nil {
			return fmt.Errorf("Telegram could not be reached for %s: %w", method, scrub(err, b.token))
		}
		if got.OK {
			if out != nil && len(got.Result) > 0 {
				return json.Unmarshal(got.Result, out)
			}
			return nil
		}
		refused := &failure{Method: method, Code: got.Code, Description: got.Description, RetryAfter: got.Parameters.RetryAfter,
			Migrated: got.Parameters.Migrated}
		if refused.Code == http.StatusTooManyRequests && refused.RetryAfter > 0 && refused.RetryAfter <= floodWait && try < floodTries {
			if !wire.Sleep(ctx, time.Duration(refused.RetryAfter)*time.Second+time.Second) {
				return ctx.Err()
			}
			continue
		}
		return refused
	}
}

// The failure as one the host does not try to mend before the time Telegram asked the bot to wait, where it asked for longer than a call
// sits out
func later(err error) error {
	if refused, ok := errors.AsType[*failure](err); ok && refused.Code == http.StatusTooManyRequests && refused.RetryAfter > 0 {
		return &gateway.Later{Err: err, Until: time.Now().Add(time.Duration(refused.RetryAfter) * time.Second)}
	}
	return err
}

// The failure without the token, which the address of every call holds
func scrub(err error, token string) error {
	if token != "" && strings.Contains(err.Error(), token) {
		return errors.New(strings.ReplaceAll(err.Error(), token, "..."))
	}
	return err
}

// Signs the bot in, then has its messages come: posted by Telegram when the profile names an address for that, asked for otherwise
func connect(ctx context.Context, link *gateway.Link, sounds *speech.Speech) (gateway.Connection, error) {
	token := strings.TrimSpace(link.Config.GetString(telegramconfig.Token))
	base, files := addresses(link.Config.GetString(telegramconfig.BaseURL), link.Config.GetString(telegramconfig.FileURL), token)
	own := telegrams(base)
	env := link.Env()
	if proxy := strings.TrimSpace(link.Config.GetString(telegramconfig.Proxy)); proxy != "" {
		// Telegram alone is reached through the proxy the settings name for it, whatever the profile's says
		profile := env
		env = func(name string) string {
			switch name {
			case "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy", "ALL_PROXY", "all_proxy":
				return proxy
			case "NO_PROXY", "no_proxy":
				return ""
			}
			return profile(name)
		}
	}
	client := httpx.Client(env, 0)
	var listed []string
	for _, address := range link.Config.GetStringSlice(telegramconfig.Fallbacks) {
		if address = strings.TrimSpace(address); address != "" {
			listed = append(listed, address)
		}
	}
	fallbacks := usable(listed)
	if len(fallbacks) < len(listed) {
		link.Log().Warn().Strs("listed", listed).Strs("kept", fallbacks).
			Msg("Fallback addresses that are not public IPv4 addresses were left out")
	}
	discover := link.Config.GetBool(telegramconfig.Discover)
	if own && (len(fallbacks) > 0 || discover) {
		// Telegram's own Bot API is reached at other addresses where its name can't be
		ways := &paths{env: env, listed: fallbacks, discover: discover, limit: link.Config.GetDuration(telegramconfig.DiscoverLimit),
			log: link.Log()}
		transport := httpx.Transport(env).Clone()
		transport.DialContext = ways.dial(transport.DialContext)
		client = &http.Client{Transport: transport}
	}
	b := &bot{link: link, base: base, files: files, token: token, client: client, local: !own, speech: sounds, held: map[string]*held{},
		joined: map[string]string{}, opened: map[string]opening{}, reminded: map[string]time.Time{}, answering: map[string]bool{},
		turns: map[string]*turn{}, rests: map[string]time.Time{}, retyped: map[string]time.Time{}, spelled: map[string]string{},
		forums: map[int64]bool{}, moved: map[string]string{}, carried: map[string]string{}, done: make(chan struct{}),
		topics: book(filepath.Join(link.Folder(), "topics.json")), riches: recall(filepath.Join(link.Folder(), "rich.json"))}
	id, err := b.who(ctx)
	if err != nil {
		if refused, ok := errors.AsType[*failure](err); ok && (refused.Code == http.StatusUnauthorized || refused.Code == http.StatusNotFound) {
			return nil, errors.New("Telegram does not know the bot's token. Copy it again from @BotFather into Token in /settings telegram.")
		}
		// No answer at all from Telegram's own address, so the row offers to look its addresses up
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
		// Telegram hands messages to whoever asks only while no address is set for them to be posted to
		if err := b.call(ctx, "deleteWebhook", map[string]any{"drop_pending_updates": drop}, nil); err != nil {
			stop()
			return nil, later(err)
		}
		go b.poll(running)
	}
	go b.refresh(running)
	// The topics the settings have the bot keep are made beside the messages coming in, as Telegram may take a while over each
	go b.keepTopics(running)
	b.status(ctx, true)
	return b, nil
}

// Has the profile of the bot say whether icebath runs, where the settings ask for that
func (b *bot) status(ctx context.Context, online bool) {
	cfg := b.link.Config
	if !cfg.GetBool(telegramconfig.Status) {
		return
	}
	said := cfg.GetString(telegramconfig.StatusOffline)
	if online {
		said = cfg.GetString(telegramconfig.StatusOnline)
	}
	// The short description can't be split, so a status text over Telegram's 120 character limit for it is cut at the limit
	if err := b.call(ctx, "setMyShortDescription", map[string]any{"short_description": strs.Fit(strs.Line(said), shortDescription, "...")},
		nil); err != nil {
		b.link.Log().Debug().Err(err).Msg("Telegram did not take the status of the bot")
	}
}

// Asks Telegram who the bot is: its handle and name and whether it has topics in its direct chats are kept, and its id given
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

// Asks Telegram who the bot is every few minutes until the connection ends, so a handle BotFather changed is the one people call it by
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

// The bot's handle, as people write it after an at sign
func (b *bot) handle() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.username
}

// File of the profile that keeps the last update the bot took, so one Telegram hands out again after a restart is not answered twice.
// It is the bot's own, so a profile given another bot starts again
func (b *bot) offsetPath() string {
	return filepath.Join(b.link.Folder(), "offset-"+strconv.FormatInt(b.id, 10))
}

// Asks Telegram for new messages until the connection ends, each ask held open until some arrive. A failure waits before the next ask, a
// longer wait each time. A token Telegram took away or another program asking with the same token ends the connection. The place kept
// from before is taken up again unless it is older than Telegram keeps numbering on from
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
			// Telegram may ask for a longer wait than the one after so many failures, which is kept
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

// Has Telegram post the bot's messages to the address, and takes them on the address of this computer the settings name. Every post
// carries a secret, the profile's or one made now, so nobody else can post as Telegram. Drop leaves what waits with Telegram unanswered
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

// Who the bot is on Telegram
func (b *bot) Identity() gateway.Person {
	b.mu.Lock()
	defer b.mu.Unlock()
	return gateway.Person{ID: strconv.FormatInt(b.id, 10), Name: b.name, Aliases: []string{"@" + b.username}, Bot: true}
}

// Ends the asking for messages, the messages still held back for what may join them handed on first, as the place in the messages kept
// counts them taken. An address Telegram posts to stays set, so messages wait there until the bot is connected again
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
