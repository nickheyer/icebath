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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	mattermostconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/mattermost/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a post holds on a server that has not said, which every server takes; most files one post carries; and most buttons a question
// is offered with, past which its choices are a menu, as the server draws a row of buttons of the width of the post
const (
	safeLimit    = 4000
	filesPerPost = 5
	mostButtons  = 5
)

// A picture written into Markdown, which Mattermost shows best as its bare address, previewed under the post
var picture = regexp.MustCompile(`!\[([^\]]*)\]\(([^)]+)\)`)

// Writes the Markdown of a reply as Mattermost shows it: a picture as its bare address, and the rest as it was written, but for what
// Mattermost has no way for, such as a line of small type, which is written as a plain line
func render(markdown string) string {
	return markup.Render(picture.ReplaceAllString(markdown, "$2"), markup.Native)
}

// Longest a call of the server may take, and how long what it tells of a person is remembered
const (
	callLimit = 30 * time.Second
	knownFor  = 30 * time.Minute
)

// How long the socket may stay silent before it counts as fallen, the server sending a ping well within that
const silence = 2 * time.Minute

// How often a call the server turns away for coming too often is made, and the longest wait it may ask for that is waited out here
const (
	throttleTries = 3
	throttleWait  = 30 * time.Second
)

const hint = "You are on Mattermost. Markdown renders in full: bold, italic, struck text, headings, lists, quotes, links, tables, code " +
	"and blocks of code with a language for highlighting. To send a file, put MEDIA:/absolute/path on a line of its own, and it is " +
	"attached to the post."

// Most a post holds on each server, by its address, as the server said when a bot of a profile last connected to it
var limits = struct {
	sync.Mutex
	of map[string]int
}{of: map[string]int{}}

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

// Address of the server the profile names, without the slash at its end
func server(cfg *config.Config) string {
	return strings.TrimRight(strings.TrimSpace(cfg.GetString(mattermostconfig.URL)), "/")
}

// Whether the profile's prompts and questions have buttons and menus, which only a profile whose server posts their presses to icebath
// has; every other answers by reactions, keycaps and words
func choicesOf(cfg *config.Config) (bool, int, bool) {
	pressable := actionsOf(cfg) != ""
	return pressable, mostButtons, pressable
}

// Most a post holds on the server of the profile, as the server said when the bot last connected to it
func limitOf(cfg *config.Config) int {
	limits.Lock()
	defer limits.Unlock()
	if most := limits.of[server(cfg)]; most > 0 {
		return most
	}
	return safeLimit
}

// A profile's bot on a Mattermost server
type bot struct {
	link        *gateway.Link
	base, token string
	client      *http.Client
	// Who the bot is on the server
	id, username string

	mu     sync.Mutex
	people map[string]known
	// Tokens the server sends with the slash commands of the bot, the addresses that show the answer of a command typed lately to the
	// one who typed it alone, by the id the command came in under, the presses whose answer the server waits for, by their token, and
	// the threads found gone, whose first post was taken out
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

// A post as the server keeps it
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

// A mark someone set on a post or took off it
type reaction struct {
	User    string `json:"user_id"`
	Post    string `json:"post_id"`
	Emoji   string `json:"emoji_name"`
	Channel string `json:"channel_id"`
}

// Signs the bot in, reads how long a post may be on the server, takes the posts of the server on a port of its own where the profile
// names one, and opens the server's socket, kept open until the connection ends
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	b := &bot{link: link, base: server(link.Config), token: strings.TrimSpace(link.Config.GetString(mattermostconfig.Token)),
		client: link.Client(0), people: map[string]known{}, tokens: map[string]bool{}, answers: map[string]string{},
		presses: map[string]*waiting{}, gone: map[string]bool{}, done: make(chan struct{})}
	var me user
	if err := b.call(ctx, http.MethodGet, "/users/me", nil, &me); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status == http.StatusUnauthorized {
			return nil, errors.New("The Mattermost server does not take the bot's token. Copy it again into Token in /settings mattermost.")
		}
		if wait, limited := throttled(err); limited {
			return nil, &gateway.Later{Err: fmt.Errorf("The Mattermost server at %s takes no more calls of the bot for %s.", b.base,
				strs.Span(wait)), Until: time.Now().Add(wait)}
		}
		return nil, fmt.Errorf("The Mattermost server at %s could not be reached: %w", b.base, err)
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
		return nil, fmt.Errorf("The socket of the Mattermost server could not be opened: %w", err)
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
			link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The socket of the Mattermost server fell")
		})
		if err != nil {
			link.Lost(err)
		}
	}()
	return b, nil
}

// Reads how long a post may be on the server, which the replies of every profile that names the server are split to
func (b *bot) configured(ctx context.Context) {
	var told map[string]string
	if err := b.call(ctx, http.MethodGet, "/config/client?format=old", nil, &told); err != nil {
		b.link.Log().Debug().Err(err).Msg("The Mattermost server did not tell how long a post may be")
		return
	}
	if most, err := strconv.Atoi(strings.TrimSpace(told["MaxPostSize"])); err == nil && most > 0 {
		limits.Lock()
		limits.of[b.base] = most
		limits.Unlock()
	}
}

// Opens the server's socket and signs in on it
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

// Reads what the socket tells until it falls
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
			return &wire.Fatal{Err: errors.New("The Mattermost server took the bot's token away. Copy a new one into Token in /settings " +
				"mattermost.")}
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
			// Word that a post was changed or taken back says nothing of its channel but the id, so what kind the channel is gets asked
			if json.Unmarshal([]byte(event.Data.Post), &p) != nil || p.ID == "" || p.Channel == "" {
				continue
			}
			go b.altered(p, event.Event == "post_deleted")
		case "reaction_added", "reaction_removed":
			// The bot's own marks are the host's doing, which it has no need to hear of
			var r reaction
			if json.Unmarshal([]byte(event.Data.Reaction), &r) != nil || r.Post == "" || r.User == "" || r.User == b.id {
				continue
			}
			go b.reacted(r, event.Event == "reaction_removed")
		}
	}
}

// The chat of a channel as the server tells it, else one of several people, where nothing answers a post that does not name the bot
func (b *bot) place(ctx context.Context, channel string) gateway.Chat {
	place, err := b.Describe(ctx, channel)
	if err != nil {
		return gateway.Chat{ID: channel, Kind: gateway.Channel}
	}
	return place
}

// Tells the host of a post its writer changed, as it stands now, or of one that was taken back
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

// Tells the host of a mark someone set on a post or took off it, in the channel of the post and the thread it is in, which the post read
// from the server tells
func (b *bot) reacted(r reaction, removed bool) {
	asking, cancel := context.WithTimeout(b.link.Context(), callLimit)
	defer cancel()
	var on post
	if err := b.call(asking, http.MethodGet, "/posts/"+url.PathEscape(r.Post), nil, &on); err != nil {
		b.link.Log().Debug().Str("post", r.Post).Err(err).Msg("The post a mark was set on could not be read")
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

// The thread a post is in, none for a post of the channel itself or one that can't be read
func (b *bot) threadOf(ctx context.Context, id string) string {
	var p post
	if id == "" || b.call(ctx, http.MethodGet, "/posts/"+url.PathEscape(id), nil, &p) != nil {
		return ""
	}
	return p.Root
}

// A name that calls someone in a post
var called = regexp.MustCompile(`(^|\s)@([a-zA-Z0-9._-]+)`)

// Hands a post people wrote to the host: the bot's own and the notes the server writes into a channel are left out. Edited says its
// writer changed it since it was first handed over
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
	// The name that calls the bot is no part of what the person asks, nor is the comma or colon that follows it at the start
	out.Text = strings.TrimLeft(called.ReplaceAllStringFunc(p.Message, func(mention string) string {
		if name := called.FindStringSubmatch(mention)[2]; strings.EqualFold(strings.TrimRight(name, "."), b.username) {
			out.Mentioned = true
			return called.FindStringSubmatch(mention)[1]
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

// The person of the id as the server knows them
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

// What every call of the server's API carries: the bot's token
func (b *bot) header() http.Header {
	return http.Header{"Authorization": {"Bearer " + b.token}}
}

// Calls the server's API with a JSON body, none for nil, the answer read into out. A call the server turns away for coming too often is
// made again once the wait it names is over, where that is soon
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

// How long the server asks to be left alone, for a call it turned away for coming too often: the seconds it names, at least one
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

// Wraps a refusal no later try mends, a channel or a post that is gone or one the bot may not write in, so the host gives the message up,
// and says how long the server asks to be left alone for a call it turned away for coming too often
func settled(err error) error {
	if wait, limited := throttled(err); limited {
		return fmt.Errorf("The Mattermost server takes no more calls of the bot for %s: %w", strs.Span(wait), err)
	}
	if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusNotFound) {
		var said struct {
			Message string `json:"message"`
		}
		json.Unmarshal([]byte(failed.Body), &said)
		return gateway.Refuse(fmt.Errorf("Mattermost refused it: %s", strs.Filled(said.Message, http.StatusText(failed.Status))))
	}
	return err
}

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

// What the server knows of a channel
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
