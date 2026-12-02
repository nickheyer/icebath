package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	yuanbaoconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/yuanbao/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a message holds
const messageLimit = 4000

// How long a call of Yuanbao's service and a request over the socket may take, how often the socket is checked, and how many checks
// may go unanswered before the socket counts as fallen
const (
	callLimit   = 15 * time.Second
	answerLimit = 30 * time.Second
	pingEvery   = 30 * time.Second
	pongLimit   = 10 * time.Second
	mostMissed  = 2
)

// How long the parts of one message are waited for, which Yuanbao tells of one after another, what the id of a group's chat starts
// with, and what the address of a chat with one person may start with
const (
	gatherFor = 1500 * time.Millisecond
	group     = "group:"
	direct    = "direct:"
)

// What Yuanbao calls a failure of signing in that the next try may mend, and how often it is tried
const (
	signAgain = 10099
	signTries = 4
)

// Members of a group asked for at once, and how long the members asked for are taken as they were
const (
	pageSize  = 200
	rosterFor = 5 * time.Minute
)

// Codes the socket closes with that no later try mends, such as a bot another program connected or one that was removed
var fatalCloses = map[int]bool{4012: true, 4013: true, 4014: true, 4018: true, 4019: true, 4021: true}

// What the bot tells Yuanbao an answer is: being written, or done
const (
	writing = 1
	written = 2
)

// Role of whoever made the bot, which tells them apart from the other people of a group
const owner = "owner"

const hint = "You are on Yuanbao (腾讯元宝), Tencent's assistant app. Markdown renders: code blocks, tables, bold and italic. To send a " +
	"file, put MEDIA:/absolute/path on a line of its own: images show in the chat and other files arrive as documents, up to 50 MB. A " +
	"sticker a person sends reads as [emoji: name]. To send a sticker, find it with yb_search_sticker and send it with yb_send_sticker, " +
	"never as an image you made. In a group, write @ and a member's name to call them, as yb_query_group_members gives it."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:  yuanbaoconfig.Name,
		Title: "Yuanbao",
		About: "A bot of yours in Tencent Yuanbao",
		Limit: messageLimit,
		Hint:  hint,
		// The id of a group's chat has a colon in it, and Yuanbao has no threads for an address to name. A chat with one person may be
		// named with the word for it before the id, as the tools of Yuanbao name it
		Address: func(address string) gateway.Chat {
			return gateway.Chat{ID: strings.TrimPrefix(strings.TrimSpace(address), direct)}
		},
		Access: yuanbaoconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(yuanbaoconfig.AppID)) != "" && strings.TrimSpace(cfg.GetString(yuanbaoconfig.AppSecret)) != ""
		},
		Connect: connect,
	})
}

// What a request over the socket was answered with
type reply struct {
	head head
	data []byte
}

// The parts of one message that arrived so far, and what hands them on once no more come
type gathered struct {
	frames [][]byte
	timer  *time.Timer
}

// The members of a group as they were last asked for
type roster struct {
	members []member
	at      time.Time
}

// A member of a group: the id Yuanbao knows them by, what the group calls them, what they call themselves, and the kind of member
// Yuanbao numbers them as
type member struct {
	ID, Name, Nick string
	Role           int64
}

// An answer being written in a chat, and when the host last said it still is
type beating struct {
	asked time.Time
}

// A profile's bot in Yuanbao
type bot struct {
	link                    *gateway.Link
	app, secret, api, route string
	socketURL               string
	client                  *http.Client
	token                   *wire.Token

	// The socket that is open, and what keeps two frames from being written at once
	conn  *websocket.Conn
	write sync.Mutex

	mu sync.Mutex
	// Who the bot is and what its sign-in says it signs in as, as Yuanbao named them
	id, source string
	// What waits for an answer over the socket, by the id the request went out under
	pending map[string]chan reply
	// Parts of messages still being gathered, by who wrote them and where
	gathering map[string]*gathered
	rosters   map[string]roster
	// Chats an answer is being written in, by their ids
	beating map[string]*beating
	// A chat with one person was made the home chat, which no later chat takes the place of
	homed bool
	// Commands that steer the session, by every name each answers to, as the host last handed the commands of the profile
	steering map[string]bool
	stop     context.CancelFunc
	done     chan struct{}
}

func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, app: strings.TrimSpace(cfg.GetString(yuanbaoconfig.AppID)),
		secret:    strings.TrimSpace(cfg.GetString(yuanbaoconfig.AppSecret)),
		api:       strings.TrimRight(strs.Filled(strings.TrimSpace(cfg.GetString(yuanbaoconfig.APIDomain)), yuanbaoconfig.DefaultAPIDomain), "/"),
		route:     strings.TrimSpace(cfg.GetString(yuanbaoconfig.RouteEnv)),
		socketURL: strs.Filled(strings.TrimSpace(cfg.GetString(yuanbaoconfig.SocketURL)), yuanbaoconfig.DefaultSocketURL),
		id:        strings.TrimSpace(cfg.GetString(yuanbaoconfig.BotID)),
		client:    link.Client(0),
		pending:   map[string]chan reply{},
		gathering: map[string]*gathered{},
		rosters:   map[string]roster{},
		beating:   map[string]*beating{},
		done:      make(chan struct{})}
	b.token = &wire.Token{Fetch: b.signIn}
	conn, err := b.dial(ctx)
	if err != nil {
		if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
			return nil, fatal.Err
		}
		return nil, err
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
			// A new socket is bound with a new sign-in, as Yuanbao binds a token to one socket at a time
			b.token.Drop()
			return b.dial(ctx)
		}, b.serve, func(err error, wait time.Duration) {
			link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The connection to Yuanbao fell")
		})
		if err != nil {
			link.Lost(err)
		}
	}()
	return b, nil
}

// The time as Yuanbao's sign-in wants it, on Beijing's clock
func stamp(now time.Time) string {
	return now.In(time.FixedZone("", 8*3600)).Format("2006-01-02T15:04:05") + "+08:00"
}

// What signs a request for a token: the nonce, the time, the app's id and its secret, keyed by the secret
func signature(nonce, timestamp, app, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(nonce + timestamp + app + secret))
	return hex.EncodeToString(mac.Sum(nil))
}

// What the system icebath runs on is called in the headers Yuanbao reads
func system() string {
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}

// Signs the bot in with Yuanbao's service, which gives the token its socket and its files go by and says who the bot is
func (b *bot) signIn(ctx context.Context) (string, time.Duration, error) {
	header := http.Header{"X-AppVersion": {provider.Version()}, "X-OperationSystem": {system()}, "X-Instance-Id": {instance},
		"X-Bot-Version": {provider.Version()}}
	if b.route != "" {
		header.Set("X-Route-Env", b.route)
	}
	for try := 1; ; try++ {
		raw := make([]byte, 16)
		rand.Read(raw)
		nonce, timestamp := hex.EncodeToString(raw), stamp(time.Now())
		var answer struct {
			Code    int    `json:"code"`
			Message string `json:"msg"`
			Data    struct {
				Token    string  `json:"token"`
				Bot      string  `json:"bot_id"`
				Source   string  `json:"source"`
				Duration float64 `json:"duration"`
			} `json:"data"`
		}
		calling, cancel := context.WithTimeout(ctx, callLimit)
		err := wire.JSON(calling, b.client, http.MethodPost, b.api+"/api/v5/robotLogic/sign-token", header, map[string]string{"app_key": b.app,
			"nonce": nonce, "signature": signature(nonce, timestamp, b.app, b.secret), "timestamp": timestamp}, &answer)
		cancel()
		if err != nil {
			return "", 0, fmt.Errorf("Yuanbao could not be asked to sign the bot in: %w", err)
		}
		if answer.Code == signAgain && try < signTries {
			if !wire.Sleep(ctx, time.Second) {
				return "", 0, ctx.Err()
			}
			continue
		}
		if answer.Code != 0 || answer.Data.Token == "" {
			return "", 0, &wire.Fatal{Err: fmt.Errorf("Yuanbao does not take the bot's app id and secret: %s. Check them in /settings yuanbao.",
				strs.Filled(answer.Message, fmt.Sprintf("code %d", answer.Code)))}
		}
		b.mu.Lock()
		// The account the sign-in names is the bot, and the one the settings name stands for a bot whose sign-in names none
		b.id, b.source = strs.Filled(answer.Data.Bot, b.id), answer.Data.Source
		b.mu.Unlock()
		life := time.Duration(answer.Data.Duration) * time.Second
		if life <= 0 {
			life = time.Hour
		}
		return answer.Data.Token, life, nil
	}
}

// Who the bot is and what its sign-in says it signs in as, empty while the sign-in said nothing of it
func (b *bot) self() (id, source string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.id, b.source
}

func (b *bot) Identity() gateway.Person {
	id, _ := b.self()
	return gateway.Person{ID: id, Name: "Yuanbao bot", Bot: true}
}

func (b *bot) Close() error {
	b.stop()
	select {
	case <-b.done:
	case <-time.After(5 * time.Second):
	}
	b.mu.Lock()
	for _, held := range b.gathering {
		held.timer.Stop()
	}
	b.mu.Unlock()
	return nil
}

// The end of a socket Yuanbao closed for a reason no later try mends, nil for an end of any other kind
func closedForGood(err error) error {
	closed, ok := errors.AsType[*websocket.CloseError](err)
	if !ok || !fatalCloses[closed.Code] {
		return nil
	}
	return &wire.Fatal{Err: fmt.Errorf("Yuanbao closed the bot's connection for good: %s. Check in the Yuanbao app that the bot is still "+
		"there and that no other program connects it.", strs.Filled(closed.Text, fmt.Sprintf("code %d", closed.Code)))}
}

// Opens the socket and binds the bot to it with the token of its sign-in. A token Yuanbao no longer takes is asked for anew once
func (b *bot) dial(ctx context.Context) (*websocket.Conn, error) {
	for try := 0; ; try++ {
		token, err := b.token.Get(ctx)
		if err != nil {
			return nil, err
		}
		conn, err := wire.Dial(ctx, b.link.Env(), b.socketURL, nil)
		if err != nil {
			return nil, fmt.Errorf("The connection to Yuanbao could not be opened: %w", err)
		}
		conn.SetReadLimit(8 << 20)
		id, source := b.self()
		version := provider.Version()
		bind := message{}.text(1, "ybBot").nested(2, message{}.text(1, id).text(2, strs.Filled(source, "bot")).text(3, token)).
			nested(3, message{}.text(1, version).text(2, system()).text(10, instance).text(24, version)).text(5, b.route)
		greeting := frame(head{Type: asRequest, Command: cmdBind, Seq: next(), ID: strs.Random(24), Module: connAccess}, bind)
		conn.SetWriteDeadline(time.Now().Add(callLimit))
		if err := conn.WriteMessage(websocket.BinaryMessage, greeting); err != nil {
			conn.Close()
			return nil, err
		}
		conn.SetReadDeadline(time.Now().Add(callLimit))
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				conn.Close()
				if fatal := closedForGood(err); fatal != nil {
					return nil, fatal
				}
				return nil, fmt.Errorf("Yuanbao did not take the bot's connection: %w", err)
			}
			h, body, ok := unframe(data)
			if kind != websocket.BinaryMessage || !ok || h.Type != asResponse || h.Command != cmdBind {
				continue
			}
			answer, _ := parse(body)
			if code := answer.number(1); code != 0 || answer.text(3) == "" {
				conn.Close()
				if try == 0 {
					// The token may have run out early, so the bot signs in anew
					b.token.Drop()
					break
				}
				return nil, fmt.Errorf("Yuanbao did not bind the bot to its connection: %s.", strs.Filled(answer.text(2), fmt.Sprintf("code %d", code)))
			}
			conn.SetReadDeadline(time.Time{})
			return conn, nil
		}
	}
}

// Yuanbao took the bot's connection away for another, which no later try mends while the other stands
var errKicked = errors.New("Yuanbao handed the bot's connection to another program that connected the same bot. Stop that program so " +
	"icebath keeps the bot.")

// Fails everything that waits for an answer on a socket that is gone
func (b *bot) fail() {
	b.write.Lock()
	b.conn = nil
	b.write.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, waiting := range b.pending {
		close(waiting)
		delete(b.pending, id)
	}
}

// Writes one frame to the socket that is open
func (b *bot) send(data []byte) error {
	b.write.Lock()
	defer b.write.Unlock()
	if b.conn == nil {
		return gateway.ErrOffline
	}
	b.conn.SetWriteDeadline(time.Now().Add(callLimit))
	return b.conn.WriteMessage(websocket.BinaryMessage, data)
}

// Reads one socket until it fails: answers go to what waits for them, what Yuanbao tells of is gathered and handed on, and the socket
// is checked with a ping that Yuanbao answers. A socket Yuanbao closed for good, or handed to another program, ends the connection
func (b *bot) serve(ctx context.Context, conn *websocket.Conn) error {
	b.write.Lock()
	b.conn = conn
	b.write.Unlock()
	defer b.fail()
	serving, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		missed := 0
		for {
			select {
			case <-serving.Done():
				// Closing the socket ends the read that waits on it
				conn.Close()
				return
			case <-ticker.C:
				asking, cancel := context.WithTimeout(serving, pongLimit)
				_, err := b.request(asking, head{Type: asRequest, Command: cmdPing, Module: connAccess}, nil)
				cancel()
				if missed++; err == nil {
					missed = 0
				}
				if missed >= mostMissed {
					conn.Close()
					return
				}
			}
		}
	}()
	for {
		kind, data, err := conn.ReadMessage()
		if err != nil {
			if fatal := closedForGood(err); fatal != nil {
				return fatal
			}
			return err
		}
		h, body, ok := unframe(data)
		if kind != websocket.BinaryMessage || !ok {
			continue
		}
		switch h.Type {
		case asResponse:
			b.mu.Lock()
			waiting := b.pending[h.ID]
			delete(b.pending, h.ID)
			b.mu.Unlock()
			if waiting != nil {
				waiting <- reply{head: h, data: body}
			}
		case asPush:
			if h.Ack {
				b.send(frame(head{Type: asPushAck, Command: h.Command, Seq: next(), ID: h.ID, Module: h.Module}, nil))
			}
			if h.Command == cmdKickout {
				return &wire.Fatal{Err: errKicked}
			}
			if len(body) > 0 {
				b.gather(body)
			}
		}
	}
}

// Sends a request over the socket and waits for its answer
func (b *bot) request(ctx context.Context, h head, data []byte) (reply, error) {
	if h.ID == "" {
		h.ID = strs.Random(24)
	}
	h.Seq = next()
	waiting := make(chan reply, 1)
	b.mu.Lock()
	b.pending[h.ID] = waiting
	b.mu.Unlock()
	forget := func() {
		b.mu.Lock()
		delete(b.pending, h.ID)
		b.mu.Unlock()
	}
	if err := b.send(frame(h, data)); err != nil {
		forget()
		return reply{}, err
	}
	select {
	case got, ok := <-waiting:
		if !ok {
			return reply{}, gateway.ErrOffline
		}
		return got, nil
	case <-ctx.Done():
		forget()
		return reply{}, ctx.Err()
	case <-time.After(answerLimit):
		forget()
		return reply{}, errors.New("Yuanbao did not answer in time.")
	}
}

// Yuanbao answered a request with a failure
type refusal struct {
	code int64
	said string
}

func (r *refusal) Error() string {
	return fmt.Sprintf("Yuanbao refused the request with code %d: %s.", r.code, strs.Filled(r.said, "no reason given"))
}

// Asks Yuanbao's chat service one thing and reads its answer, which says in its first fields whether the request failed
func (b *bot) ask(ctx context.Context, command string, data []byte) (fields, error) {
	got, err := b.request(ctx, head{Type: asRequest, Command: command, Module: proxy}, data)
	if err != nil {
		return nil, err
	}
	answer, _ := parse(got.data)
	if got.head.Status != 0 {
		return nil, &refusal{code: got.head.Status, said: answer.text(2)}
	}
	if code := answer.number(1); code != 0 {
		return nil, &refusal{code: code, said: answer.text(2)}
	}
	return answer, nil
}

// The members of a group, asked of Yuanbao when they were not asked for lately: page after page, each where Yuanbao says the next one
// starts, until it says the list is complete or a page holds less than was asked for
func (b *bot) members(ctx context.Context, code string) []member {
	b.mu.Lock()
	known, ok := b.rosters[code]
	b.mu.Unlock()
	if ok && time.Since(known.at) < rosterFor {
		return known.members
	}
	var out []member
	for offset := int64(0); ; {
		answer, err := b.ask(ctx, "get_group_member_list", message{}.text(1, code).number(2, offset).number(3, pageSize))
		if err != nil {
			if ok {
				return known.members
			}
			return nil
		}
		page := answer.each(3)
		for _, one := range page {
			out = append(out, member{ID: one.text(1), Name: strs.Filled(one.text(5), one.text(2)), Nick: one.text(2), Role: one.number(3)})
		}
		next, complete := answer.number(4), answer.number(5) != 0
		if complete || len(page) == 0 || next <= offset && len(page) < pageSize {
			break
		}
		if next <= offset {
			next = offset + int64(len(page))
		}
		offset = next
	}
	b.mu.Lock()
	b.rosters[code] = roster{members: out, at: time.Now()}
	b.mu.Unlock()
	return out
}

// A group as Yuanbao tells of it: what it is called, who owns it and how many are in it
type Group struct {
	Name           string
	Owner, OwnedBy string
	Members        int64
}

// A member of a group: the id Yuanbao knows them by, what they are called there, and what kind of member they are, a person, Yuanbao's
// own assistant or a bot
type Member struct {
	ID, Name, Kind string
}

// What Yuanbao numbers the kinds of member as
var kinds = []string{"unknown", "user", "yuanbao_ai", "bot"}

// What the bot does beside chatting, which the agent's tools of Yuanbao ask of the profile's connection
type Bot interface {
	// What Yuanbao says of the group of the code
	Group(ctx context.Context, code string) (Group, error)
	// Everyone in the group of the code
	Members(ctx context.Context, code string) ([]Member, error)
}

func (b *bot) Group(ctx context.Context, code string) (Group, error) {
	answer, err := b.ask(ctx, "query_group_info", message{}.text(1, code))
	if err != nil {
		return Group{}, err
	}
	info, ok := parse(answer.bytes(3))
	if !ok {
		return Group{}, errors.New("Yuanbao said nothing of the group.")
	}
	return Group{Name: info.text(1), Owner: info.text(2), OwnedBy: info.text(3), Members: info.number(4)}, nil
}

func (b *bot) Members(ctx context.Context, code string) ([]Member, error) {
	// The members are asked for anew, so someone who just joined is among them
	b.mu.Lock()
	delete(b.rosters, code)
	b.mu.Unlock()
	listed := b.members(ctx, code)
	if listed == nil {
		return nil, errors.New("Yuanbao would not list the members of the group.")
	}
	out := make([]Member, 0, len(listed))
	for _, one := range listed {
		kind := "unknown"
		if one.Role >= 0 && int(one.Role) < len(kinds) {
			kind = kinds[one.Role]
		}
		out = append(out, Member{ID: one.ID, Name: one.Name, Kind: kind})
	}
	return out, nil
}

// What a group is called, as Yuanbao says
func (b *bot) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	code, grouped := strings.CutPrefix(id, group)
	if !grouped {
		return gateway.Chat{ID: id, Kind: gateway.Direct}, nil
	}
	chat := gateway.Chat{ID: id, Kind: gateway.Group}
	answer, err := b.ask(ctx, "query_group_info", message{}.text(1, code))
	if err != nil {
		return chat, err
	}
	if info, ok := parse(answer.bytes(3)); ok {
		chat.Title = info.text(1)
	}
	return chat, nil
}

// Keeps which commands of the profile steer the session, by every name each answers to, as the host hands them and again whenever they
// change, so that in a group only whoever made the bot gives those
func (b *bot) Menu(_ context.Context, commands []gateway.Command) error {
	steering := map[string]bool{}
	for _, one := range commands {
		if !one.Steers {
			continue
		}
		for _, name := range append([]string{one.Name}, one.Aliases...) {
			if name = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "/")); name != "" {
				steering[name] = true
			}
		}
	}
	b.mu.Lock()
	b.steering = steering
	b.mu.Unlock()
	return nil
}

// The word of the command the text starts with, in small letters and without its slash, and whether that command steers the session.
// Until the host handed the commands of the profile no command is known to steer, so every one goes on as it would
func (b *bot) steers(text string) (string, bool) {
	words := strings.Fields(text)
	if len(words) == 0 || !strings.HasPrefix(words[0], "/") {
		return "", false
	}
	word := strings.ToLower(words[0][1:])
	b.mu.Lock()
	defer b.mu.Unlock()
	return word, word != "" && b.steering[word]
}

// Refuses a command that steers the session of a group to anyone but whoever made the bot, who alone gives those there; every other
// command goes on
func (b *bot) Command(_ context.Context, said gateway.Message) (string, bool) {
	word, steering := b.steers(said.Text)
	if said.Chat.Kind != gateway.Group || !steering || slices.Contains(said.From.Roles, owner) {
		return "", false
	}
	b.link.Log().Info().Str("chat", said.Chat.ID).Str("from", said.From.ID).Str("command", word).
		Msg("A command that steers a group's session was refused to someone who did not make the bot")
	return "⚠️ /" + word + " is only available to the creator in private chat mode.", true
}

// Makes the chat the home chat, which the results of scheduled jobs go to, once someone the profile lets in writes to the bot there:
// a group's chat while there is none, and a chat with one person in the place of a group's. No later chat takes the place of a chat
// with one person
func (b *bot) home(chat gateway.Chat, from gateway.Person) {
	key := gatewayconfig.Home(yuanbaoconfig.Name)
	set := strings.TrimSpace(b.link.Config.GetString(key))
	b.mu.Lock()
	homed := b.homed
	b.mu.Unlock()
	if homed || set != "" && (!strings.HasPrefix(set, group) || chat.Kind != gateway.Direct) {
		return
	}
	if !b.link.Lets(chat, from) {
		return
	}
	if chat.Kind == gateway.Direct {
		b.mu.Lock()
		b.homed = true
		b.mu.Unlock()
	}
	if err := b.link.Config.Set(key, chat.ID); err != nil {
		b.link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("A chat could not be made the home chat")
	}
}
