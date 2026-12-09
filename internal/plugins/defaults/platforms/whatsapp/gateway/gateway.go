package gateway

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waCompanionReg"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waWa6"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	whatsappconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/nickheyer/icebath/v2/internal/speech"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// WhatsApp's limits: 4,096 characters in a message unless the profile sets another limit, 12 options in a poll, 100 characters in a poll
// option and 1,024 in a caption. The host splits a longer reply into several messages.
const (
	messageLimit = 4096
	mostChoices  = 12
	labelLimit   = 100
	captionLimit = 1024
)

// How many messages of late the device remembers, and how many of a chat it marks as read at most once an answer is written there
const (
	keptMessages = 2048
	unreadKept   = 100
)

// How long WhatsApp is waited on to be ready for linking a device, how many of its checks of the connection may go unanswered before
// the connection is taken for dead, and how often WhatsApp's library may fail to connect again on its own before the host makes the
// connection again
const (
	openLimit      = 30 * time.Second
	missedChecks   = 3
	reconnectTries = 5
)

// How long the newest build of WhatsApp Web is asked for, the phone of the account is waited on to upload a file again and a moving
// picture or a video may take to be made into one WhatsApp plays, and how much sooner than WhatsApp's window for changing a message a
// message is no longer changed
const (
	versionLimit = 15 * time.Second
	retryLimit   = time.Minute
	convertLimit = 2 * time.Minute
	editMargin   = time.Minute
)

const hint = "You are on WhatsApp. Standard Markdown is rewritten to WhatsApp's own marks: bold, italic, struck text, code and code " +
	"blocks show, headings become bold lines, links are written out with their address, and tables are shown as a block of plain text. " +
	"Keep replies short and conversational, because people read them on a phone. To mention someone, write @ and their name in the " +
	"chat, or @ and their phone number with its country code and no plus, such as @15551234567. To send a file, put " +
	"MEDIA:/absolute/path on its own line: images, audio and video show in the chat, a GIF plays as a moving picture, with " +
	"[[audio_as_voice]] an audio file is sent as a voice message, and other files arrive as documents."

// Registers WhatsApp with the chat apps. The speech of the computer, when there is any, is what makes a moving picture or a video into
// one WhatsApp plays
func Register(registry *gateway.Registry, sounds *speech.Speech) {
	looked := &builds{}
	registry.Register(gateway.Platform{
		Name:         whatsappconfig.Name,
		Title:        "WhatsApp",
		About:        "An account linked as a device",
		VoiceFormat:  "ogg",
		Limit:        messageLimit,
		LimitOf:      longest,
		Render:       func(markdown string) string { return clean(markup.Render(markdown, markup.Stars)) },
		Buttons:      true,
		LongestLabel: labelLimit,
		Hint:         hint,
		Access:       whatsappconfig.Shape,
		Ready:        func(cfg *config.Config) bool { return digits(cfg.GetString(whatsappconfig.PhoneNumber)) != "" },
		Connect: func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
			return connect(ctx, link, sounds, looked)
		},
	})
}

// The digits of a phone number, which is how WhatsApp names an account
func digits(number string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, number)
}

// The text without the characters WhatsApp shows as stray marks: those of no width are dropped, and spaces of other widths become plain
// spaces
func clean(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\u200b' || r == '\u2060' || r == '\u2063' || r == '\ufeff':
			return -1
		case r == '\u00a0' || r == '\u1680' || r == '\u180e' || r >= '\u2000' && r <= '\u200a' || r == '\u202f' ||
			r == '\u205f' || r == '\u3000':
			return ' '
		}
		return r
	}, text)
}

// A profile's device on a WhatsApp account
type device struct {
	link   *gateway.Link
	client *whatsmeow.Client
	db     *sql.DB
	// The speech of the computer, which makes a moving picture or a video into one WhatsApp plays, nil where it has none
	speech *speech.Speech
	// The build of WhatsApp Web the device presents, and whether the profile pins it in Web version
	build  store.WAVersionContainer
	pinned bool

	mu sync.Mutex
	// Messages of late, those that arrived and those the device sent, by their own ids, and those ids oldest first
	messages map[types.MessageID]*held
	order    []types.MessageID
	// What each chat brought since an answer was last written there, which showing that one is written marks as read
	unread map[string][]*held
	// What waits for the phone to upload a file again, by the id of the message the file came in
	retries map[types.MessageID][]chan *events.MediaRetry
	// Closed once WhatsApp is ready for a device that is not linked yet to ask for its code
	opened chan struct{}
	once   sync.Once
	// Whether WhatsApp signed the device in, and what connect is told of it until then
	up    atomic.Bool
	ready chan error
	// Sends one message at a time, each the gap the profile asks for after the one before, and when the last one went
	pace sync.Mutex
	last time.Time
}

// A message the device remembers: where and from whom it came and what it carried, as an answer that quotes it shows it and a file of it
// is fetched
type held struct {
	info    types.MessageInfo
	message *waE2E.Message
	// The device sent it itself
	posted bool
	// For a poll the device posted, what the digest of each choice sends back, and the digest each voter picked last
	choices map[string]string
	votes   map[string]string
	// The emoji each person set on it last, by the user
	marks map[string]string
}

// A device of the account whose keys the client holds, kept in the database
func newDevice(link *gateway.Link, client *whatsmeow.Client, db *sql.DB, sounds *speech.Speech) *device {
	return &device{link: link, client: client, db: db, speech: sounds, messages: map[types.MessageID]*held{},
		unread: map[string][]*held{}, retries: map[types.MessageID][]chan *events.MediaRetry{}, opened: make(chan struct{}),
		ready: make(chan error, 1)}
}

// The database of the device's keys, whatsapp.db in the folder, with its tables made or brought up to date by WhatsApp's library. The path
// is escaped, so a folder of any name opens the file in it
func keyStore(ctx context.Context, folder string, notes waLog.Logger) (*sql.DB, *sqlstore.Container, error) {
	uri, err := sqlitex.URI(filepath.Join(folder, "whatsapp.db"), "_pragma=foreign_keys(1)&_pragma=busy_timeout(10000)&"+
		"_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, nil, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return nil, nil, err
	}
	container := sqlstore.NewWithDB(db, "sqlite", notes)
	if err := container.Upgrade(ctx); err != nil {
		db.Close()
		return nil, nil, fmt.Errorf("The WhatsApp device's keys could not be opened: %w", err)
	}
	return db, container, nil
}

// Opens the device's keys, connects to WhatsApp with the build of WhatsApp Web that the profile pins or else the newest one and, when the
// device is not linked yet, asks for the code that links it and tells the person to type it on their phone
func connect(ctx context.Context, link *gateway.Link, sounds *speech.Speech, looked *builds) (gateway.Connection, error) {
	// A pin that is no build, as in a settings file edited by hand, ends the try before anything is opened: WhatsApp refuses a guessed
	// build again on every try
	build, pinned, err := whatsappconfig.Version(link.Config.GetString(whatsappconfig.WebVersion))
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(link.Folder(), 0o700); err != nil {
		return nil, err
	}
	notes := logged{log: link.Log()}
	db, container, err := keyStore(ctx, link.Folder(), notes.Sub("store"))
	if err != nil {
		return nil, err
	}
	keys, err := container.GetFirstDevice(ctx)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("The WhatsApp device's keys could not be read: %w", err)
	}
	prepare()
	presented := store.WAVersionContainer(build)
	if !pinned {
		presented = looked.current(ctx, link)
	}
	d := newDevice(link, whatsmeow.NewClient(keys, notes.Sub("client")), db, sounds)
	d.present(presented, pinned)
	link.Log().Info().Str("build", presented.String()).Bool("pinned", pinned).Msg("The WhatsApp device presents this build of WhatsApp Web")
	// WhatsApp is reached through the profile's proxy and authorities, and a message that could not be decrypted is asked of the phone
	d.client.SetWebsocketHTTPClient(link.Client(0))
	d.client.SetPreLoginHTTPClient(link.Client(0))
	d.client.SetMediaHTTPClient(link.Client(0))
	d.client.AutomaticMessageRerequestFromPhone = true
	d.client.AutoReconnectHook = d.reconnecting
	// On an account of the agent's own, people see that what they wrote reached it, as they see it of a phone that is online
	if link.Config.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf {
		d.client.SetForceActiveDeliveryReceipts(true)
	}
	d.client.AddEventHandler(d.event)
	unlinked := d.client.Store.ID == nil
	if err := d.client.Connect(); err != nil {
		db.Close()
		return nil, fmt.Errorf("WhatsApp could not be reached: %w", err)
	}
	if unlinked {
		if err := d.pair(ctx); err != nil {
			d.Close()
			return nil, err
		}
		// What becomes of the code is told to the host from here on, the connection being the host's while the user types it
		d.up.Store(true)
		return d, nil
	}
	// A linked device is connected once WhatsApp signed it in, which it may refuse, as for a device the account unlinked
	select {
	case err := <-d.ready:
		if err != nil {
			d.Close()
			return nil, err
		}
	case <-ctx.Done():
		d.Close()
		return nil, ctx.Err()
	case <-time.After(2 * openLimit):
		d.Close()
		return nil, errors.New("WhatsApp did not sign the device in. Check that the account's phone is online, then connect again.")
	}
	return d, nil
}

// What makes ready, once for every profile of this icebath, what WhatsApp's library keeps for the whole process
var prepared sync.Once

// Sets what every device of this icebath shows WhatsApp, before the first one connects: the name and the kind of browser that the list
// of linked devices shows. The build of WhatsApp Web is no part of it, as each device presents its own
func prepare() {
	prepared.Do(func() {
		store.SetOSInfo("icebath", [3]uint32{1, 0, 0})
		store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_CHROME.Enum()
	})
}

// The newest build of WhatsApp Web a lookup found, which the devices whose profile pins none present. WhatsApp refuses a build once it
// raises the oldest one it takes, so the build is looked up again each time a device connects, and a device WhatsApp refused finds the
// new build when it connects again
type builds struct {
	mu     sync.Mutex
	newest store.WAVersionContainer
}

// The build a device whose profile pins none presents: the newest build WhatsApp Web offers now. Where WhatsApp can't be asked, the
// newest one found before, and the build WhatsApp's library knows before any lookup found one
func (b *builds) current(ctx context.Context, link *gateway.Link) store.WAVersionContainer {
	asking, cancel := context.WithTimeout(ctx, versionLimit)
	defer cancel()
	// No build is found where the lookup fails
	found, err := whatsmeow.GetLatestVersion(asking, link.Client(versionLimit))
	build := b.learn(found)
	if err != nil && ctx.Err() == nil {
		link.Log().Warn().Err(err).Str("build", build.String()).
			Msg("The current WhatsApp Web build could not be looked up, so the device presents the newest build icebath knows")
	}
	return build
}

// Keeps the build a lookup found, nil for none, where it is newer than the one kept, and returns the build to present: the one kept, and
// the build WhatsApp's library knows while none is kept
func (b *builds) learn(found *store.WAVersionContainer) store.WAVersionContainer {
	b.mu.Lock()
	defer b.mu.Unlock()
	if found != nil && b.newest.LessThan(*found) {
		b.newest = *found
	}
	if b.newest.IsZero() {
		return store.GetWAVersion()
	}
	return b.newest
}

// Has the device present the build to WhatsApp, as the version of the app it says it is and, while it registers as a new device, as the
// hash of the build WhatsApp checks. The build goes on this device's own payload: WhatsApp's library keeps one build for the whole process,
// and each profile of this icebath presents the build it pins or the newest one
func (d *device) present(build store.WAVersionContainer, pinned bool) {
	d.build, d.pinned = build, pinned
	d.client.GetClientPayload = func() *waWa6.ClientPayload {
		payload := d.client.Store.GetClientPayload()
		payload.UserAgent.AppVersion = build.ProtoAppVersion()
		if pairing := payload.GetDevicePairingData(); pairing != nil {
			hash := build.Hash()
			pairing.BuildHash = hash[:]
		}
		return payload
	}
}

// What WhatsApp's refusal of the build the device presents comes to: a build the profile pins is the profile's to change, and the newest
// build is looked up again with the next try, which finds a newer one once WhatsApp Web offers it
func (d *device) outdated() error {
	if d.pinned {
		return fmt.Errorf("WhatsApp no longer takes the build %s set in Web version. Clear it or set a newer one.", d.build)
	}
	return fmt.Errorf("WhatsApp no longer takes the build %s. The newest build is looked up again with the next try. If WhatsApp keeps "+
		"refusing it, update icebath or set a newer build in Web version.", d.build)
}

// Asks WhatsApp for the code that links the device to the account of the profile's number, and tells the user where to type it
func (d *device) pair(ctx context.Context) error {
	// WhatsApp takes the request for a code only once it has offered the device its own way of linking. It may end the connection before
	// that instead, as for a build it no longer takes, which is said at once
	select {
	case <-d.opened:
	case err := <-d.ready:
		if err == nil {
			err = errors.New("WhatsApp did not get ready to link a device.")
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(openLimit):
		return errors.New("WhatsApp did not get ready to link a device.")
	}
	number := digits(d.link.Config.GetString(whatsappconfig.PhoneNumber))
	code, err := d.client.PairPhone(ctx, number, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		return fmt.Errorf("WhatsApp did not return a code for linking the device: %w. Check Number in /settings whatsapp.", err)
	}
	d.link.Tell(fmt.Sprintf("To link WhatsApp, open WhatsApp on the phone of +%s, go to Linked devices, Link a device, Link with phone "+
		"number instead, and type %s.", number, code))
	return nil
}

// Whether WhatsApp's library tries again to connect on its own after a try failed: a few times, then the host is told the connection
// fell, which it shows in the status of the app as it makes the connection again, each wait longer than the one before
func (d *device) reconnecting(err error) bool {
	if d.client.AutoReconnectErrors < reconnectTries {
		return true
	}
	d.lost(fmt.Errorf("WhatsApp could not be reached again: %w", err))
	return false
}

// Says the connection fell. WhatsApp tells of it on the line its events come in on, which closing the connection waits for, so the
// host hears of it apart from that line. Before the device was signed in, it is connect that hears of it, as the host would not
func (d *device) lost(err error) {
	if !d.up.Load() {
		select {
		case d.ready <- err:
		default:
		}
		return
	}
	go d.link.Lost(err)
}

// Why WhatsApp shuts an account out for a while, by the code it gives
var bans = map[events.TempBanReason]string{
	events.TempBanSentToTooManyPeople:    "it wrote to too many people who do not have it in their contacts",
	events.TempBanBlockedByUsers:         "too many people blocked it",
	events.TempBanCreatedTooManyGroups:   "it made too many groups with people who do not have it in their contacts",
	events.TempBanSentTooManySameMessage: "it sent the same message to too many people",
	events.TempBanBroadcastList:          "it sent too many messages to a broadcast list",
}

// Why WhatsApp shut the account out, and until when, as far as WhatsApp tells: the host connects again once the ban ends, as no try
// before then is let in
func banned(e *events.TemporaryBan) error {
	why, ok := bans[e.Code]
	if !ok {
		why = fmt.Sprintf("it may have broken the terms of WhatsApp, which gave code %d", int(e.Code))
	}
	if e.Expire <= 0 {
		return fmt.Errorf("WhatsApp shut the account out for a while, as %s.", why)
	}
	until := time.Now().Add(e.Expire)
	err := fmt.Errorf("WhatsApp shut the account out for %s, as %s. It is connected again once the ban ends, at %s.", strs.About(e.Expire),
		why, until.Format("Jan 2 15:04"))
	return &gateway.Later{Err: err, Until: until}
}

// One thing WhatsApp tells the device of
func (d *device) event(raw any) {
	switch e := raw.(type) {
	case *events.Connected:
		d.up.Store(true)
		select {
		case d.ready <- nil:
		default:
		}
	case *events.QR:
		d.once.Do(func() { close(d.opened) })
	case *events.PairSuccess:
		d.link.Tell("")
		d.link.Log().Info().Str("account", e.ID.User).Msg("The WhatsApp device is linked")
	case *events.PairError:
		d.lost(fmt.Errorf("WhatsApp linked the device, and its keys could not be kept: %w. A new code comes with the next try.", e.Error))
	case *events.Disconnected:
		// A linked device connects again on its own, and so does one that is not linked before WhatsApp offered it a way to link. One
		// that is not linked once its code was told was waiting for the code, which WhatsApp gives a few minutes to type
		if d.client.Store.ID == nil && d.up.Load() {
			d.link.Tell("")
			d.lost(errors.New("The code that links WhatsApp was not typed in time. A new one comes with the next try."))
		}
	case *events.ConnectFailure:
		if !e.Reason.IsLoggedOut() {
			d.lost(fmt.Errorf("WhatsApp would not open the connection: %s.", strs.Filled(e.Message, e.Reason.String())))
		}
	case *events.KeepAliveTimeout:
		if e.ErrorCount >= missedChecks {
			d.lost(errors.New("WhatsApp stopped answering."))
		}
	case *events.LoggedOut:
		// WhatsApp's library lets go of the keys of a device the account unlinked, so the next connection links a new one
		d.lost(errors.New("WhatsApp unlinked the device. A new code to link it comes with the next try."))
	case *events.StreamReplaced:
		d.lost(errors.New("Another program took over this WhatsApp device. Stop it, because a device can be open in only one place."))
	case *events.TemporaryBan:
		d.lost(banned(e))
	case *events.ClientOutdated:
		d.lost(d.outdated())
	case *events.Receipt:
		d.receipt(e)
	case *events.MediaRetry:
		d.retried(e)
	case *events.Message:
		d.arrived(e)
	}
}

// What became of messages the device sent, as WhatsApp tells it, a line of the connection's log for each word of it: delivered, read or
// played, and a warning for one WhatsApp's server could not take
func (d *device) receipt(e *events.Receipt) {
	became := map[types.ReceiptType]string{types.ReceiptTypeDelivered: "delivered", types.ReceiptTypeRead: "read",
		types.ReceiptTypePlayed: "played", types.ReceiptTypeServerError: "refused by the server"}[e.Type]
	if became == "" || e.IsFromMe {
		return
	}
	var ours []string
	d.mu.Lock()
	for _, id := range e.MessageIDs {
		if kept := d.messages[id]; kept != nil && kept.posted {
			ours = append(ours, string(id))
		}
	}
	d.mu.Unlock()
	if len(ours) == 0 {
		return
	}
	logger := d.link.Log().With().Str("chat", e.Chat.String()).Strs("messages", ours).Str("by", e.Sender.ToNonAD().String()).
		Time("at", e.Timestamp).Logger()
	if e.Type == types.ReceiptTypeServerError {
		logger.Warn().Msg("WhatsApp could not deliver a message the device sent")
		return
	}
	logger.Info().Msg("A sent message was " + became)
}

// The account the device is linked to, empty before it is
func (d *device) self() types.JID {
	if id := d.client.Store.ID; id != nil {
		return id.ToNonAD()
	}
	return types.JID{}
}

// The ids the account goes by: its phone number, and the id WhatsApp gave it where WhatsApp told the device
func (d *device) names() []string {
	var names []string
	if account := d.self(); account.User != "" {
		names = append(names, account.User)
	}
	if lid := d.client.Store.LID; !lid.IsEmpty() {
		names = append(names, lid.User)
	}
	return names
}

// Whether the id is the account's own
func (d *device) mine(jid types.JID) bool {
	return jid.User != "" && slices.Contains(d.names(), jid.User)
}

// The heading of answers as the profile has it, in the chat with oneself alone, where it tells the agent's words from the user's own;
// empty for none. The setting writes a line break as \n
func heading(cfg *config.Config) string {
	if cfg.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(cfg.GetString(whatsappconfig.ReplyPrefix), `\n`, "\n"))
}

// The most one message holds as the profile has it, with room kept for the heading put before each answer, as WhatsApp counts it
func longest(cfg *config.Config) int {
	most := cfg.GetInt(whatsappconfig.Longest)
	if above := heading(cfg); above != "" {
		return max(most-utf8.RuneCountInString(above)-1, most/2)
	}
	return most
}

// The id the host knows a message by: its own id and who sent it, which WhatsApp names a message by together
func messageID(id types.MessageID, sender types.JID) string {
	return string(id) + "|" + sender.ToNonAD().String()
}

// A message's own id and who sent it, from the id the host knows it by
func parseID(id string) (types.MessageID, types.JID) {
	own, sender, _ := strings.Cut(id, "|")
	jid, _ := types.ParseJID(sender)
	return types.MessageID(own), jid
}

// The id the host knows a message by that arrived or was sent before: the one it was handed over with where the device remembers it,
// otherwise its own id with the writer given
func (d *device) known(id types.MessageID, writer types.JID) string {
	d.mu.Lock()
	kept := d.messages[id]
	d.mu.Unlock()
	if kept != nil {
		return messageID(id, kept.info.Sender)
	}
	return messageID(id, writer)
}

// Remembers a message by its own id, the oldest forgotten once more are remembered than keptMessages. The lock held
func (d *device) keep(id types.MessageID, message *held) {
	if _, known := d.messages[id]; !known {
		d.order = append(d.order, id)
	}
	d.messages[id] = message
	for len(d.order) > keptMessages {
		delete(d.messages, d.order[0])
		d.order = d.order[1:]
	}
}

// Forgets a message, such as one that could not be sent. The lock held
func (d *device) forget(id types.MessageID) {
	delete(d.messages, id)
	d.order = slices.DeleteFunc(d.order, func(kept types.MessageID) bool { return kept == id })
}

// What WhatsApp tells of a chat: a group's subject, or the name a user goes by as the device knows it
func (d *device) Describe(ctx context.Context, chat string) (gateway.Chat, error) {
	jid, err := target(gateway.Chat{ID: chat})
	if err != nil {
		return gateway.Chat{}, err
	}
	if !d.client.IsLoggedIn() {
		return gateway.Chat{}, gateway.ErrOffline
	}
	asking, cancel := context.WithTimeout(ctx, d.link.Config.GetDuration(whatsappconfig.SendTimeout))
	defer cancel()
	if jid.Server == types.GroupServer {
		group, err := d.client.GetGroupInfo(asking, jid)
		if err != nil {
			return gateway.Chat{}, err
		}
		return gateway.Chat{ID: jid.String(), Kind: gateway.Group, Title: group.Name}, nil
	}
	place := gateway.Chat{ID: jid.String(), Kind: gateway.Direct}
	if known, err := d.client.Store.Contacts.GetContact(asking, jid); err == nil && known.Found {
		place.Title = strs.Filled(known.FullName, known.FirstName, known.PushName, known.BusinessName)
	}
	return place, nil
}

// The groups the account is in
func (d *device) Chats(ctx context.Context) ([]gateway.Chat, error) {
	groups, err := d.client.GetJoinedGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]gateway.Chat, 0, len(groups))
	for _, group := range groups {
		out = append(out, gateway.Chat{ID: group.JID.String(), Kind: gateway.Group, Title: group.Name})
	}
	return out, nil
}

// The account the device is linked to, by its push name, and a bot where the account is the agent's own rather than the user's
func (d *device) Identity() gateway.Person {
	account := d.self()
	if account.User == "" {
		return gateway.Person{}
	}
	who := gateway.Person{ID: account.User, Name: strs.Filled(d.client.Store.PushName, d.client.Store.BusinessName, "+"+account.User),
		Aliases: []string{"+" + account.User}, Bot: d.link.Config.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf}
	if lid := d.client.Store.LID; !lid.IsEmpty() {
		who.Aliases = append(who.Aliases, lid.String())
	}
	return who
}

// Closes the connection and the device's keys, which stay linked for the next time
func (d *device) Close() error {
	d.client.Disconnect()
	return d.db.Close()
}

// What WhatsApp's library says of its work, as lines of the connection's log: its warnings and errors, and its notes where the log is
// detailed
type logged struct {
	log *zerolog.Logger
	// Part of the library that speaks, such as its client or the store of its keys
	part string
}

func (l logged) Errorf(format string, args ...any) {
	l.log.Error().Str("part", l.part).Msgf(format, args...)
}

func (l logged) Warnf(format string, args ...any) {
	l.log.Warn().Str("part", l.part).Msgf(format, args...)
}

func (l logged) Infof(format string, args ...any) {
	l.log.Debug().Str("part", l.part).Msgf(format, args...)
}

func (l logged) Debugf(string, ...any) {}

func (l logged) Sub(part string) waLog.Logger {
	return logged{log: l.log, part: strings.TrimPrefix(l.part+"/"+part, "/")}
}
