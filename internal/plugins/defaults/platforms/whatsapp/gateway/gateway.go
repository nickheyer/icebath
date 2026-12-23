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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	whatsappconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/whatsapp/config"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// WhatsApp limits: 4,096 characters per text message (unless configured otherwise), 12 poll options, 100 characters per option, and 1,024 per caption.
const (
	messageLimit = 4096
	mostChoices  = 12
	labelLimit   = 100
	captionLimit = 1024
)

// Cache sizes for recent message IDs and unread messages marked on reply.
const (
	keptMessages = 2048
	unreadKept   = 100
)

// Pairing readiness timeout, missed keepalive threshold, and auto-reconnect retry limit.
const (
	openLimit      = 30 * time.Second
	missedChecks   = 3
	reconnectTries = 5
)

// Timeouts for version lookup, media re-upload, ffmpeg conversion, and message edit window safety margin.
const (
	versionLimit = 15 * time.Second
	retryLimit   = time.Minute
	convertLimit = 2 * time.Minute
	editMargin   = time.Minute
)

const hint = "You are on WhatsApp. Standard Markdown is converted to WhatsApp formatting: bold, italic, strikethrough, inline code, " +
	"and code blocks render; headings become bold lines; links include their URL; tables render as plain text blocks. Keep replies " +
	"short and conversational for mobile reading. To mention someone, write @ followed by their name or phone number with country code " +
	"and no plus sign (for example, @15551234567). To send a file, put MEDIA:/absolute/path on its own line: images, audio, and video " +
	"display inline, GIFs play as animations, [[audio_as_voice]] sends audio as a voice message, and other files are sent as documents."

// Register registers the WhatsApp platform and optionally configures ffmpeg media conversion via speech.
func Register(registry *gateway.Registry, sounds *speech.Speech) {
	looked := &builds{}
	registry.Register(gateway.Platform{
		Name:         whatsappconfig.Name,
		IDFree:       true,
		Title:        "WhatsApp",
		About:        "WhatsApp account linked as a device",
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

// digits strips non-digit characters from a phone number.
func digits(number string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, number)
}

// clean strips zero-width characters and normalizes non-ASCII spaces to regular spaces.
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

// device manages a profile's linked WhatsApp session.
type device struct {
	link   *gateway.Link
	client *whatsmeow.Client
	db     *sql.DB
	// Optional speech helper used for ffmpeg media conversion.
	speech *speech.Speech
	// WhatsApp Web version presented to the server and whether it was pinned in config.
	build  store.WAVersionContainer
	pinned bool

	mu sync.Mutex
	// Bounded FIFO cache of recent incoming and outgoing messages for quotes, media, and reactions.
	messages map[types.MessageID]*held
	order    []types.MessageID
	// Unread incoming messages per chat, marked read when typing begins.
	unread map[string][]*held
	// Pending media re-upload waiters keyed by message ID.
	retries map[types.MessageID][]chan *events.MediaRetry
	// Closed once WhatsApp signals QR readiness for unlinked pairing.
	opened chan struct{}
	once   sync.Once
	// Tracks login completion and notifies connect until the client connects.
	up    atomic.Bool
	ready chan error
	// Closed when linking ends (after Link.Lost on failure), implementing gateway.Pending.
	linked     chan struct{}
	linkedOnce sync.Once
	paired     atomic.Bool
	// Serializes outgoing sends with the configured per-message delay.
	pace sync.Mutex
	last time.Time
}

// Ready returns a channel closed when linking ends, after Lost on failure.
func (d *device) Ready() <-chan struct{} {
	return d.linked
}

// markReady closes the readiness channel once.
func (d *device) markReady() {
	d.linkedOnce.Do(func() { close(d.linked) })
}

// held caches a WhatsApp message for quote resolution, media fetching, poll tracking, and reaction tracking.
type held struct {
	info    types.MessageInfo
	message *waE2E.Message
	// True when sent by this device.
	posted bool
	// Option digest -> button data and voter JID -> last selected digest for polls sent by this device.
	choices map[string]string
	votes   map[string]string
	// Last reaction emoji per sender ID.
	marks map[string]string
}

// newDevice wraps an initialized whatsmeow client and key database.
func newDevice(link *gateway.Link, client *whatsmeow.Client, db *sql.DB, sounds *speech.Speech) *device {
	return &device{link: link, client: client, db: db, speech: sounds, messages: map[types.MessageID]*held{},
		unread: map[string][]*held{}, retries: map[types.MessageID][]chan *events.MediaRetry{}, opened: make(chan struct{}),
		ready: make(chan error, 1), linked: make(chan struct{})}
}

// keyStore opens and upgrades the SQLite device keystore at whatsapp.db inside folder using a properly escaped URI.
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
		return nil, nil, fmt.Errorf("failed to open WhatsApp device keys: %w", err)
	}
	return db, container, nil
}

// connect opens the device keystore, connects with the pinned or latest WhatsApp Web build, and initiates phone pairing if unlinked.
func connect(ctx context.Context, link *gateway.Link, sounds *speech.Speech, looked *builds) (gateway.Connection, error) {
	// Validate pinned build before opening any local state to avoid repeated server rejections.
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
		return nil, fmt.Errorf("failed to read WhatsApp device keys: %w", err)
	}
	prepare()
	presented := store.WAVersionContainer(build)
	if !pinned {
		presented = looked.current(ctx, link)
	}
	d := newDevice(link, whatsmeow.NewClient(keys, notes.Sub("client")), db, sounds)
	d.present(presented, pinned)
	link.Log().Info().Str("build", presented.String()).Bool("pinned", pinned).Msg("Presenting WhatsApp Web build")
	// Route connections through the profile HTTP client and enable automatic media re-requests from the phone.
	d.client.SetWebsocketHTTPClient(link.Client(0))
	d.client.SetPreLoginHTTPClient(link.Client(0))
	d.client.SetMediaHTTPClient(link.Client(0))
	d.client.AutomaticMessageRerequestFromPhone = true
	d.client.AutoReconnectHook = d.reconnecting
	// Send active delivery receipts in bot mode so senders see double ticks.
	if link.Config.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf {
		d.client.SetForceActiveDeliveryReceipts(true)
	}
	d.client.AddEventHandler(d.event)
	unlinked := d.client.Store.ID == nil
	if err := d.client.Connect(); err != nil {
		db.Close()
		return nil, fmt.Errorf("failed to connect to WhatsApp: %w", err)
	}
	if unlinked {
		if err := d.pair(ctx); err != nil {
			d.Close()
			return nil, err
		}
		// Delegate pairing status updates to the host while the user enters the code.
		d.up.Store(true)
		return d, nil
	}
	// Wait for login confirmation or rejection (for example, when the device was unlinked remotely).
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
		return nil, errors.New("WhatsApp did not finish signing in. Check that the phone is online and try again.")
	}
	d.markReady()
	return d, nil
}

// prepared ensures process-wide whatsmeow device properties are initialized once.
var prepared sync.Once

// prepare sets the client OS name and browser platform shown in WhatsApp linked devices.
func prepare() {
	prepared.Do(func() {
		store.SetOSInfo("icebath", [3]uint32{1, 0, 0})
		store.DeviceProps.PlatformType = waCompanionReg.DeviceProps_CHROME.Enum()
	})
}

// builds caches the newest WhatsApp Web version discovered across connects for unpinned profiles.
type builds struct {
	mu     sync.Mutex
	newest store.WAVersionContainer
}

// current fetches the latest WhatsApp Web build, falling back to the latest known or bundled version on error.
func (b *builds) current(ctx context.Context, link *gateway.Link) store.WAVersionContainer {
	asking, cancel := context.WithTimeout(ctx, versionLimit)
	defer cancel()
	// Failed lookups yield a nil version pointer.
	found, err := whatsmeow.GetLatestVersion(asking, link.Client(versionLimit))
	build := b.learn(found)
	if err != nil && ctx.Err() == nil {
		link.Log().Warn().Err(err).Str("build", build.String()).
			Msg("Failed to fetch current WhatsApp Web build; using latest known build")
	}
	return build
}

// learn updates the cached newest version when found is newer and returns the active build.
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

// present overrides the per-device WhatsApp Web version and pairing build hash without mutating global whatsmeow state.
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

// outdated formats an actionable error when WhatsApp rejects the presented client build.
func (d *device) outdated() error {
	if d.pinned {
		return fmt.Errorf("WhatsApp rejected the pinned build %s in Web version. Clear it or set a newer one.", d.build)
	}
	return fmt.Errorf("WhatsApp rejected the build %s. The next connection will fetch the latest build. If this persists, update icebath "+
		"or set a newer build in Web version.", d.build)
}

// pair waits for QR readiness, requests a phone-number pairing code, and prompts the user to enter it.
func (d *device) pair(ctx context.Context) error {
	// Wait for whatsmeow to emit a QR event or fail early (for example, due to an outdated client build).
	select {
	case <-d.opened:
	case err := <-d.ready:
		if err == nil {
			err = errors.New("WhatsApp did not become ready for device linking.")
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(openLimit):
		return errors.New("WhatsApp did not become ready for device linking.")
	}
	number := digits(d.link.Config.GetString(whatsappconfig.PhoneNumber))
	code, err := d.client.PairPhone(ctx, number, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
	if err != nil {
		return fmt.Errorf("failed to request WhatsApp linking code: %w. Check Number in /settings whatsapp.", err)
	}
	d.link.Tell(fmt.Sprintf("To link WhatsApp, open WhatsApp on the phone for +%s, go to Linked devices > Link a device > Link with phone "+
		"number instead, and enter %s.", number, code))
	return nil
}

// reconnecting controls whatsmeow auto-reconnect attempts before delegating reconnection to the host.
func (d *device) reconnecting(err error) bool {
	if d.client.AutoReconnectErrors < reconnectTries {
		return true
	}
	d.lost(fmt.Errorf("failed to reconnect to WhatsApp: %w", err))
	return false
}

// lost reports connection failure asynchronously so whatsmeow's event callback does not block Close.
// On an active link it calls Link.Lost before closing Ready so connect never promotes a failed pairing.
func (d *device) lost(err error) {
	if !d.up.Load() {
		select {
		case d.ready <- err:
		default:
		}
		return
	}
	go func() {
		d.link.Lost(err)
		d.markReady()
	}()
}

// bans returns the map from WhatsApp temporary ban codes to human-readable reasons.
var bans = sync.OnceValue(func() map[events.TempBanReason]string {
	return map[events.TempBanReason]string{
		events.TempBanSentToTooManyPeople:    "it messaged too many non-contacts",
		events.TempBanBlockedByUsers:         "too many users blocked it",
		events.TempBanCreatedTooManyGroups:   "it created too many groups with non-contacts",
		events.TempBanSentTooManySameMessage: "it sent the same message to too many recipients",
		events.TempBanBroadcastList:          "it sent too many broadcast messages",
	}
})

// banned formats a temporary ban error with its expiration time for host backoff.
func banned(e *events.TemporaryBan) error {
	why, ok := bans()[e.Code]
	if !ok {
		why = fmt.Sprintf("WhatsApp returned temporary ban code %d", int(e.Code))
	}
	if e.Expire <= 0 {
		return fmt.Errorf("WhatsApp temporarily banned the account because %s.", why)
	}
	until := time.Now().Add(e.Expire)
	err := fmt.Errorf("WhatsApp temporarily banned the account for %s because %s. Reconnecting when the ban expires at %s.", strs.About(e.Expire),
		why, until.Format("Jan 2 15:04"))
	return &gateway.Later{Err: err, Until: until}
}

// event handles incoming whatsmeow client events.
func (d *device) event(raw any) {
	switch e := raw.(type) {
	case *events.Connected:
		d.up.Store(true)
		select {
		case d.ready <- nil:
		default:
		}
		if d.paired.Load() {
			d.markReady()
		}
	case *events.QR:
		d.once.Do(func() { close(d.opened) })
	case *events.PairSuccess:
		d.paired.Store(true)
		d.link.Tell("")
		d.link.Log().Info().Str("account", e.ID.User).Msg("WhatsApp device linked")
	case *events.PairError:
		d.lost(fmt.Errorf("WhatsApp linked the device, but failed to save keys: %w. Reconnecting to generate a new code.", e.Error))
	case *events.Disconnected:
		// Linked devices auto-reconnect, and unlinked devices reconnect before pairing starts. Once a pairing code is shown, disconnect means the pairing window expired.
		if d.client.Store.ID == nil && d.up.Load() {
			d.link.Tell("")
			d.lost(errors.New("The WhatsApp linking code expired before it was entered. Reconnecting to generate a new one."))
		}
	case *events.ConnectFailure:
		if e.Reason.IsLoggedOut() {
			d.lost(fmt.Errorf("WhatsApp rejected the login: %s. Reconnecting to generate a new linking code.",
				strs.Filled(e.Message, e.Reason.String())))
		} else {
			d.lost(fmt.Errorf("WhatsApp connection failed: %s.", strs.Filled(e.Message, e.Reason.String())))
		}
	case *events.KeepAliveTimeout:
		if e.ErrorCount >= missedChecks {
			d.lost(errors.New("WhatsApp keepalive timed out."))
		}
	case *events.LoggedOut:
		// whatsmeow clears device keys on logout, so the next connection initiates re-pairing.
		d.lost(errors.New("WhatsApp unlinked the device. Reconnecting to generate a new linking code."))
	case *events.StreamReplaced:
		d.lost(gateway.Contend(errors.New("Another client replaced this WhatsApp session. Stop the other client because only one session " +
			"can be active.")))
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

// receipt logs delivery, read, played, and server-error receipts for messages sent by this device.
func (d *device) receipt(e *events.Receipt) {
	statusText := map[types.ReceiptType]string{types.ReceiptTypeDelivered: "delivered", types.ReceiptTypeRead: "read",
		types.ReceiptTypePlayed: "played", types.ReceiptTypeServerError: "rejected by server"}[e.Type]
	if statusText == "" || e.IsFromMe {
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
		logger.Warn().Msg("WhatsApp failed to deliver sent message")
		return
	}
	logger.Info().Msg("Sent message " + statusText)
}

// self returns the account JID without device suffix, or an empty JID if unlinked.
func (d *device) self() types.JID {
	if id := d.client.Store.ID; id != nil {
		return id.ToNonAD()
	}
	return types.JID{}
}

// names returns the account phone number and LID user parts.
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

// mine reports whether jid belongs to the linked account.
func (d *device) mine(jid types.JID) bool {
	return jid.User != "" && slices.Contains(d.names(), jid.User)
}

// heading returns the configured self-chat reply prefix with \n unescaped, or empty outside self-chat mode.
func heading(cfg *config.Config) string {
	if cfg.GetString(whatsappconfig.Mode) != whatsappconfig.ModeSelf {
		return ""
	}
	return strings.TrimSpace(strings.ReplaceAll(cfg.GetString(whatsappconfig.ReplyPrefix), `\n`, "\n"))
}

// longest returns the configured character limit per message, reserving space for the self-chat heading.
func longest(cfg *config.Config) int {
	most := cfg.GetInt(whatsappconfig.Longest)
	if above := heading(cfg); above != "" {
		return max(most-utf8.RuneCountInString(above)-1, most/2)
	}
	return most
}

// messageID combines a WhatsApp stanza ID and sender JID into a composite message ID.
func messageID(id types.MessageID, sender types.JID) string {
	return string(id) + "|" + sender.ToNonAD().String()
}

// parseID splits a composite message ID into its WhatsApp stanza ID and sender JID.
func parseID(id string) (types.MessageID, types.JID) {
	own, sender, _ := strings.Cut(id, "|")
	jid, _ := types.ParseJID(sender)
	return types.MessageID(own), jid
}

// known returns the composite message ID using the cached sender JID or falling back to writer.
func (d *device) known(id types.MessageID, writer types.JID) string {
	d.mu.Lock()
	kept := d.messages[id]
	d.mu.Unlock()
	if kept != nil {
		return messageID(id, kept.info.Sender)
	}
	return messageID(id, writer)
}

// keep stores a message in the bounded cache, evicting the oldest entry once full. Caller must hold d.mu.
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

// forget removes a message from the cache. Caller must hold d.mu.
func (d *device) forget(id types.MessageID) {
	delete(d.messages, id)
	d.order = slices.DeleteFunc(d.order, func(kept types.MessageID) bool { return kept == id })
}

// Describe returns the group subject or contact display name for a WhatsApp chat ID.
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

// Chats returns all joined WhatsApp groups.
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

// Identity returns the linked WhatsApp account identity.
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

// Close disconnects the WhatsApp client and closes the key database while preserving pairing credentials.
func (d *device) Close() error {
	d.client.Disconnect()
	return d.db.Close()
}

// logged adapts whatsmeow log output to zerolog.
type logged struct {
	log *zerolog.Logger
	// Subsystem name such as client or store.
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
