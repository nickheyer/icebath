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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	yuanbaoconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/yuanbao/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit is the maximum characters per Yuanbao message before the host splits longer replies.
const messageLimit = 4000

// HTTP, WebSocket request, and keepalive ping/pong timeouts and thresholds.
const (
	callLimit   = 15 * time.Second
	answerLimit = 30 * time.Second
	pingEvery   = 30 * time.Second
	pongLimit   = 10 * time.Second
	mostMissed  = 2
)

// Multi-frame incoming message merge window and chat ID prefixes.
const (
	gatherFor = 1500 * time.Millisecond
	group     = "group:"
	direct    = "direct:"
)

// Retryable sign-in error code and maximum sign-in attempts.
const (
	signAgain = 10099
	signTries = 4
)

// Group member pagination size and roster cache duration.
const (
	pageSize  = 200
	rosterFor = 5 * time.Minute
)

// WebSocket close codes indicating permanent failures (e.g. bot deleted or replaced by another client).
var fatalCloses = []int{4012, 4013, 4014, 4018, 4019, 4021}

// Typing heartbeat states sent to Yuanbao.
const (
	writing = 1
	written = 2
)

// Role assigned to the bot creator in group chats.
const owner = "owner"

const hint = "You are on Yuanbao (腾讯元宝), Tencent's assistant app. Markdown renders code blocks, tables, bold, and italic. To send a " +
	"file, put MEDIA:/absolute/path on its own line: images display inline and other files are sent as documents, up to 50 MB. Incoming " +
	"stickers appear as [emoji: name]. To send a sticker, search with yb_search_sticker and send with yb_send_sticker; never generate " +
	"an image instead. In a group, write @ followed by a member's name from yb_query_group_members to mention them."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:  yuanbaoconfig.Name,
		Title: "Yuanbao",
		About: "Your Tencent Yuanbao bot",
		Limit: messageLimit,
		Hint:  hint,
		// Group chat IDs include a colon; direct chat IDs may optionally carry a direct: prefix.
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

// reply holds a correlated WebSocket response frame.
type reply struct {
	head head
	data []byte
}

// gathered buffers split incoming frames from one sender until the flush timer fires.
type gathered struct {
	arrival int64
	frames  [][]byte
	timer   *time.Timer
}

// roster caches a group's member list and fetch timestamp.
type roster struct {
	members []member
	at      time.Time
}

// member represents a Yuanbao group member.
type member struct {
	ID, Name, Nick string
	Role           int64
}

// beating tracks the last typing refresh time for an active chat reply.
type beating struct {
	asked time.Time
}

// bot manages a profile's Yuanbao WebSocket connection and API client.
type bot struct {
	link                    *gateway.Link
	app, secret, api, route string
	socketURL               string
	client                  *http.Client
	token                   *wire.Token

	// Active WebSocket connection and write mutex.
	conn  *websocket.Conn
	write sync.Mutex
	// Serialize reading and rewriting held.json across timers and Close.
	keeping sync.Mutex

	mu sync.Mutex
	// Bot account ID and source returned at sign-in.
	id, source string
	// Pending request/response channels keyed by frame ID.
	pending map[string]chan reply
	// Split incoming message frames buffered by sender and group, numbered in arrival order.
	gathering map[string]*gathered
	arrivals  int64
	rosters   map[string]roster
	// Active typing heartbeat trackers keyed by chat ID.
	beating map[string]*beating
	// True once a direct chat has been recorded as the home chat.
	homed bool
	// Steering command names and aliases (lowercase, without leading slash).
	steering   map[string]bool
	closed     bool
	stop       context.CancelFunc
	delivering sync.WaitGroup
	done       chan struct{}
}

func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, app: strings.TrimSpace(cfg.GetString(yuanbaoconfig.AppID)),
		secret:    strings.TrimSpace(cfg.GetString(yuanbaoconfig.AppSecret)),
		api:       strings.TrimRight(strings.TrimSpace(cfg.GetString(yuanbaoconfig.APIDomain)), "/"),
		route:     strings.TrimSpace(cfg.GetString(yuanbaoconfig.RouteEnv)),
		socketURL: strings.TrimSpace(cfg.GetString(yuanbaoconfig.SocketURL)),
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
		// The frames an earlier connection held go to the gateway once it has admitted this one, and before any frame this one reads.
		// A connection the gateway closes without admitting it hands over nothing and closes the socket it never read.
		select {
		case <-link.Admitted():
			b.redispatch()
		case <-running.Done():
			conn.Close()
			return
		}
		first := conn
		err := wire.Keep(running, func(ctx context.Context) (*websocket.Conn, error) {
			if first != nil {
				conn := first
				first = nil
				return conn, nil
			}
			// Drop the cached token on reconnect because Yuanbao binds each token to one socket at a time.
			b.token.Drop()
			return b.dial(ctx)
		}, b.serve, func(err error, wait time.Duration) {
			link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("Yuanbao WebSocket disconnected; reconnecting")
		})
		if err != nil {
			link.Lost(err)
		}
	}()
	return b, nil
}

// stamp formats a timestamp in Beijing time (UTC+8) as required by Yuanbao sign-in.
func stamp(now time.Time) string {
	return now.In(time.FixedZone("", 8*3600)).Format("2006-01-02T15:04:05") + "+08:00"
}

// signature computes the HMAC-SHA256 request signature for Yuanbao sign-in.
func signature(nonce, timestamp, app, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(nonce + timestamp + app + secret))
	return hex.EncodeToString(mac.Sum(nil))
}

// system returns the OS name formatted for Yuanbao request headers.
func system() string {
	if runtime.GOOS == "windows" {
		return "win32"
	}
	return runtime.GOOS
}

// signIn fetches a short-lived auth token and bot identity from the Yuanbao HTTP API.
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
			return "", 0, fmt.Errorf("failed to request Yuanbao sign-in token: %w", err)
		}
		if answer.Code == signAgain && try < signTries {
			if !wire.Sleep(ctx, time.Second) {
				return "", 0, ctx.Err()
			}
			continue
		}
		if answer.Code != 0 || answer.Data.Token == "" {
			return "", 0, &wire.Fatal{Err: fmt.Errorf("Yuanbao rejected the bot app ID and secret: %s. Check them in /settings yuanbao.",
				strs.Filled(answer.Message, fmt.Sprintf("code %d", answer.Code)))}
		}
		b.mu.Lock()
		// Fall back to configured BotID if sign-in omits bot_id.
		b.id, b.source = strs.Filled(answer.Data.Bot, b.id), answer.Data.Source
		b.mu.Unlock()
		life := time.Duration(answer.Data.Duration) * time.Second
		if life <= 0 {
			life = time.Hour
		}
		return answer.Data.Token, life, nil
	}
}

// self returns the current bot ID and sign-in source.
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
	b.flush()
	b.delivering.Wait()
	return nil
}

// closedForGood wraps fatal WebSocket close errors as wire.Fatal so the reconnect loop stops.
func closedForGood(err error) error {
	closed, ok := errors.AsType[*websocket.CloseError](err)
	if !ok || !slices.Contains(fatalCloses, closed.Code) {
		return nil
	}
	return &wire.Fatal{Err: fmt.Errorf("Yuanbao closed the bot connection permanently: %s. Verify in the Yuanbao app that the bot still "+
		"exists and no other client is connected.", strs.Filled(closed.Text, fmt.Sprintf("code %d", closed.Code)))}
}

// dial connects the WebSocket and sends the auth-bind frame, retrying once with a fresh token on bind failure.
func (b *bot) dial(ctx context.Context) (*websocket.Conn, error) {
	for try := 0; ; try++ {
		token, err := b.token.Get(ctx)
		if err != nil {
			return nil, err
		}
		conn, err := wire.Dial(ctx, b.link.Env(), b.socketURL, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to open Yuanbao WebSocket: %w", err)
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
				return nil, fmt.Errorf("Yuanbao rejected the bot connection: %w", err)
			}
			h, body, ok := unframe(data)
			if kind != websocket.BinaryMessage || !ok || h.Type != asResponse || h.Command != cmdBind {
				continue
			}
			answer, _ := parse(body)
			if code := answer.number(1); code != 0 || answer.text(3) == "" {
				conn.Close()
				if try == 0 {
					// Token may have expired early; refresh and retry bind.
					b.token.Drop()
					break
				}
				return nil, fmt.Errorf("Yuanbao rejected the bot bind request: %s.", strs.Filled(answer.text(2), fmt.Sprintf("code %d", code)))
			}
			conn.SetReadDeadline(time.Time{})
			return conn, nil
		}
	}
}

// Error returned when another client connects the same Yuanbao bot and replaces this session.
var errKicked = errors.New("Another client connected the same Yuanbao bot and replaced this session. Stop the other client to keep this " +
	"bot connected.")

// fail clears the active WebSocket connection and closes all pending request waiters.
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

// send writes one binary frame to the active WebSocket connection.
func (b *bot) send(data []byte) error {
	b.write.Lock()
	defer b.write.Unlock()
	if b.conn == nil {
		return gateway.ErrOffline
	}
	b.conn.SetWriteDeadline(time.Now().Add(callLimit))
	return b.conn.WriteMessage(websocket.BinaryMessage, data)
}

// serve runs the WebSocket read loop and keepalive ping loop until error, kickout, or fatal close.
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
				// Closing the socket unblocks ReadMessage.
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
				return &wire.Fatal{Err: gateway.Contend(errKicked)}
			}
			if len(body) > 0 {
				b.gather(body)
			}
		}
	}
}

// request sends a request frame and waits for the correlated response frame.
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
		return reply{}, errors.New("Yuanbao request timed out.")
	}
}

// refusal represents an application-level error returned in a Yuanbao response frame.
type refusal struct {
	code int64
	said string
}

func (r *refusal) Error() string {
	return fmt.Sprintf("Yuanbao rejected the request (code %d): %s.", r.code, strs.Filled(r.said, "no reason given"))
}

// ask sends a proxy request and checks response status and return code.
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

// members returns cached or paginated group members from Yuanbao.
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

// Group summarizes Yuanbao group metadata.
type Group struct {
	Name           string
	Owner, OwnedBy string
	Members        int64
}

// Member describes a member of a Yuanbao group.
type Member struct {
	ID, Name, Kind string
}

// Member role IDs mapped to role names.
var kinds = []string{"unknown", "user", "yuanbao_ai", "bot"}

// Bot exposes Yuanbao group queries to the Yuanbao toolset.
type Bot interface {
	// Group returns metadata for the given group code.
	Group(ctx context.Context, code string) (Group, error)
	// Members lists all members of the given group code.
	Members(ctx context.Context, code string) ([]Member, error)
}

func (b *bot) Group(ctx context.Context, code string) (Group, error) {
	answer, err := b.ask(ctx, "query_group_info", message{}.text(1, code))
	if err != nil {
		return Group{}, err
	}
	info, ok := parse(answer.bytes(3))
	if !ok {
		return Group{}, errors.New("Yuanbao returned an empty group payload.")
	}
	return Group{Name: info.text(1), Owner: info.text(2), OwnedBy: info.text(3), Members: info.number(4)}, nil
}

func (b *bot) Members(ctx context.Context, code string) ([]Member, error) {
	// Bypass the roster cache so newly joined members appear immediately.
	b.mu.Lock()
	delete(b.rosters, code)
	b.mu.Unlock()
	listed := b.members(ctx, code)
	if listed == nil {
		return nil, errors.New("Failed to list Yuanbao group members.")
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

// Describe returns chat metadata, fetching the group title from Yuanbao for group chats.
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

// Menu records steering slash commands so non-owners can be blocked from running them in group chats.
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

// steers parses a leading slash command and reports whether it is a registered steering command.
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

// Command restricts steering commands in group chats to the bot owner.
func (b *bot) Command(_ context.Context, said gateway.Message) (string, bool) {
	word, steering := b.steers(said.Text)
	if said.Chat.Kind != gateway.Group || !steering || slices.Contains(said.From.Roles, owner) {
		return "", false
	}
	b.link.Log().Info().Str("chat", b.link.Hashed(said.Chat.ID)).Str("from", b.link.Hashed(said.From.ID)).Str("command", word).
		Msg("Rejected group steering command from non-owner")
	return "⚠️ /" + word + " is only available to the creator in private chat mode.", true
}

// home sets the default home chat for scheduled jobs when an allowed sender messages the bot (preferring direct chats over groups).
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
		b.link.Log().Warn().Str("chat", chat.ID).Err(err).Msg("Failed to persist Yuanbao home chat")
	}
}
