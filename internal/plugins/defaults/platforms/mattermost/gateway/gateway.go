package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	mattermostconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/mattermost/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Default post length limit, max attachments per post, and max inline buttons before switching to a select menu.
const (
	safeLimit    = 4000
	filesPerPost = 5
	mostButtons  = 5
)

// Matches Markdown images so Mattermost renders them as bare previewed URLs.
var picture = lazyRegexp(`!\[([^\]]*)\]\(([^)]+)\)`)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// render converts Markdown to Mattermost formatting with bare image URLs.
func render(markdown string) string {
	return markup.Render(picture().ReplaceAllString(markdown, "$2"), markup.Native)
}

// API request timeout and cached user lookup TTL.
const (
	callLimit = 30 * time.Second
	knownFor  = 30 * time.Minute
)

// WebSocket idle read timeout (well above Mattermost's ping interval).
const silence = 2 * time.Minute

// Rate-limit retry attempts and max Retry-After duration to sleep inline.
const (
	throttleTries = 3
	throttleWait  = 30 * time.Second
)

const hint = "You are on Mattermost. Full Markdown is supported (bold, italic, strikethrough, headings, lists, blockquotes, links, " +
	"tables, inline code, and syntax-highlighted code blocks). To send a file, put MEDIA:/absolute/path on its own line to attach it " +
	"to the post."

// Cached server MaxPostSize values keyed by server base URL. The map is made on the first write, under the lock.
var limits struct {
	sync.Mutex
	of map[string]int
}

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:      mattermostconfig.Name,
		Title:     "Mattermost",
		About:     "A bot account on a Mattermost server",
		Limit:     safeLimit,
		LimitOf:   limitOf,
		ChoicesOf: choicesOf,
		MostFiles: filesPerPost,
		Render:    render,
		Hint:      hint,
		Access:    mattermostconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return server(cfg) != "" && strings.TrimSpace(cfg.GetString(mattermostconfig.Token)) != ""
		},
		Connect: connect,
	})
}

// server returns the normalized Mattermost server base URL.
func server(cfg *config.Config) string {
	return strings.TrimRight(strings.TrimSpace(cfg.GetString(mattermostconfig.URL)), "/")
}

// choicesOf reports interactive button/menu support when PublicURL is configured; otherwise reactions are used.
func choicesOf(cfg *config.Config) (bool, int, bool) {
	pressable := actionsOf(cfg) != ""
	return pressable, mostButtons, pressable
}

// limitOf returns the cached MaxPostSize for the configured Mattermost server, or safeLimit.
func limitOf(cfg *config.Config) int {
	limits.Lock()
	defer limits.Unlock()
	if most := limits.of[server(cfg)]; most > 0 {
		return most
	}
	return safeLimit
}

// bot manages a Mattermost bot connection.
type bot struct {
	link        *gateway.Link
	base, token string
	client      *http.Client
	// Bot user ID and username.
	id, username string

	mu     sync.Mutex
	people map[string]known
	// Slash command tokens, response_url map, pending button presses, and deleted thread root IDs.
	tokens  map[string]bool
	answers map[string]string
	presses map[string]*waiting
	gone    map[string]bool
	stop    context.CancelFunc
	done    chan struct{}
}

type known struct {
	person gateway.Person
	at     time.Time
}

type user struct {
	ID        string `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
	Nickname  string `json:"nickname"`
	Email     string `json:"email"`
	Bot       bool   `json:"is_bot"`
}

// Mattermost post API object.
type post struct {
	ID       string         `json:"id"`
	UserID   string         `json:"user_id"`
	Channel  string         `json:"channel_id"`
	Root     string         `json:"root_id"`
	Message  string         `json:"message"`
	Type     string         `json:"type"`
	Files    []string       `json:"file_ids"`
	Created  int64          `json:"create_at"`
	Props    map[string]any `json:"props"`
	Metadata struct {
		Files []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			MIME string `json:"mime_type"`
			Size int64  `json:"size"`
		} `json:"files"`
	} `json:"metadata"`
}

// Mattermost reaction event payload.
type reaction struct {
	User    string `json:"user_id"`
	Post    string `json:"post_id"`
	Emoji   string `json:"emoji_name"`
	Channel string `json:"channel_id"`
}

// connect authenticates the bot, loads server limits, starts any standalone action listener, and opens the WebSocket loop.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	b := &bot{link: link, base: server(link.Config), token: strings.TrimSpace(link.Config.GetString(mattermostconfig.Token)),
		client: link.Client(0), people: map[string]known{}, tokens: map[string]bool{}, answers: map[string]string{},
		presses: map[string]*waiting{}, gone: map[string]bool{}, done: make(chan struct{})}
	var me user
	if err := b.call(ctx, http.MethodGet, "/users/me", nil, &me); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status == http.StatusUnauthorized {
			return nil, errors.New("Mattermost rejected the bot token. Update Token in /settings mattermost.")
		}
		if wait, limited := throttled(err); limited {
			return nil, &gateway.Later{Err: fmt.Errorf("Mattermost server at %s is rate-limiting requests for %s.", b.base,
				strs.Span(wait)), Until: time.Now().Add(wait)}
		}
		return nil, fmt.Errorf("Unable to reach Mattermost server at %s: %w", b.base, err)
	}
	b.id, b.username = me.ID, me.Username
	b.configured(ctx)
	if listen := strings.TrimSpace(link.Config.GetString(mattermostconfig.ActionsListen)); listen != "" {
		path := pathOf(link.Config)
		taken := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			b.Posted(w, r)
		})
		if _, err := link.Serve(listen, link.Written(mattermostconfig.ActionsListen), taken); err != nil {
			return nil, err
		}
	}
	b.learn(ctx)
	conn, err := b.open(ctx)
	if err != nil {
		return nil, fmt.Errorf("Failed to connect to Mattermost WebSocket: %w", err)
	}
	running, stop := context.WithCancel(link.Context())
	b.stop = stop
	go func() {
		defer close(b.done)
		first := conn
		err := wire.Keep(running, func(ctx context.Context) (*websocket.Conn, error) {
			if first != nil {
				conn := first
				first = nil
				return conn, nil
			}
			return b.open(ctx)
		}, b.listen, func(err error, wait time.Duration) {
			link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("Mattermost WebSocket disconnected")
		})
		if err != nil {
			link.Lost(err)
		}
	}()
	return b, nil
}

// configured queries and caches MaxPostSize from the Mattermost client config endpoint.
func (b *bot) configured(ctx context.Context) {
	var told map[string]string
	if err := b.call(ctx, http.MethodGet, "/config/client?format=old", nil, &told); err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to fetch Mattermost max post length")
		return
	}
	if most, err := strconv.Atoi(strings.TrimSpace(told["MaxPostSize"])); err == nil && most > 0 {
		limits.Lock()
		if limits.of == nil {
			limits.of = map[string]int{}
		}
		limits.of[b.base] = most
		limits.Unlock()
	}
}

// open dials the Mattermost WebSocket and sends the authentication challenge.
func (b *bot) open(ctx context.Context) (*websocket.Conn, error) {
	address := "ws" + strings.TrimPrefix(b.base, "http") + "/api/v4/websocket"
	conn, err := wire.Dial(ctx, b.link.Env(), address, nil)
	if err != nil {
		return nil, err
	}
	challenge := map[string]any{"seq": 1, "action": "authentication_challenge", "data": map[string]any{"token": b.token}}
	if err := conn.WriteJSON(challenge); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// listen reads WebSocket events until the connection closes.
func (b *bot) listen(_ context.Context, conn *websocket.Conn) error {
	for {
		conn.SetReadDeadline(time.Now().Add(silence))
		var event struct {
			Event  string `json:"event"`
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
				Status  int    `json:"status_code"`
			} `json:"error"`
			Data struct {
				Post        string `json:"post"`
				Reaction    string `json:"reaction"`
				ChannelType string `json:"channel_type"`
				ChannelName string `json:"channel_display_name"`
				SenderName  string `json:"sender_name"`
				Mentions    string `json:"mentions"`
			} `json:"data"`
		}
		if err := conn.ReadJSON(&event); err != nil {
			return err
		}
		if event.Error != nil && event.Error.Status == http.StatusUnauthorized {
			return &wire.Fatal{Err: errors.New("Mattermost revoked the bot token. Update Token in /settings mattermost.")}
		}
		var p post
		switch event.Event {
		case "posted":
			if json.Unmarshal([]byte(event.Data.Post), &p) != nil {
				continue
			}
			var mentions []string
			json.Unmarshal([]byte(event.Data.Mentions), &mentions)
			b.arrived(p, event.Data.ChannelType, event.Data.ChannelName, mentions, false)
		case "post_edited", "post_deleted":
			// Edit/delete events omit channel type and display name, so resolve channel metadata asynchronously.
			if json.Unmarshal([]byte(event.Data.Post), &p) != nil || p.ID == "" || p.Channel == "" {
				continue
			}
			go b.altered(p, event.Event == "post_deleted")
		case "reaction_added", "reaction_removed":
			// Ignore reactions added or removed by the bot itself.
			var r reaction
			if json.Unmarshal([]byte(event.Data.Reaction), &r) != nil || r.Post == "" || r.User == "" || r.User == b.id {
				continue
			}
			go b.reacted(r, event.Event == "reaction_removed")
		}
	}
}

// place returns gateway.Chat metadata for channel, falling back to a generic channel if Describe fails.
func (b *bot) place(ctx context.Context, channel string) gateway.Chat {
	place, err := b.Describe(ctx, channel)
	if err != nil {
		return gateway.Chat{ID: channel, Kind: gateway.Channel}
	}
	return place
}

// altered forwards post edits and deletions to the gateway link.
func (b *bot) altered(p post, gone bool) {
	asking, cancel := context.WithTimeout(b.link.Context(), callLimit)
	defer cancel()
	place := b.place(asking, p.Channel)
	if gone {
		b.link.Receive(gateway.Message{ID: p.ID, Chat: place, Withdrawn: true})
		return
	}
	kind := map[string]string{gateway.Direct: "D", gateway.Group: "G"}[place.Kind]
	b.arrived(p, kind, place.Title, nil, true)
}

// reacted resolves channel and thread context for a reaction event and forwards it to the gateway link.
func (b *bot) reacted(r reaction, removed bool) {
	asking, cancel := context.WithTimeout(b.link.Context(), callLimit)
	defer cancel()
	var on post
	if err := b.call(asking, http.MethodGet, "/posts/"+url.PathEscape(r.Post), nil, &on); err != nil {
		b.link.Log().Debug().Str("post", r.Post).Err(err).Msg("Failed to fetch post for reaction event")
	}
	channel := strs.Filled(r.Channel, on.Channel)
	if channel == "" {
		return
	}
	place := b.place(asking, channel)
	place.Thread = on.Root
	b.link.Receive(gateway.Message{Chat: place, From: b.person(r.User),
		Reaction: &gateway.Reaction{Message: r.Post, Emoji: emojiOf(r.Emoji), Removed: removed}})
}

// threadOf returns the root_id of post id, or "" if it is a top-level post or lookup fails.
func (b *bot) threadOf(ctx context.Context, id string) string {
	var p post
	if id == "" || b.call(ctx, http.MethodGet, "/posts/"+url.PathEscape(id), nil, &p) != nil {
		return ""
	}
	return p.Root
}

// Pattern matching @username mentions in post text.
var called = lazyRegexp(`(^|\s)@([a-zA-Z0-9._-]+)`)

// arrived converts an incoming Mattermost post into a gateway.Message, filtering self and system posts.
func (b *bot) arrived(p post, kind, title string, mentions []string, edited bool) {
	if p.UserID == b.id || p.Type != "" || p.ID == "" {
		return
	}
	place := gateway.Chat{ID: p.Channel, Kind: gateway.Channel, Title: title, Thread: p.Root}
	switch kind {
	case "D":
		place.Kind, place.Title = gateway.Direct, ""
	case "G":
		place.Kind = gateway.Group
	}
	from := b.person(p.UserID)
	if fromBot, _ := p.Props["from_bot"].(string); fromBot == "true" {
		from.Bot = true
	}
	out := gateway.Message{ID: p.ID, Chat: place, From: from, Time: time.UnixMilli(p.Created), Mentioned: place.Kind == gateway.Direct,
		Edited: edited}
	for _, id := range mentions {
		if id == b.id {
			out.Mentioned = true
		} else if b.person(id).Bot {
			out.Others = true
		}
	}
	// Strip bot @mentions and leading punctuation from the message text.
	pattern := called()
	out.Text = strings.TrimLeft(pattern.ReplaceAllStringFunc(p.Message, func(mention string) string {
		if name := pattern.FindStringSubmatch(mention)[2]; strings.EqualFold(strings.TrimRight(name, "."), b.username) {
			out.Mentioned = true
			return pattern.FindStringSubmatch(mention)[1]
		}
		return mention
	}), " ,:\n")
	out.Text = strings.TrimSpace(out.Text)
	out.Others = out.Others && !out.Mentioned
	for _, file := range p.Metadata.Files {
		kind := gateway.KindOf(file.Name)
		if family, _, _ := strings.Cut(file.MIME, "/"); kind == gateway.Document {
			switch family {
			case "image":
				kind = gateway.Image
			case "audio":
				kind = gateway.Audio
			case "video":
				kind = gateway.Video
			}
		}
		out.Files = append(out.Files, gateway.File{Kind: kind, ID: file.ID, Name: file.Name, MIME: file.MIME, Size: file.Size})
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	b.link.Receive(out)
}

// person fetches and caches Mattermost user metadata.
func (b *bot) person(id string) gateway.Person {
	b.mu.Lock()
	found, ok := b.people[id]
	b.mu.Unlock()
	if ok && time.Since(found.at) < knownFor {
		return found.person
	}
	person := gateway.Person{ID: id}
	var u user
	if err := b.call(b.link.Context(), http.MethodGet, "/users/"+url.PathEscape(id), nil, &u); err == nil {
		person.Name = strs.Filled(u.Nickname, strings.TrimSpace(u.FirstName+" "+u.LastName), u.Username)
		person.Bot = u.Bot
		if u.Username != "" {
			person.Aliases = append(person.Aliases, "@"+u.Username)
		}
		if u.Email != "" {
			person.Aliases = append(person.Aliases, u.Email)
		}
	}
	b.mu.Lock()
	b.people[id] = known{person, time.Now()}
	b.mu.Unlock()
	return person
}

// header returns the Bearer authorization header for Mattermost API calls.
func (b *bot) header() http.Header {
	return http.Header{"Authorization": {"Bearer " + b.token}}
}

// call sends an authenticated Mattermost API v4 request, retrying short rate limits.
func (b *bot) call(ctx context.Context, method, path string, body, out any) error {
	for tries := 1; ; tries++ {
		asking, cancel := context.WithTimeout(ctx, callLimit)
		err := wire.JSON(asking, b.client, method, b.base+"/api/v4"+path, b.header(), body, out)
		cancel()
		wait, limited := throttled(err)
		if !limited || tries >= throttleTries || wait > throttleWait {
			return settled(err)
		}
		if !wire.Sleep(ctx, wait) {
			return ctx.Err()
		}
	}
}

// throttled extracts the retry duration from a 429 Too Many Requests response.
func throttled(err error) (time.Duration, bool) {
	failed, ok := errors.AsType[*wire.Error](err)
	if !ok || failed.Status != http.StatusTooManyRequests {
		return 0, false
	}
	for _, name := range []string{"Retry-After", "X-Ratelimit-Reset"} {
		if seconds, err := strconv.Atoi(strings.TrimSpace(failed.Header.Get(name))); err == nil && seconds >= 0 {
			return max(time.Duration(seconds)*time.Second, time.Second), true
		}
	}
	return time.Second, true
}

// settled wraps permanent 403/404 errors as non-retryable and formats 429 rate-limit messages.
func settled(err error) error {
	if wait, limited := throttled(err); limited {
		return fmt.Errorf("Mattermost rate limit active for %s: %w", strs.Span(wait), err)
	}
	if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusNotFound) {
		var said struct {
			Message string `json:"message"`
		}
		json.Unmarshal([]byte(failed.Body), &said)
		return gateway.Refuse(&rejection{status: failed.Status, said: strs.Filled(said.Message, http.StatusText(failed.Status))})
	}
	return err
}

// rejection is a request Mattermost refused for good, with the HTTP status it answered.
type rejection struct {
	status int
	said   string
}

func (r *rejection) Error() string { return "Mattermost rejected the request: " + r.said }

func (b *bot) Identity() gateway.Person {
	return gateway.Person{ID: b.id, Name: b.username, Aliases: []string{"@" + b.username}, Bot: true}
}

func (b *bot) Close() error {
	b.stop()
	select {
	case <-b.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}

// Describe fetches metadata for a Mattermost channel ID.
func (b *bot) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	var channel struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Display string `json:"display_name"`
		Team    string `json:"team_id"`
	}
	if err := b.call(ctx, http.MethodGet, "/channels/"+url.PathEscape(id), nil, &channel); err != nil {
		return gateway.Chat{}, err
	}
	place := gateway.Chat{ID: channel.ID, Kind: gateway.Channel, Title: channel.Display, Scope: channel.Team}
	switch channel.Type {
	case "D":
		place.Kind = gateway.Direct
	case "G":
		place.Kind = gateway.Group
	}
	return place, nil
}
