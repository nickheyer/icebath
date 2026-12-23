package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/image/draw"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/internal/images"
	simplexconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/simplex/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit caps characters per SimpleX message; longer replies are split by the host.
const messageLimit = 15000

// Command RPC timeout, inbound file wait limit, and WebSocket ping interval.
const (
	answerLimit = 30 * time.Second
	fileLimit   = 2 * time.Minute
	pingEvery   = 30 * time.Second
)

// group prefixes SimpleX group chat IDs.
const group = "group:"

// commandID prefixes correlation IDs for commands sent by icebath.
const commandID = "icebath-"

// thumbSide caps the largest dimension of inline image thumbnails.
const thumbSide = 128

// fetchLimit caps remote image downloads; outboxKept controls outbox file retention.
const (
	fetchLimit = 64 << 20
	outboxKept = 24 * time.Hour
)

const hint = "You are on SimpleX Chat. Use *bold*, _italic_, ~strikethrough~, and `code`. Keep replies conversational. To send a file, " +
	"put MEDIA:/absolute/path on its own line (images render inline, audio with [[audio_as_voice]] sends as a voice note, and other " +
	"files arrive as documents)."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:         simplexconfig.Name,
		IDFree:       true,
		Title:        "SimpleX",
		About:        "Your SimpleX Chat profile",
		VoiceFormat:  "m4a",
		VoiceLongest: 5 * time.Minute,
		Limit:        messageLimit,
		Render:       func(markdown string) string { return markup.Render(markdown, markup.Stars) },
		Hint:         hint,
		// SimpleX has no threads; pass trimmed contact or group ID directly.
		Address: func(address string) gateway.Chat { return gateway.Chat{ID: strings.TrimSpace(address)} },
		Access:  simplexconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(simplexconfig.SocketURL)) != ""
		},
		Connect: connect,
	})
}

// answer represents a simplex-chat WebSocket response or async event.
type answer struct {
	Type string `json:"type"`
	// Command error payload.
	Error json.RawMessage `json:"chatError"`
	// Inbound or newly created chat items.
	Items []entry `json:"chatItems"`
	// Single chat item used by older versions and file completion events.
	Single json.RawMessage `json:"chatItem"`
	// Top-level chatInfo when not nested inside chatItem.
	Info    *info `json:"chatInfo"`
	Request struct {
		ID int64 `json:"contactRequestId"`
	} `json:"contactRequest"`
	Transfer struct {
		File int64 `json:"fileId"`
	} `json:"rcvFileTransfer"`
	User struct {
		ID      int64   `json:"userId"`
		Profile profile `json:"profile"`
	} `json:"user"`
	Contacts []contact         `json:"contacts"`
	Groups   []json.RawMessage `json:"groups"`
	// Deleted message events and whether deleted locally by the user.
	Deletions []struct {
		Deleted entry `json:"deletedChatItem"`
	} `json:"chatItemDeletions"`
	Deleted *entry `json:"deletedChatItem"`
	ByUser  bool   `json:"byUser"`
	// Inbound reaction event payload.
	Reaction *struct {
		Info info `json:"chatInfo"`
		Set  struct {
			Direction direction `json:"chatDir"`
			Target    item      `json:"chatItem"`
			Emoji     struct {
				Emoji string `json:"emoji"`
			} `json:"reaction"`
		} `json:"chatReaction"`
	} `json:"reaction"`
	Added bool `json:"added"`
}

type profile struct {
	Name string `json:"displayName"`
	Full string `json:"fullName"`
}

type contact struct {
	ID      int64   `json:"contactId"`
	Name    string  `json:"localDisplayName"`
	Profile profile `json:"profile"`
}

type groupInfo struct {
	ID      int64   `json:"groupId"`
	Name    string  `json:"localDisplayName"`
	Profile profile `json:"groupProfile"`
}

// info identifies the direct contact or group chat.
type info struct {
	Type    string    `json:"type"`
	Contact contact   `json:"contact"`
	Group   groupInfo `json:"groupInfo"`
}

// entry pairs chatInfo with a chatItem.
type entry struct {
	Info info  `json:"chatInfo"`
	Item *item `json:"chatItem"`
	// True when triggered by an edit update.
	edited bool
}

// single parses a single chatItem from nested or top-level response fields.
func (a answer) single() entry {
	var nested entry
	if json.Unmarshal(a.Single, &nested) == nil && nested.Item != nil {
		return nested
	}
	var bare item
	if a.Info == nil || json.Unmarshal(a.Single, &bare) != nil {
		return entry{}
	}
	return entry{Info: *a.Info, Item: &bare}
}

// entries returns all chat items referenced by answer.
func (a answer) entries() []entry {
	if one := a.single(); one.Item != nil {
		return append(a.Items, one)
	}
	return a.Items
}

// direction identifies whether an item is outbound or inbound (and its group member).
type direction struct {
	Type   string `json:"type"`
	Member struct {
		// Member ID, local member ID, and optional direct contact ID.
		ID      string  `json:"memberId"`
		Local   int64   `json:"groupMemberId"`
		Contact int64   `json:"memberContactId"`
		Role    string  `json:"memberRole"`
		Name    string  `json:"localDisplayName"`
		Profile profile `json:"memberProfile"`
	} `json:"groupMember"`
}

// own reports whether the item was sent by this profile.
func (d direction) own() bool {
	return d.Type == "directSnd" || d.Type == "groupSnd"
}

// item represents a SimpleX chat item.
type item struct {
	Direction direction `json:"chatDir"`
	Meta      struct {
		ID      int64  `json:"itemId"`
		Time    string `json:"itemTs"`
		Created string `json:"createdAt"`
		// True when the profile was mentioned.
		Mention bool `json:"userMention"`
		// True when the item was edited.
		Edited bool `json:"itemEdited"`
	} `json:"meta"`
	Content struct {
		Type    string `json:"type"`
		Message struct {
			Type     string  `json:"type"`
			Text     string  `json:"text"`
			Duration float64 `json:"duration"`
			// Inline base64 thumbnail data URL.
			Preview string `json:"image"`
		} `json:"msgContent"`
	} `json:"content"`
	File *struct {
		ID     int64  `json:"fileId"`
		Name   string `json:"fileName"`
		Size   int64  `json:"fileSize"`
		Source struct {
			Path string `json:"filePath"`
		} `json:"fileSource"`
	} `json:"file"`
	Quoted *struct {
		ID      int64 `json:"itemId"`
		Content struct {
			Text string `json:"text"`
		} `json:"content"`
		Direction struct {
			Type string `json:"type"`
		} `json:"chatDir"`
	} `json:"quotedItem"`
}

// waiting holds an inbound message until its file transfer completes or times out.
type waiting struct {
	entry entry
	timer *time.Timer
}

// client manages a simplex-chat WebSocket connection.
type client struct {
	link    *gateway.Link
	address string
	accept  bool

	// Active WebSocket and write mutex.
	conn    *websocket.Conn
	writing sync.Mutex

	mu      sync.Mutex
	counter int
	// Pending command response channels keyed by corrId.
	pending map[string]chan answer
	// Deferred messages awaiting file transfer completion, keyed by fileId.
	files map[int64]*waiting
	// Active live/streaming message text keyed by item ID.
	live map[string]string
	// Active profile user ID and display name.
	id, name string
	// Configured file storage directory for relative paths.
	folder string
	// Cached update JSON format (wrapped vs bare) supported by this simplex-chat version.
	form int
	stop context.CancelFunc
	done chan struct{}
}

// connect dials the simplex-chat WebSocket and starts the event loop.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	c := &client{link: link, address: strings.TrimRight(strings.TrimSpace(link.Config.GetString(simplexconfig.SocketURL)), "/"),
		accept:  link.Config.GetBool(simplexconfig.AutoAccept),
		pending: map[string]chan answer{}, files: map[int64]*waiting{}, live: map[string]string{}, done: make(chan struct{})}
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
	running, stop := context.WithCancel(link.Context())
	c.stop = stop
	go func() {
		defer close(c.done)
		c.listen(running, conn)
	}()
	return c, nil
}

// dial connects to the configured simplex-chat WebSocket URL.
func (c *client) dial(ctx context.Context) (*websocket.Conn, error) {
	conn, err := wire.Dial(ctx, c.link.Env(), c.address, nil)
	if err != nil {
		return nil, fmt.Errorf("Cannot reach simplex-chat at %s: %w. Start simplex-chat -p with the configured port.",
			c.address, err)
	}
	return conn, nil
}

// listen reads from the WebSocket and reconnects with backoff on failure.
func (c *client) listen(ctx context.Context, conn *websocket.Conn) {
	for {
		began := time.Now()
		err := c.serve(ctx, conn)
		conn.Close()
		c.fail()
		if ctx.Err() != nil {
			return
		}
		for tries := 1; ; tries++ {
			if tries == 1 && time.Since(began) > time.Minute {
				tries = 0
			}
			wait := wire.Backoff(tries, time.Minute)
			c.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("simplex-chat WebSocket disconnected")
			if !wire.Sleep(ctx, wait) {
				return
			}
			if conn, err = c.dial(ctx); err == nil {
				break
			}
		}
	}
}

// fail unblocks all pending command waiters when the socket closes.
func (c *client) fail() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, waiting := range c.pending {
		close(waiting)
		delete(c.pending, id)
	}
}

// serve handles one WebSocket session, dispatching command replies and async events.
func (c *client) serve(ctx context.Context, conn *websocket.Conn) error {
	c.writing.Lock()
	c.conn = conn
	c.writing.Unlock()
	serving, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-serving.Done():
				// Close socket to unblock ReadJSON.
				conn.Close()
				return
			case <-ticker.C:
				c.writing.Lock()
				conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
				c.writing.Unlock()
			}
		}
	}()
	// Query active user identity and configure the profile files directory.
	go func() {
		if who, err := c.command(serving, "/user"); err == nil {
			c.mu.Lock()
			c.name = strs.Filled(who.User.Profile.Name, who.User.Profile.Full)
			if who.User.ID != 0 {
				c.id = strconv.FormatInt(who.User.ID, 10)
			}
			c.mu.Unlock()
		}
		folder := filepath.Join(c.link.Folder(), "files")
		if _, err := c.command(serving, "/_files_folder "+folder); err == nil {
			c.mu.Lock()
			c.folder = folder
			c.mu.Unlock()
		}
	}()
	alive := func(string) error { return conn.SetReadDeadline(time.Now().Add(3 * pingEvery)) }
	conn.SetPongHandler(alive)
	for {
		alive("")
		var frame struct {
			ID     string          `json:"corrId"`
			Answer json.RawMessage `json:"resp"`
		}
		if err := conn.ReadJSON(&frame); err != nil {
			return err
		}
		told, ok := unwrapped(frame.Answer)
		if !ok {
			continue
		}
		c.mu.Lock()
		waiting := c.pending[frame.ID]
		delete(c.pending, frame.ID)
		c.mu.Unlock()
		if waiting != nil {
			waiting <- told
			continue
		}
		// Ignore late replies for timed-out commands.
		if strings.HasPrefix(frame.ID, commandID) {
			continue
		}
		c.told(told)
	}
}

// unwrapped decodes simplex-chat responses, handling Either (Left/Right) wrappers.
func unwrapped(raw json.RawMessage) (answer, bool) {
	var either struct {
		Right json.RawMessage `json:"Right"`
		Left  json.RawMessage `json:"Left"`
	}
	if json.Unmarshal(raw, &either) == nil {
		switch {
		case len(either.Right) > 0:
			raw = either.Right
		case len(either.Left) > 0:
			return answer{Type: "chatCmdError", Error: either.Left}, true
		}
	}
	var told answer
	return told, json.Unmarshal(raw, &told) == nil
}

// command sends a simplex-chat command and awaits its correlated reply.
func (c *client) command(ctx context.Context, text string) (answer, error) {
	waiting := make(chan answer, 1)
	c.mu.Lock()
	c.counter++
	id := commandID + strconv.Itoa(c.counter)
	c.pending[id] = waiting
	c.mu.Unlock()
	c.writing.Lock()
	err := gateway.ErrOffline
	if c.conn != nil {
		c.conn.SetWriteDeadline(time.Now().Add(answerLimit))
		err = c.conn.WriteJSON(map[string]string{"corrId": id, "cmd": text})
	}
	c.writing.Unlock()
	if err != nil {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
		return answer{}, err
	}
	select {
	case got, ok := <-waiting:
		if !ok {
			return answer{}, gateway.ErrOffline
		}
		if strings.Contains(strings.ToLower(got.Type), "error") {
			var cause struct {
				Store struct {
					Type string `json:"type"`
				} `json:"storeError"`
			}
			json.Unmarshal(got.Error, &cause)
			return got, &refusal{said: strs.Line(string(got.Error)), store: cause.Store.Type}
		}
		return got, nil
	case <-ctx.Done():
	case <-time.After(answerLimit):
	}
	c.mu.Lock()
	delete(c.pending, id)
	c.mu.Unlock()
	if ctx.Err() != nil {
		return answer{}, ctx.Err()
	}
	return answer{}, errors.New("Timed out waiting for simplex-chat response.")
}

// refusal represents a simplex-chat command error.
type refusal struct {
	said string
	// The kind of store error simplex-chat reported, such as contactNotFound, or empty for any other error.
	store string
}

func (r *refusal) Error() string {
	return "SimpleX error: " + strs.Filled(r.said, "no reason given")
}

// told handles unsolicited simplex-chat events.
func (c *client) told(told answer) {
	switch told.Type {
	case "receivedContactRequest", "contactRequest":
		if c.accept && told.Request.ID != 0 {
			go c.command(c.link.Context(), "/_accept "+strconv.FormatInt(told.Request.ID, 10))
		}
	case "rcvFileDescrReady":
		// Accept incoming file transfers automatically.
		if told.Transfer.File != 0 {
			go c.command(c.link.Context(), "/freceive "+strconv.FormatInt(told.Transfer.File, 10))
		}
	case "newChatItems", "newChatItem":
		for _, one := range told.entries() {
			c.arrived(one)
		}
	case "chatItemUpdated":
		// Forward edited inbound messages.
		if one := told.single(); one.Item != nil && one.Item.Meta.Edited {
			one.edited = true
			c.arrived(one)
		}
	case "chatItemsDeleted", "chatItemDeleted":
		// Forward remote deletions, ignoring deletions initiated locally.
		if told.ByUser {
			return
		}
		gone := told.Deletions
		if told.Deleted != nil {
			gone = append(gone, struct {
				Deleted entry `json:"deletedChatItem"`
			}{*told.Deleted})
		}
		for _, one := range gone {
			c.withdrawn(one.Deleted)
		}
	case "chatItemReaction":
		c.reacted(told)
	case "rcvFileComplete":
		c.completed(told.single())
	case "rcvFileError", "rcvFileSndCancelled", "rcvFileCancelled":
		file := told.Transfer.File
		if one := told.single(); file == 0 && one.Item != nil && one.Item.File != nil {
			file = one.Item.File.ID
		}
		c.missed(file)
	}
}

// withdrawn emits a Withdrawn message event for a deleted item.
func (c *client) withdrawn(e entry) {
	one := e.Item
	if one == nil || one.Meta.ID == 0 || one.Direction.own() {
		return
	}
	var chat gateway.Chat
	switch e.Info.Type {
	case "direct":
		chat = gateway.Chat{ID: strconv.FormatInt(e.Info.Contact.ID, 10), Kind: gateway.Direct}
	case "group":
		chat = gateway.Chat{ID: group + strconv.FormatInt(e.Info.Group.ID, 10), Kind: gateway.Group}
	default:
		return
	}
	c.link.Receive(gateway.Message{ID: strconv.FormatInt(one.Meta.ID, 10), Chat: chat, Withdrawn: true})
}

// called selects display name, falling back to fullName and local name.
func called(local string, own profile) string {
	return strs.Filled(own.Name, own.Full, local)
}

// arrived forwards inbound messages, deferring items with pending file transfers.
func (c *client) arrived(e entry) {
	one := e.Item
	if one == nil || one.Direction.own() || one.Content.Type != "rcvMsgContent" {
		return
	}
	if file := one.File; file != nil && file.Source.Path == "" && file.ID != 0 {
		held := &waiting{entry: e}
		held.timer = time.AfterFunc(fileLimit, func() { c.missed(file.ID) })
		c.mu.Lock()
		c.files[file.ID] = held
		c.mu.Unlock()
		go c.command(c.link.Context(), "/freceive "+strconv.FormatInt(file.ID, 10))
		return
	}
	c.deliver(e, "")
}

// missed delivers a deferred message when its file transfer fails or times out, using any preview thumbnail.
func (c *client) missed(file int64) {
	c.mu.Lock()
	held := c.files[file]
	delete(c.files, file)
	c.mu.Unlock()
	if held == nil {
		return
	}
	held.timer.Stop()
	one := held.entry.Item
	if _, encoded, found := strings.Cut(one.Content.Message.Preview, ";base64,"); found {
		if small, err := base64.StdEncoding.DecodeString(encoded); err == nil {
			path := filepath.Join(c.link.Folder(), "files", "preview-"+strconv.FormatInt(one.Meta.ID, 10)+".jpg")
			if os.MkdirAll(filepath.Dir(path), 0o700) == nil && os.WriteFile(path, small, 0o600) == nil {
				one.File.Source.Path = path
				c.deliver(held.entry, "[Full image failed to arrive; using preview thumbnail]")
				return
			}
		}
	}
	c.deliver(held.entry, "[File transfer failed: "+strs.Filled(one.File.Name, "file")+" never arrived]")
}

// completed attaches the downloaded file path to its deferred message and delivers it.
func (c *client) completed(e entry) {
	if e.Item == nil || e.Item.File == nil {
		return
	}
	file := e.Item.File
	if file.Source.Path == "" {
		c.missed(file.ID)
		return
	}
	c.mu.Lock()
	held := c.files[file.ID]
	delete(c.files, file.ID)
	c.mu.Unlock()
	if held == nil {
		return
	}
	held.timer.Stop()
	held.entry.Item.File.Source.Path = file.Source.Path
	c.deliver(held.entry, "")
}

// placed extracts gateway Chat and Person from chatInfo and chatDir.
func placed(where info, dir direction) (gateway.Chat, gateway.Person, bool) {
	var chat gateway.Chat
	var from gateway.Person
	switch where.Type {
	case "direct":
		id := strconv.FormatInt(where.Contact.ID, 10)
		name := called(where.Contact.Name, where.Contact.Profile)
		chat, from = gateway.Chat{ID: id, Kind: gateway.Direct, Title: name}, gateway.Person{ID: id, Name: name}
	case "group":
		member := dir.Member
		chat = gateway.Chat{ID: group + strconv.FormatInt(where.Group.ID, 10), Kind: gateway.Group,
			Title: called(where.Group.Name, where.Group.Profile)}
		// Prefer contact ID when the group member is also a direct contact.
		from = gateway.Person{ID: member.ID, Name: called(member.Name, member.Profile)}
		if member.Contact != 0 {
			from.ID, from.Aliases = strconv.FormatInt(member.Contact, 10), []string{member.ID}
		}
		if from.ID == "" && member.Local != 0 {
			from.ID = "member:" + strconv.FormatInt(member.Local, 10)
		}
		if member.Role != "" {
			from.Roles = []string{member.Role}
		}
	default:
		return chat, from, false
	}
	return chat, from, from.ID != "" && from.ID != "0"
}

// reacted forwards non-self reaction events to the host.
func (c *client) reacted(told answer) {
	r := told.Reaction
	if r == nil || r.Set.Target.Meta.ID == 0 || r.Set.Emoji.Emoji == "" || r.Set.Direction.own() {
		return
	}
	chat, from, ok := placed(r.Info, r.Set.Direction)
	if !ok {
		return
	}
	c.link.Receive(gateway.Message{Chat: chat, From: from, Reaction: &gateway.Reaction{Message: strconv.FormatInt(r.Set.Target.Meta.ID, 10),
		Emoji: r.Set.Emoji.Emoji, Removed: !told.Added}})
}

// deliver constructs and emits a gateway.Message from a SimpleX entry.
func (c *client) deliver(e entry, note string) {
	one := e.Item
	chat, from, ok := placed(e.Info, one.Direction)
	if !ok {
		return
	}
	c.mu.Lock()
	own, folder := c.name, c.folder
	c.mu.Unlock()
	out := gateway.Message{ID: strconv.FormatInt(one.Meta.ID, 10), Chat: chat, From: from, Text: strings.TrimSpace(one.Content.Message.Text),
		Edited: e.edited}
	// Older SimpleX versions lack userMention; match @name as a fallback.
	out.Mentioned = chat.Kind == gateway.Direct || one.Meta.Mention ||
		own != "" && strings.Contains(strings.ToLower(out.Text), "@"+strings.ToLower(own))
	out.Time, _ = time.Parse(time.RFC3339Nano, strs.Filled(one.Meta.Time, one.Meta.Created))
	if quoted := one.Quoted; quoted != nil {
		mine := quoted.Direction.Type == "directSnd" || quoted.Direction.Type == "groupSnd"
		out.Reply = &gateway.Quote{ID: strconv.FormatInt(quoted.ID, 10), Text: quoted.Content.Text, Own: mine}
		out.Mentioned = out.Mentioned || mine
	}
	if file := one.File; file != nil && file.Source.Path != "" {
		path := file.Source.Path
		// Resolve relative paths against the configured files directory.
		if !filepath.IsAbs(path) && folder != "" {
			path = filepath.Join(folder, path)
		}
		name := strs.Filled(file.Name, filepath.Base(path))
		kind := gateway.KindOf(name)
		switch one.Content.Message.Type {
		case "image":
			kind = gateway.Image
		case "voice":
			kind = gateway.Voice
		case "video":
			kind = gateway.Video
		}
		out.Files = []gateway.File{{Kind: kind, Name: name, Size: file.Size, Seconds: one.Content.Message.Duration, Path: path}}
	}
	if note != "" {
		out.Text = strings.TrimSpace(out.Text + "\n" + note)
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	c.link.Receive(out)
}

// Identity returns the bot identity using the WebSocket address and user ID.
func (c *client) Identity() gateway.Person {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := ""
	if c.id != "" {
		id = c.address + "#" + c.id
	}
	return gateway.Person{ID: id, Name: strs.Filled(c.name, "SimpleX profile"), Bot: true}
}

func (c *client) Close() error {
	c.stop()
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
	}
	c.mu.Lock()
	for _, held := range c.files {
		held.timer.Stop()
	}
	c.mu.Unlock()
	return nil
}

// target converts a gateway.Chat ID to a SimpleX @contact or #group target.
func target(chat gateway.Chat) (string, error) {
	id, grouped := strings.CutPrefix(chat.ID, group)
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return "", gateway.Refuse(fmt.Errorf("Invalid SimpleX chat %q: use a numeric contact ID or group:<id>.", chat.ID))
	}
	if grouped {
		return "#" + id, nil
	}
	return "@" + id, nil
}

// settled wraps simplex-chat command refusals in gateway.Refuse. A contact or group the client no longer has is lost for good, so
// scheduled deliveries stop trying it until it is reached again.
func settled(err error) error {
	refused, ok := errors.AsType[*refusal](err)
	switch {
	case ok && (refused.store == "contactNotFound" || refused.store == "groupNotFound"):
		return gateway.RefuseGone(err)
	case ok:
		return gateway.Refuse(err)
	}
	return err
}

// post sends a composed SimpleX JSON message payload and returns its item ID.
func (c *client) post(ctx context.Context, chat gateway.Chat, composed map[string]any, growing bool) (string, error) {
	to, err := target(chat)
	if err != nil {
		return "", err
	}
	encoded, _ := json.Marshal([]map[string]any{composed})
	live := ""
	if growing {
		live = " live=on"
	}
	got, err := c.command(ctx, "/_send "+to+live+" json "+string(encoded))
	if err != nil {
		return "", settled(err)
	}
	for _, posted := range got.entries() {
		if posted.Item != nil && posted.Item.Meta.ID != 0 {
			return strconv.FormatInt(posted.Item.Meta.ID, 10), nil
		}
	}
	return "", nil
}

// Send delivers text (with live streaming when Growing) and file attachments.
func (c *client) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	add := func(id string, err error) error {
		if err == nil && id != "" {
			sent.IDs = append(sent.IDs, id)
		}
		return err
	}
	if out.Text != "" {
		composed := map[string]any{"msgContent": map[string]string{"type": "text", "text": out.Text}}
		if quoted, err := strconv.ParseInt(out.Reply, 10, 64); err == nil {
			composed["quotedItemId"] = quoted
		}
		id, err := c.post(ctx, chat, composed, out.Growing)
		if add(id, err) != nil {
			return sent, err
		}
		if out.Growing && id != "" {
			c.mu.Lock()
			c.live[id] = out.Text
			c.mu.Unlock()
		}
	}
	for _, file := range out.Files {
		pictured := file.Kind == gateway.Image || file.Kind == gateway.Sticker || file.Kind == gateway.Animation
		path := file.Path
		// Stage local files in outbox so simplex-chat can read them asynchronously.
		if path != "" {
			kept, err := c.kept(path)
			if err != nil {
				return sent, err
			}
			path = kept
		}
		// Download remote images locally; send other remote URLs as text.
		if path == "" && pictured {
			if fetched, err := c.fetched(ctx, file); err == nil {
				path = fetched
			} else {
				c.link.Log().Info().Err(err).Msg("Failed to download remote image for SimpleX; sending URL as text")
			}
		}
		if path == "" {
			linked := map[string]any{"msgContent": map[string]string{"type": "text", "text": strings.TrimSpace(file.Caption + "\n" + file.URL)}}
			if err := add(c.post(ctx, chat, linked, false)); err != nil {
				return sent, err
			}
			continue
		}
		content := map[string]any{"type": "file", "text": file.Caption}
		switch {
		case pictured:
			if shown, small, err := c.prepared(path); err == nil {
				path, content = shown, map[string]any{"type": "image", "image": small, "text": file.Caption}
			}
		case file.Kind == gateway.Voice:
			content = map[string]any{"type": "voice", "text": file.Caption, "duration": int(file.Seconds)}
		}
		// Include both filePath and fileSource.filePath for compatibility across simplex-chat versions.
		composed := map[string]any{"filePath": path, "fileSource": map[string]string{"filePath": path}, "msgContent": content}
		if err := add(c.post(ctx, chat, composed, false)); err != nil {
			return sent, err
		}
	}
	return sent, nil
}

// outbox returns the outgoing staging directory and prunes files older than outboxKept.
func (c *client) outbox() (string, error) {
	folder := filepath.Join(c.link.Folder(), "outbox")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", err
	}
	entries, _ := os.ReadDir(folder)
	for _, entry := range entries {
		if info, err := entry.Info(); err == nil && time.Since(info.ModTime()) > outboxKept {
			os.RemoveAll(filepath.Join(folder, entry.Name()))
		}
	}
	return folder, nil
}

// kept hardlinks or copies path into a unique outbox subdirectory, preserving its basename.
func (c *client) kept(path string) (string, error) {
	folder, err := c.outbox()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(folder, strs.Random(8))
	if err := os.Mkdir(dir, 0o700); err != nil {
		return "", err
	}
	kept := filepath.Join(dir, filepath.Base(path))
	if os.Link(path, kept) == nil {
		return kept, nil
	}
	source, err := os.Open(path)
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	defer source.Close()
	out, err := os.OpenFile(kept, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		_, err = io.Copy(out, source)
		if closing := out.Close(); err == nil {
			err = closing
		}
	}
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return kept, nil
}

// fetched downloads a remote image into the outbox directory.
func (c *client) fetched(ctx context.Context, file gateway.File) (string, error) {
	body, size, err := c.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	defer body.Close()
	if size > fetchLimit {
		return "", fmt.Errorf("Image size %s exceeds the %s fetch limit.", strs.Size(float64(size)), strs.Size(fetchLimit))
	}
	folder, err := c.outbox()
	if err != nil {
		return "", err
	}
	name := filepath.Base(file.Name)
	if name == "." || name == string(filepath.Separator) {
		name = "picture"
	}
	path := filepath.Join(folder, strs.Random(8)+"-"+name)
	out, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	copied, err := io.Copy(out, io.LimitReader(body, fetchLimit+1))
	if closing := out.Close(); err == nil {
		err = closing
	}
	if err == nil && copied > fetchLimit {
		err = fmt.Errorf("Image size exceeds the %s fetch limit.", strs.Size(fetchLimit))
	}
	if err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// prepared converts unsupported image formats to PNG and generates a JPEG thumbnail data URL via the guarded images reader
// (which catches decoder panics and enforces images.MaxPixels). Regular files up to fetchLimit are processed, while others send as files.
func (c *client) prepared(path string) (string, string, error) {
	// Opening a named pipe waits for a writer, so the kind of file is checked before it is opened.
	if info, err := os.Stat(path); err != nil {
		return "", "", err
	} else if !info.Mode().IsRegular() {
		return "", "", errors.New("The path is not a regular file, so it cannot be shown inline.")
	}
	source, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() {
		return "", "", errors.New("The path is not a regular file, so it cannot be shown inline.")
	}
	if info.Size() > fetchLimit {
		return "", "", fmt.Errorf("The image is over the %s limit for showing inline.", strs.Size(fetchLimit))
	}
	// Sniff format from the first 512 bytes (all images.Sniff needs) to avoid reading non-image files into memory.
	head := make([]byte, 512)
	read, err := io.ReadFull(source, head)
	if err != nil && read == 0 {
		return "", "", err
	}
	mime := images.Sniff(head[:read])
	if mime == "" || mime == "image/svg+xml" {
		return "", "", errors.New("The file is not an image format that can be shown inline.")
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return "", "", err
	}
	data, err := io.ReadAll(io.LimitReader(source, fetchLimit+1))
	if err != nil {
		return "", "", err
	}
	if len(data) > fetchLimit {
		return "", "", fmt.Errorf("The image is over the %s limit for showing inline.", strs.Size(fetchLimit))
	}
	picture, err := images.Decode(data, mime)
	if err != nil {
		return "", "", err
	}
	if ending := strings.ToLower(filepath.Ext(path)); ending != ".png" && ending != ".jpg" && ending != ".jpeg" {
		folder, err := c.outbox()
		if err != nil {
			return "", "", err
		}
		converted := filepath.Join(folder, strs.Random(8)+"-"+strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))+".png")
		out, err := os.OpenFile(converted, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return "", "", err
		}
		err = png.Encode(out, picture)
		if closing := out.Close(); err == nil {
			err = closing
		}
		if err != nil {
			return "", "", err
		}
		path = converted
	}
	bounds := picture.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if longest := max(width, height); longest > thumbSide {
		width, height = max(width*thumbSide/longest, 1), max(height*thumbSide/longest, 1)
	}
	// Composite thumbnail onto a white background before JPEG encoding.
	small := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(small, small.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.CatmullRom.Scale(small, small.Bounds(), picture, bounds, draw.Over, nil)
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, small, &jpeg.Options{Quality: 70}); err != nil {
		return "", "", err
	}
	return path, "data:image/jpg;base64," + base64.StdEncoding.EncodeToString(encoded.Bytes()), nil
}

// Edit payload formats supported across simplex-chat versions.
const (
	wrapped = iota + 1
	bare
)

// update edits a message, probing and caching which JSON payload format simplex-chat accepts.
func (c *client) update(ctx context.Context, chat gateway.Chat, id, text string, growing bool) error {
	to, err := target(chat)
	if err != nil {
		return err
	}
	live := " live=off"
	if growing {
		live = " live=on"
	}
	content := map[string]string{"type": "text", "text": text}
	c.mu.Lock()
	known := c.form
	c.mu.Unlock()
	forms := []int{wrapped, bare}
	if known == bare {
		forms = []int{bare, wrapped}
	}
	for _, form := range forms {
		var encoded []byte
		if form == wrapped {
			encoded, _ = json.Marshal(map[string]any{"msgContent": content, "mentions": map[string]int{}})
		} else {
			encoded, _ = json.Marshal(content)
		}
		if _, err = c.command(ctx, "/_update item "+to+" "+id+live+" json "+string(encoded)); err == nil {
			c.mu.Lock()
			c.form = form
			c.mu.Unlock()
			return nil
		}
		// Only fall back to the alternate format on an uncached refusal.
		if _, refused := errors.AsType[*refusal](err); !refused || known == form {
			break
		}
	}
	return settled(err)
}

// Edit updates a sent message, keeping it live if still streaming.
func (c *client) Edit(ctx context.Context, chat gateway.Chat, id string, out gateway.Outgoing) error {
	c.mu.Lock()
	_, growing := c.live[id]
	if growing {
		c.live[id] = out.Text
	}
	c.mu.Unlock()
	return c.update(ctx, chat, id, out.Text, growing)
}

// Settle finalizes a live message with live=off.
func (c *client) Settle(ctx context.Context, chat gateway.Chat, id string) error {
	c.mu.Lock()
	text, growing := c.live[id]
	delete(c.live, id)
	c.mu.Unlock()
	if !growing {
		return nil
	}
	return c.update(ctx, chat, id, text, false)
}

// Delete broadcasts deletion of a sent message.
func (c *client) Delete(ctx context.Context, chat gateway.Chat, id string) error {
	to, err := target(chat)
	if err != nil {
		return err
	}
	c.mu.Lock()
	delete(c.live, id)
	c.mu.Unlock()
	_, err = c.command(ctx, "/_delete item "+to+" "+id+" broadcast")
	return settled(err)
}

func (c *client) mark(ctx context.Context, chat gateway.Chat, id, emoji, state string) error {
	to, err := target(chat)
	if err != nil {
		return err
	}
	reaction, _ := json.Marshal(map[string]string{"type": "emoji", "emoji": emoji})
	_, err = c.command(ctx, "/_reaction "+to+" "+id+" "+state+" "+string(reaction))
	return settled(err)
}

// React adds an emoji reaction to a message.
func (c *client) React(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return c.mark(ctx, chat, id, emoji, "on")
}

// Unreact removes an emoji reaction from a message.
func (c *client) Unreact(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return c.mark(ctx, chat, id, emoji, "off")
}

// Marks returns the emoji reactions supported by SimpleX.
func (c *client) Marks() []string {
	return []string{"👍", "👎", "😀", "😂", "😢", "❤", "🚀", "✅"}
}

// Chats lists direct contacts and groups.
func (c *client) Chats(ctx context.Context) ([]gateway.Chat, error) {
	var out []gateway.Chat
	contacts, err := c.command(ctx, "/contacts")
	if err != nil {
		return nil, err
	}
	for _, one := range contacts.Contacts {
		out = append(out, gateway.Chat{ID: strconv.FormatInt(one.ID, 10), Kind: gateway.Direct, Title: called(one.Name, one.Profile)})
	}
	groups, err := c.command(ctx, "/groups")
	if err != nil {
		return out, err
	}
	for _, raw := range groups.Groups {
		// Groups may appear as a bare object or a [groupInfo, member] tuple.
		var one groupInfo
		var pair []json.RawMessage
		if json.Unmarshal(raw, &pair) == nil && len(pair) > 0 {
			raw = pair[0]
		}
		if json.Unmarshal(raw, &one) == nil && one.ID != 0 {
			out = append(out, gateway.Chat{ID: group + strconv.FormatInt(one.ID, 10), Kind: gateway.Group, Title: called(one.Name, one.Profile)})
		}
	}
	return out, nil
}

// Describe returns chat metadata for a SimpleX contact or group ID.
func (c *client) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	if _, err := target(gateway.Chat{ID: id}); err != nil {
		return gateway.Chat{}, err
	}
	chat := gateway.Chat{ID: id, Kind: gateway.Direct}
	if strings.HasPrefix(id, group) {
		chat.Kind = gateway.Group
	}
	if chats, err := c.Chats(ctx); err == nil {
		for _, known := range chats {
			if known.ID == id {
				return known, nil
			}
		}
	}
	return chat, nil
}

// Confidential reports that a direct chat here reaches only the person in it (a chat with one contact; groups arrive as group chats), so /login may post a sign-in link and code
// there.
func (c *client) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
