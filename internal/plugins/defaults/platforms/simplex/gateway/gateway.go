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
	_ "image/gif"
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
	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	simplexconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/simplex/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageLimit keeps a message under the SimpleX limit for one message. The host splits a longer reply into several messages.
const messageLimit = 15000

// How long a command waits for the program's answer, how long a file a user sent is waited on, and how often the socket is checked
const (
	answerLimit = 30 * time.Second
	fileLimit   = 2 * time.Minute
	pingEvery   = 30 * time.Second
)

// What the id of a group's chat starts with, before the number the program gives the group
const group = "group:"

// What the id of every command starts with, which tells an answer to one apart from what the program tells of on its own
const commandID = "icebath-"

// Longest side of the small picture a picture is sent with, which shows before the picture itself arrived
const thumbSide = 128

// Most bytes of a picture fetched from its address to be sent, and how long what was made to be sent stays in the outbox, which the
// program reads it from while it sends it
const (
	fetchLimit = 64 << 20
	outboxKept = 24 * time.Hour
)

const hint = "You are on SimpleX Chat. Its own marks are used: stars for bold, underscores for italic, tildes for struck text and " +
	"backticks for code. Keep replies conversational. To send a file, put MEDIA:/absolute/path on its own line: images show in the " +
	"chat, an audio file with [[audio_as_voice]] is sent as a voice message, and other files arrive as documents."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:         simplexconfig.Name,
		Title:        "SimpleX",
		About:        "Your SimpleX Chat profile",
		VoiceFormat:  "m4a",
		VoiceLongest: 5 * time.Minute,
		Limit:        messageLimit,
		Render:       func(markdown string) string { return markup.Render(markdown, markup.Stars) },
		Hint:         hint,
		// The id of a group's chat has a colon in it, and SimpleX has no threads for an address to name
		Address: func(address string) gateway.Chat { return gateway.Chat{ID: strings.TrimSpace(address)} },
		Access:  simplexconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(simplexconfig.SocketURL)) != ""
		},
		Connect: connect,
	})
}

// What the program answers a command with, or tells of on its own
type answer struct {
	Type string `json:"type"`
	// Why a command failed
	Error json.RawMessage `json:"chatError"`
	// What arrived, and what a send posted
	Items []entry `json:"chatItems"`
	// A single message, as older versions of the program tell of one and as a file that arrived names the message it belongs to
	Single json.RawMessage `json:"chatItem"`
	// Where a single message was written, of a version that says so beside the message rather than around it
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
	// Messages that were taken out of their chats, one alone as older versions of the program tell of it, and whether the profile's
	// own person took them out rather than whoever wrote them
	Deletions []struct {
		Deleted entry `json:"deletedChatItem"`
	} `json:"chatItemDeletions"`
	Deleted *entry `json:"deletedChatItem"`
	ByUser  bool   `json:"byUser"`
	// A mark someone set on a message or took off it: where, who, on which message and which emoji, and whether it was set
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

// Where a message was written
type info struct {
	Type    string    `json:"type"`
	Contact contact   `json:"contact"`
	Group   groupInfo `json:"groupInfo"`
}

// One message of a chat with where it was written
type entry struct {
	Info info  `json:"chatInfo"`
	Item *item `json:"chatItem"`
	// Its writer changed it since it was first handed over
	edited bool
}

// The single message an answer names: with where it was written around it, or beside it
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

// Every message an answer names
func (a answer) entries() []entry {
	if one := a.single(); one.Item != nil {
		return append(a.Items, one)
	}
	return a.Items
}

// Who wrote a message or set a mark: the profile itself, the contact of a chat with one person, or a member of a group
type direction struct {
	Type   string `json:"type"`
	Member struct {
		// What the group knows the member by, the number the program gives the member, and the number of the contact the member is
		// when the profile also talks to them alone
		ID      string  `json:"memberId"`
		Local   int64   `json:"groupMemberId"`
		Contact int64   `json:"memberContactId"`
		Role    string  `json:"memberRole"`
		Name    string  `json:"localDisplayName"`
		Profile profile `json:"memberProfile"`
	} `json:"groupMember"`
}

// Whether the profile itself wrote it
func (d direction) own() bool {
	return d.Type == "directSnd" || d.Type == "groupSnd"
}

// One message as the program keeps it
type item struct {
	Direction direction `json:"chatDir"`
	Meta      struct {
		ID      int64  `json:"itemId"`
		Time    string `json:"itemTs"`
		Created string `json:"createdAt"`
		// The message names the profile
		Mention bool `json:"userMention"`
		// Its writer changed it since it was sent
		Edited bool `json:"itemEdited"`
	} `json:"meta"`
	Content struct {
		Type    string `json:"type"`
		Message struct {
			Type     string  `json:"type"`
			Text     string  `json:"text"`
			Duration float64 `json:"duration"`
			// A small picture of a picture, which arrives with the message itself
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

// A message whose file is still on its way
type waiting struct {
	entry entry
	timer *time.Timer
}

// A profile's connection to the simplex-chat program
type client struct {
	link    *gateway.Link
	address string
	accept  bool

	// The socket that is open, and what keeps two commands from being written at once
	conn    *websocket.Conn
	writing sync.Mutex

	mu      sync.Mutex
	counter int
	// What waits for the program's answer, by the id the command went out under
	pending map[string]chan answer
	// Messages held back until their file arrived, by the file
	files map[int64]*waiting
	// Replies that are still being written, by the id their message is known by, each with its text as it stands
	live map[string]string
	// The number the program gives the profile, and what the profile is called
	id, name string
	// Folder the program was told to keep files in, which the paths it names are within. None for a program that took no such folder
	folder string
	// Which of the two forms the program takes a changed text in, once one was taken
	form int
	stop context.CancelFunc
	done chan struct{}
}

// Opens the socket of the program, which says whether it runs, and asks who the profile is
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

// Opens the socket of the program at the address the settings name
func (c *client) dial(ctx context.Context) (*websocket.Conn, error) {
	conn, err := wire.Dial(ctx, c.link.Env(), c.address, nil)
	if err != nil {
		return nil, fmt.Errorf("The simplex-chat program could not be reached at %s: %w. Start it with simplex-chat -p and its port.",
			c.address, err)
	}
	return conn, nil
}

// Hears on the socket until the connection ends, opening a new one after a wait each time it falls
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
			c.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The connection to the simplex-chat program fell")
			if !wire.Sleep(ctx, wait) {
				return
			}
			if conn, err = c.dial(ctx); err == nil {
				break
			}
		}
	}
}

// Fails everything that waits for an answer on a socket that is gone
func (c *client) fail() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, waiting := range c.pending {
		close(waiting)
		delete(c.pending, id)
	}
}

// Reads one socket until it fails: answers go to what waits for them, and what the program tells of on its own is acted on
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
				// Closing the socket ends the read that waits on it
				conn.Close()
				return
			case <-ticker.C:
				c.writing.Lock()
				conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
				c.writing.Unlock()
			}
		}
	}()
	// Who the profile is is asked apart from the read, which the answer comes through. The program is also told to keep the files people
	// send in the profile's own folder rather than among the user's downloads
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
		// The answer to a command that stopped waiting for it tells of nothing new
		if strings.HasPrefix(frame.ID, commandID) {
			continue
		}
		c.told(told)
	}
}

// What the program said, out of the wrapping some of its versions put around an answer and around a failure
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

// Sends the program a command and waits for its answer. An answer that says the command failed is a failure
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
			return got, &refusal{said: strs.Line(string(got.Error))}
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
	return answer{}, errors.New("The simplex-chat program did not answer in time.")
}

// The program answered that a command failed
type refusal struct{ said string }

func (r *refusal) Error() string {
	return "SimpleX refused it: " + strs.Filled(r.said, "no reason given")
}

// Acts on what the program tells of on its own: a message that arrived, a mark set on one, a file that arrived, or someone who asks to
// connect
func (c *client) told(told answer) {
	switch told.Type {
	case "receivedContactRequest", "contactRequest":
		if c.accept && told.Request.ID != 0 {
			go c.command(c.link.Context(), "/_accept "+strconv.FormatInt(told.Request.ID, 10))
		}
	case "rcvFileDescrReady":
		// A file whose description arrived is asked for, as the program fetches none by itself
		if told.Transfer.File != 0 {
			go c.command(c.link.Context(), "/freceive "+strconv.FormatInt(told.Transfer.File, 10))
		}
	case "newChatItems", "newChatItem":
		for _, one := range told.entries() {
			c.arrived(one)
		}
	case "chatItemUpdated":
		// A message its writer changed is handed over as it stands now. The program tells of its own messages changing too
		if one := told.single(); one.Item != nil && one.Item.Meta.Edited {
			one.edited = true
			c.arrived(one)
		}
	case "chatItemsDeleted", "chatItemDeleted":
		// A message its writer took out of the chat, or one that ran out of the time it was given, is gone for the agent too. What
		// the profile's own person cleared on this computer was not taken back by anyone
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

// Tells the host that a message someone wrote is gone from its chat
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

// What someone is called: the name the program knows them by, otherwise the one they gave themselves
func called(local string, own profile) string {
	return strs.Filled(own.Name, own.Full, local)
}

// Hands a message a user wrote to the host. One whose file is still on its way is held back until the file arrived, and goes
// without it when that takes too long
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

// Hands on the message of a file that will not arrive, with the small picture the message came with when it is a picture, and with a
// word on what is missing otherwise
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
				c.deliver(held.entry, "[The picture itself never arrived, so this is the small one it came with]")
				return
			}
		}
	}
	c.deliver(held.entry, "[The user sent "+strs.Filled(one.File.Name, "a file")+", which never arrived]")
}

// Hands on the message a file that just arrived belongs to, with where the file is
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

// The chat something was written in and who wrote it, false for a chat of a kind the host has none of or someone without an id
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
		// A member the profile also talks to alone is the same person in both places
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

// Hands the host a mark someone set on a message or took off it. The marks of the profile itself come to nothing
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

// Hands the host a message someone wrote, with the line given below its text, such as one that says what never arrived of it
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
	// A group names the profile by a mention, which older versions of SimpleX have none of but the name written out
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
		// The program names a file within the folder it was told to keep files in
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

// The profile of the program by the address of the program and its number there, which every program numbers from one. No id before the
// program said which profile it runs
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

// How a command names a chat: a contact by its number after an at sign, a group by its number after a hash
func target(chat gateway.Chat) (string, error) {
	id, grouped := strings.CutPrefix(chat.ID, group)
	if _, err := strconv.ParseInt(id, 10, 64); err != nil {
		return "", gateway.Refuse(fmt.Errorf("%q is not a SimpleX chat. A contact is written as its number, and a group as group: and its "+
			"number.", chat.ID))
	}
	if grouped {
		return "#" + id, nil
	}
	return "@" + id, nil
}

// Wraps a refusal of the program's, which no later try mends, so the host gives the message up
func settled(err error) error {
	if _, refused := errors.AsType[*refusal](err); refused {
		return gateway.Refuse(err)
	}
	return err
}

// Posts what a command composes and gives the ids of the messages it made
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

// Posts the message: its text, as a live message when it shows a reply that is still being written, then each file by its kind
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
		// The program reads a file after the message went, and the file a reply sends is a copy that goes once the post is done, so the
		// program is handed a name of the file's own in the outbox
		if path != "" {
			kept, err := c.kept(path)
			if err != nil {
				return sent, err
			}
			path = kept
		}
		// The program sends files of this computer alone: a picture with an address is fetched to be sent as one, and any other file
		// with an address, or a picture that could not be fetched, goes as that address under its caption
		if path == "" && pictured {
			if fetched, err := c.fetched(ctx, file); err == nil {
				path = fetched
			} else {
				c.link.Log().Info().Err(err).Msg("A picture could not be fetched to be sent, so its address is sent")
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
		// The program took the file's path under one name and now takes it under another, so it goes under both
		composed := map[string]any{"filePath": path, "fileSource": map[string]string{"filePath": path}, "msgContent": content}
		if err := add(c.post(ctx, chat, composed, false)); err != nil {
			return sent, err
		}
	}
	return sent, nil
}

// Folder of the profile what is made to be sent is kept in, made when missing, with what was made longer ago than the program takes
// to send it taken out, a folder of a file kept under its own name with it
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

// The file at the path under a name of its own in the outbox, kept there for as long as the program takes to send it, in a folder of its
// own so it keeps its name, which is the one the chat is shown: another name of the same file where the disk lets one be given, otherwise a
// copy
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

// Reads a picture from its address into the outbox, where the program can send it from
func (c *client) fetched(ctx context.Context, file gateway.File) (string, error) {
	body, size, err := c.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	defer body.Close()
	if size > fetchLimit {
		return "", fmt.Errorf("The picture is %s, more than the %s that is fetched to be sent.", strs.Size(float64(size)), strs.Size(fetchLimit))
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
		err = fmt.Errorf("The picture is more than the %s that is fetched to be sent.", strs.Size(fetchLimit))
	}
	if err != nil {
		os.Remove(path)
		return "", err
	}
	return path, nil
}

// A picture as the program sends it: the file itself, as a PNG in the outbox when it is of a kind SimpleX shows none of, and a small
// picture of it that shows before the picture arrived
func (c *client) prepared(path string) (string, string, error) {
	source, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	picture, _, err := image.Decode(source)
	source.Close()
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
	// The small picture is drawn on white, as it is kept in a form that has no see-through, and shrunk smoothly
	small := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(small, small.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	draw.CatmullRom.Scale(small, small.Bounds(), picture, bounds, draw.Over, nil)
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, small, &jpeg.Options{Quality: 70}); err != nil {
		return "", "", err
	}
	return path, "data:image/jpg;base64," + base64.StdEncoding.EncodeToString(encoded.Bytes()), nil
}

// The two forms the program takes a changed text in: with what it names beside it, as newer versions do, and on its own
const (
	wrapped = iota + 1
	bare
)

// Changes the text of a message, which stays live while the reply it shows is still being written. The program took the new text in
// two forms over its versions, so the other is tried when one is refused, and the one that was taken is kept to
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
		// Only a refusal says the form may be the wrong one, and a form that was taken before is the right one
		if _, refused := errors.AsType[*refusal](err); !refused || known == form {
			break
		}
	}
	return settled(err)
}

// Changes the text of a message the profile posted
func (c *client) Edit(ctx context.Context, chat gateway.Chat, id string, out gateway.Outgoing) error {
	c.mu.Lock()
	_, growing := c.live[id]
	if growing {
		c.live[id] = out.Text
	}
	c.mu.Unlock()
	return c.update(ctx, chat, id, out.Text, growing)
}

// Ends a live message whose reply took its last form, so SimpleX no longer shows it as being written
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

// Takes back a message the profile posted, for everyone in the chat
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

// Marks a message with the emoji, of the few SimpleX takes as marks
func (c *client) React(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return c.mark(ctx, chat, id, emoji, "on")
}

// Takes the profile's mark off a message
func (c *client) Unreact(ctx context.Context, chat gateway.Chat, id, emoji string) error {
	return c.mark(ctx, chat, id, emoji, "off")
}

// The emoji SimpleX takes as marks, which are all the host sets and names under its prompts
func (c *client) Marks() []string {
	return []string{"👍", "👎", "😀", "😂", "😢", "❤", "🚀", "✅"}
}

// The contacts and groups of the profile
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
		// A group comes on its own or first in a pair with how the profile takes part in it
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

// What a chat is: a group or a contact, as its id says, by the name the program knows it by where the program names it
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
