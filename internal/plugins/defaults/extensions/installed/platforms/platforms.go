// Chat apps the code of the extensions of a profile registers: each connects an account of the profile's on an app icebath has no
// adapter of its own for, and is asked over and over what arrived there. The settings list them while they are read, so listing starts
// nothing: the host of the chat apps starts the extensions of a profile as it connects the profile's apps
package platforms

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	extensionsconfig "github.com/nickheyer/icebath/v2/internal/extensions/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	sdkwire "github.com/nickheyer/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the chat apps of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.ChatApp{})

// How long one ask for what arrived may wait, and the shortest pause between two asks that brought nothing
const (
	pollLimit = 2 * time.Minute
	pollPause = 250 * time.Millisecond
)

// Largest file whose bytes go to the extension beside its path, for one that can't read the files of this computer
const inlineLimit = 8 << 20

// Most bytes of speech one ask carries, a longer piece going in several, and how long one such ask may take
const (
	speechPiece = 256 << 10
	speechLimit = 30 * time.Second
)

// Largest post of an app handed to its extension, and how long the extension may take to answer one, within what apps wait for an answer
const (
	postLimit = 32 << 20
	postWait  = 25 * time.Second
)

// Place of the sections of the chat apps of extensions among those of every chat app, after the apps of icebath's own
const order = 300

// Word of the grants of a manifest whose extension brings chat apps, and what one may do, as the user is told
const (
	grant = "chats"
	trust = "Connects a chat app to the agent: it reads every reply the agent writes there and says who wrote each message, which decides " +
		"who the agent answers."
)

type apps struct {
	host *extensions.Extensions
}

type sections struct {
	host *extensions.Extensions
}

func Register(registry *gateway.Registry, cfg *config.Config, kinds *extensions.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "chat app", Spec: &protocolv1.ChatApp{}, Grant: grant, Trust: trust,
		Private: true}}})
	host := kinds.Host()
	registry.Register(apps{host: host})
	cfg.Register(sections{host: host})
}

// What an extension registered as a chat app, with the extension that did and the name the app goes by
type registered struct {
	guest *extensions.Guest
	key   string
	spec  *protocolv1.ChatApp
	name  string
}

// Chat apps the guests registered, in their order: a name once, only a name a setting's key can hold, and none whose key a section or a
// setting of icebath's own has, such as a chat app of icebath's or the settings every chat app shares
func offered(cfg *config.Config, guests []*extensions.Guest) []registered {
	var out []registered
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.ChatApp](guest) {
			name := name(item.Key, item.Spec)
			if !config.Named(name) || taken[name] || cfg.Fixed(gatewayconfig.Platform(name)) {
				continue
			}
			taken[name] = true
			out = append(out, registered{guest: guest, key: item.Key, spec: item.Spec, name: name})
		}
	}
	return out
}

// Name of a chat app as its settings are keyed by: lower case, with what is no letter, digit or underscore taken out
func name(key string, spec *protocolv1.ChatApp) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			return r
		}
		return -1
	}, strings.ToLower(strings.TrimSpace(cmp.Or(spec.GetName(), key))))
}

// What of access a chat app of an extension has, as its registration says
func shape(name string, spec *protocolv1.ChatApp) access.Shape {
	return access.Shape{Env: gatewayconfig.Env(name), Groups: spec.GetGroups(), Mentions: spec.GetMentions(), Bots: spec.GetBots(),
		ID: spec.GetId(), Trusted: spec.GetTrusted()}
}

// What a user calls the app
func (r registered) title() string {
	return cmp.Or(r.spec.GetTitle(), r.name)
}

// What the app is, the extension it comes from where it says nothing of itself
func (r registered) about() string {
	return cmp.Or(r.spec.GetAbout(), "From the extension "+r.guest.Extension().Title())
}

// has lists the shared chat app settings that the app supports. An app that does not need any variables stays off until the user turns
// it on, because turning it on sets it up
func (r registered) has() gatewayconfig.Has {
	spec := r.spec
	has := gatewayconfig.Has{Reactions: spec.GetReacts(), ReactionsOn: spec.GetReacts() && spec.GetReactionsOn(), Silent: spec.GetSilent(),
		Threads: spec.GetThreads(), Off: len(spec.GetNeeds()) == 0, Quotes: spec.GetQuotes(), Private: spec.GetPrivate(), Tasks: spec.GetTasks(),
		Words: spec.GetWords(), Display: displays(spec.GetDisplay())}
	// A tier the settings have none of leaves the defaults every app has
	switch tier := strings.TrimSpace(spec.GetTier()); tier {
	case gatewayconfig.TierHigh, gatewayconfig.TierMedium, gatewayconfig.TierLow, gatewayconfig.TierMinimal:
		has.Tier = tier
	}
	return has
}

// The words each setting of how a chat shows the work on a reply may hold, for those that hold words
var allowed = map[string][]string{
	gatewayconfig.LeafProgress: {gatewayconfig.ProgressOff, gatewayconfig.ProgressNew, gatewayconfig.ProgressAll,
		gatewayconfig.ProgressVerbose, gatewayconfig.ProgressLog},
	gatewayconfig.LeafGrouping:       {gatewayconfig.ProgressTogether, gatewayconfig.ProgressApart},
	gatewayconfig.LeafLongRunning:    {gatewayconfig.LongOn, gatewayconfig.LongGeneric, gatewayconfig.LongOff},
	gatewayconfig.LeafReasoningStyle: {gatewayconfig.ReasoningCode, gatewayconfig.ReasoningQuote, gatewayconfig.ReasoningSubtext},
	gatewayconfig.LeafLiveStatus:     {gatewayconfig.StatusFull, gatewayconfig.StatusVerb, gatewayconfig.StatusOff},
	gatewayconfig.LeafFooterFields: {gatewayconfig.FooterModel, gatewayconfig.FooterServed, gatewayconfig.FooterContext,
		gatewayconfig.FooterLatency, gatewayconfig.FooterFolder},
}

// Settings of how a chat shows the work on a reply that are on or off
var switches = []string{gatewayconfig.LeafCleanup, gatewayconfig.LeafStreaming, gatewayconfig.LeafInterim, gatewayconfig.LeafBusyDetail,
	gatewayconfig.LeafSteerAck, gatewayconfig.LeafReasoning, gatewayconfig.LeafThinking, gatewayconfig.LeafFriendly,
	gatewayconfig.LeafQuietWarnings, gatewayconfig.LeafFooter, gatewayconfig.LeafTyping}

// displays returns the app's own defaults for how its chats show the work on a reply, each kept only where it is a valid value for its
// setting: on or off, one of the setting's words, the words shown while the agent thinks, or some of the footer fields.
func displays(given *structpb.Struct) map[string]any {
	out := map[string]any{}
	for leaf, value := range given.AsMap() {
		switch v := value.(type) {
		case bool:
			if slices.Contains(switches, leaf) {
				out[leaf] = v
			}
		case string:
			if leaf == gatewayconfig.LeafTypingText || leaf != gatewayconfig.LeafFooterFields && slices.Contains(allowed[leaf], v) {
				out[leaf] = v
			}
		case []any:
			fields := []string{}
			for _, one := range v {
				if field, ok := one.(string); ok && slices.Contains(allowed[gatewayconfig.LeafFooterFields], field) {
					fields = append(fields, field)
				}
			}
			if leaf == gatewayconfig.LeafFooterFields && len(fields) == len(v) {
				out[leaf] = fields
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Sections of the settings of the chat apps of the extensions of the profile that run now: whether each is on, where it delivers to,
// what of the settings every chat app shares it has, and who may write there
func (sections) Prefixes() []string {
	return []string{gatewayconfig.Key}
}

func (s sections) Sections(values *config.Config) []config.Section {
	var out []config.Section
	for _, app := range offered(values, s.host.Running(values.Profile())) {
		key, title := gatewayconfig.Platform(app.name), app.title()
		out = append(out, config.Section{Key: key, Parent: gatewayconfig.Key, Title: title, About: app.about(), Order: order,
			Settings: slices.Concat(gatewayconfig.Common(app.name, title, app.has()), access.Settings(key, shape(app.name, app.spec)))})
	}
	return out
}

// Chat apps of the extensions of the profile, each extension started first
func (a apps) Platforms(cfg *config.Config) []gateway.Platform {
	var out []gateway.Platform
	for _, app := range offered(cfg, a.host.Guests(cfg)) {
		out = append(out, app.platform())
	}
	return out
}

// The app as the host connects it
func (r registered) platform() gateway.Platform {
	spec, guest, key := r.spec, r.guest, r.key
	needs := spec.GetNeeds()
	out := gateway.Platform{Name: r.name, Title: r.title(), About: r.about(), Limit: int(spec.GetLimit()), Buttons: spec.GetButtons(),
		Hint: spec.GetHint(), Access: shape(r.name, spec), Soundless: soundless(spec)}
	out.VoiceFormat, out.VoiceLongest = gateway.VoiceFormat(spec.GetVoiceFormat()), spec.GetVoiceLongest().AsDuration()
	out.MostButtons, out.Lists = int(spec.GetMostButtons()), spec.GetChoiceLists()
	out.MostFiles, out.SharedThreads = int(spec.GetMostFiles()), spec.GetSharedThreads()
	out.Ready = func(cfg *config.Config) bool { return cfg != nil && extensions.Unset(cfg, needs) == "" }
	// Choices are pressed and picked from only where the profile set the app's variable for them, such as where the app's presses arrive
	if variable := strings.TrimSpace(spec.GetChoicesVariable()); variable != "" {
		buttons, most, lists := out.Buttons, out.MostButtons, out.Lists
		out.ChoicesOf = func(cfg *config.Config) (bool, int, bool) {
			on := strings.TrimSpace(cfg.Getenv(variable)) != ""
			return buttons && on, most, lists && on
		}
	}
	// The profile's value of the app's variable for the most a message holds goes before what the app registered
	if variable, limit := strings.TrimSpace(spec.GetLimitVariable()), out.Limit; variable != "" {
		out.LimitOf = func(cfg *config.Config) int {
			if n, err := strconv.Atoi(strings.TrimSpace(cfg.Getenv(variable))); err == nil && n >= 0 {
				return n
			}
			return limit
		}
	}
	switch spec.GetFormat() {
	case protocolv1.ChatFormat_CHAT_FORMAT_PLAIN:
		out.Render = rendered(markup.Plain)
	case protocolv1.ChatFormat_CHAT_FORMAT_HTML:
		out.Render = rendered(markup.HTML)
	case protocolv1.ChatFormat_CHAT_FORMAT_STARS:
		out.Render = rendered(markup.Stars)
	case protocolv1.ChatFormat_CHAT_FORMAT_TABLELESS:
		out.Render = rendered(markup.Tableless)
	case protocolv1.ChatFormat_CHAT_FORMAT_SLACK:
		out.Render = rendered(markup.Slack)
	case protocolv1.ChatFormat_CHAT_FORMAT_DISCORD:
		out.Render = rendered(markup.Discord)
	}
	switch spec.GetCount() {
	case protocolv1.ChatCount_CHAT_COUNT_UTF16:
		out.Measure = markup.UTF16
	case protocolv1.ChatCount_CHAT_COUNT_BYTES:
		out.Measure = markup.Bytes
	}
	// An address can't be cut at its first colon to tell the chat from the thread where the ids of chats hold colons
	if spec.GetColons() {
		out.Address = func(address string) gateway.Chat { return gateway.Chat{ID: strings.TrimSpace(address)} }
	}
	if signin := spec.GetSignIn(); signin != nil && strings.TrimSpace(signin.GetProvider()) != "" {
		out.SignIn = r.signIn(signin)
	}
	// The app's posts come to an address of its own too where a setting of the extension names one
	var listen string
	if setting := strings.TrimSpace(spec.GetListen()); spec.GetWebhook() && setting != "" && config.Named(setting) {
		listen = extensionsconfig.Of(guest.Extension().Name, setting)
	}
	out.Connect = func(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
		conn, err := connect(ctx, link, guest, key, spec)
		if err != nil || listen == "" {
			return conn, err
		}
		taker, ok := conn.(gateway.Webhook)
		if !ok {
			return conn, nil
		}
		if _, err := link.Serve(link.Config.GetString(listen), link.Written(listen), http.HandlerFunc(taker.Posted)); err != nil {
			conn.Close()
			return nil, err
		}
		return conn, nil
	}
	return out
}

// The app's sign-in at its provider as the profile's variables hold it, read only from variables the manifest names, so no key of the
// profile the user never let the extension read is handed to another feature
func (r registered) signIn(signin *protocolv1.ChatSignIn) func(cfg *config.Config) (gateway.SignIn, bool) {
	var readable []string
	if m := r.guest.Extension().Manifest; m != nil {
		readable = m.Readable()
	}
	provider, login := strings.ToLower(strings.TrimSpace(signin.GetProvider())), strings.TrimSpace(signin.GetLogin())
	return func(cfg *config.Config) (gateway.SignIn, bool) {
		read := func(variable string) string {
			if variable = strings.TrimSpace(variable); variable == "" || !slices.Contains(readable, variable) {
				return ""
			}
			return strings.TrimSpace(cfg.Getenv(variable))
		}
		out := gateway.SignIn{Provider: provider, Tenant: read(signin.GetTenantVariable()), Client: read(signin.GetClientVariable()),
			Secret: read(signin.GetSecretVariable()), Login: login}
		return out, out.Client != ""
	}
}

// Writes the Markdown of a reply the way the dialect's app shows it
func rendered(dialect markup.Dialect) func(markdown string) string {
	return func(markdown string) string { return markup.Render(markdown, dialect) }
}

// soundless reports whether recordings on the app are never heard: the app declares it, and does not play speech or join rooms, because
// an app that plays speech is heard regardless of its recording setting
func soundless(spec *protocolv1.ChatApp) bool {
	return spec.GetSoundless() && !spec.GetTalks() && !spec.GetRooms()
}

// Has the extension connect the account, and starts asking it what arrived
func connect(ctx context.Context, link *gateway.Link, guest asker, key string, spec *protocolv1.ChatApp) (gateway.Connection, error) {
	h := &hosted{link: link, guest: guest, key: key, spec: spec, done: make(chan struct{})}
	if running, ok := guest.(*extensions.Guest); ok {
		h.from = running.Extension().Title()
	}
	var connected protocolv1.ChatConnected
	if err := h.ask(ctx, &protocolv1.ChatConnect{}, &connected, 0); err != nil {
		return nil, err
	}
	if refused := strings.TrimSpace(connected.GetRefused()); refused != "" {
		return nil, later(h.named()+" refused to connect "+h.link.Platform.Title+": "+refused, connected.GetRetry().AsDuration())
	}
	h.identity = person(connected.GetIdentity())
	running, stop := context.WithCancel(link.Context())
	h.stop = stop
	go h.poll(running)
	// What the host does with a reply while it is written depends on what the app can do with a message it posted, and what it asks of
	// a prompt on whether the app marks messages
	e, d, r := editor{h}, deleter{h}, reactor{h}
	switch edits, deletes, reacts := spec.GetEdits(), spec.GetDeletes(), spec.GetReacts(); {
	case edits && deletes && reacts:
		return changingReacting{h, e, d, r}, nil
	case edits && deletes:
		return changing{h, e, d}, nil
	case edits && reacts:
		return editingReacting{h, e, r}, nil
	case deletes && reacts:
		return deletingReacting{h, d, r}, nil
	case edits:
		return editing{h, e}, nil
	case deletes:
		return deleting{h, d}, nil
	case reacts:
		return reacting{h, r}, nil
	}
	return h, nil
}

// The extension a chat app is asked through: started first when it does not run, or asked only while it runs
type asker interface {
	Call(ctx context.Context, kind, key string, request, result proto.Message, limit time.Duration) error
	Ask(ctx context.Context, kind, key string, request, result proto.Message, limit time.Duration) error
}

// A profile's account on a chat app an extension connects
type hosted struct {
	link  *gateway.Link
	guest asker
	key   string
	// What the app said of itself as its extension registered it, and what a user calls that extension
	spec     *protocolv1.ChatApp
	from     string
	identity gateway.Person
	stop     context.CancelFunc
	done     chan struct{}

	mu sync.Mutex
	// Answers to what the app asked, which go with the next ask of what arrived
	answers []*protocolv1.ChatAnswer
}

// Why a connection fell or was refused, with how long no try mends it where the app says
func later(why string, wait time.Duration) error {
	err := errors.New(strs.Full(why))
	if wait <= 0 {
		return err
	}
	return &gateway.Later{Err: err, Until: time.Now().Add(wait)}
}

// What an app may do beside what every app does, each given to a connection whose app registered it: change a message it posted, take
// one back, and mark messages with emoji
type (
	editor  struct{ *hosted }
	deleter struct{ *hosted }
	reactor struct{ *hosted }
)

// A connection of an app with some of those, as many kinds as there are sets of them
type (
	editing struct {
		*hosted
		editor
	}
	deleting struct {
		*hosted
		deleter
	}
	changing struct {
		*hosted
		editor
		deleter
	}
	reacting struct {
		*hosted
		reactor
	}
	editingReacting struct {
		*hosted
		editor
		reactor
	}
	deletingReacting struct {
		*hosted
		deleter
		reactor
	}
	changingReacting struct {
		*hosted
		editor
		deleter
		reactor
	}
)

// Asks the extension's chat app one thing
func (h *hosted) ask(ctx context.Context, request, result proto.Message, limit time.Duration) error {
	return h.guest.Call(ctx, kind, h.key, request, result, limit)
}

// Asks the extension over and over what arrived, until the connection ends: each message is handed to the host, a chat a user opened
// is readied, what the connection needs of the user is told, what the app asks is answered with the next ask, and a connection the
// extension says fell, or one whose extension failed, ends
func (h *hosted) poll(ctx context.Context) {
	defer close(h.done)
	for ctx.Err() == nil {
		var events protocolv1.ChatEvents
		h.mu.Lock()
		asked := &protocolv1.ChatPoll{Answers: h.answers}
		h.answers = nil
		h.mu.Unlock()
		began := time.Now()
		err := h.ask(ctx, asked, &events, pollLimit)
		if ctx.Err() != nil {
			return
		}
		// An extension that failed, or ended and started again, no longer holds the connection, so it is made again
		if err != nil {
			h.link.Lost(h.fell(err))
			return
		}
		if tell := events.GetTell(); tell != "" {
			h.link.Tell(strings.TrimSpace(tell))
		}
		for _, opened := range events.GetOpened() {
			h.link.Opened(place(opened.GetChat()), person(opened.GetPerson()))
		}
		for _, message := range events.GetMessages() {
			h.link.Receive(arrived(message))
		}
		// A room that closed by itself puts its chat back to text alone
		for _, chat := range events.GetHung() {
			h.link.Hung(place(chat))
		}
		for _, query := range events.GetQueries() {
			answer := h.answer(ctx, query)
			h.mu.Lock()
			h.answers = append(h.answers, answer)
			h.mu.Unlock()
		}
		if lost := strings.TrimSpace(events.GetLost()); lost != "" {
			h.link.Lost(later(lost, events.GetRetry().AsDuration()))
			return
		}
		wait := events.GetWait().AsDuration()
		// An ask that came back at once with nothing is not asked again at once, whatever the extension says. One that asked something
		// is asked again at once with the answers
		switch {
		case len(events.GetQueries()) > 0:
			wait = 0
		case len(events.GetMessages()) == 0 && time.Since(began) < pollPause:
			wait = max(wait, pollPause)
		}
		if wait > 0 && !wire.Sleep(ctx, wait) {
			return
		}
	}
}

// Why the connection fell when its extension failed to answer what arrived, naming the extension, with when it connects again
func (h *hosted) fell(err error) error {
	return fmt.Errorf("%s that connects %s stopped answering: %s It connects again once the extension runs.", h.named(), h.link.Platform.Title,
		strs.Full(err.Error()))
}

// The extension that connects the account as the user is told of it, by its title where it is known
func (h *hosted) named() string {
	if h.from == "" {
		return "The extension"
	}
	return "The extension " + h.from
}

// Answers what the app asked: whether the profile lets the user in the chat, or the sessions the user may take up there
func (h *hosted) answer(ctx context.Context, query *protocolv1.ChatQuery) *protocolv1.ChatAnswer {
	out := &protocolv1.ChatAnswer{Id: query.GetId()}
	chat, from := place(query.GetChat()), person(query.GetPerson())
	if !query.GetResumable() {
		out.Lets = h.link.Lets(chat, from)
		return out
	}
	sessions, err := h.link.Resumable(ctx, chat, from)
	if err != nil {
		out.Error = strs.Full(err.Error())
		return out
	}
	for _, s := range sessions {
		out.Sessions = append(out.Sessions, &protocolv1.ChatResumable{Id: s.ID, Title: s.Title, Messages: int32(s.Messages), Last: s.Last,
			Current: s.Current, Held: s.Held})
	}
	return out
}

func person(p *protocolv1.ChatPerson) gateway.Person {
	return gateway.Person{ID: p.GetId(), Name: p.GetName(), Aliases: p.GetAliases(), Bot: p.GetBot(), Roles: p.GetRoles(),
		Language: strings.TrimSpace(p.GetLanguage())}
}

// The user as the extension is told of them
func who(p gateway.Person) *protocolv1.ChatPerson {
	return &protocolv1.ChatPerson{Id: p.ID, Name: p.Name, Aliases: p.Aliases, Bot: p.Bot, Roles: p.Roles, Language: p.Language}
}

// The chat a message arrived in, one of one person where the app says nothing of its kind
func place(c *protocolv1.ChatPlace) gateway.Chat {
	return gateway.Chat{ID: c.GetId(), Kind: cmp.Or(c.GetKind(), gateway.Direct), Title: c.GetTitle(), Thread: c.GetThread(),
		Topic: c.GetTopic(), Scope: c.GetScope()}
}

// The chat an app tells of in answer to one asked of it: what it leaves out is the chat's as it was asked of
func answered(asked gateway.Chat, told *protocolv1.ChatPlace) gateway.Chat {
	return gateway.Chat{ID: cmp.Or(told.GetId(), asked.ID), Kind: cmp.Or(told.GetKind(), asked.Kind),
		Title: cmp.Or(told.GetTitle(), asked.Title), Thread: cmp.Or(told.GetThread(), asked.Thread), Topic: told.GetTopic(),
		Scope: cmp.Or(told.GetScope(), asked.Scope)}
}

func placed(c gateway.Chat) *protocolv1.ChatPlace {
	return &protocolv1.ChatPlace{Id: c.ID, Kind: c.Kind, Title: c.Title, Thread: c.Thread, Topic: c.Topic, Scope: c.Scope}
}

func file(f *protocolv1.ChatFile) gateway.File {
	name := f.GetName()
	return gateway.File{Kind: cmp.Or(f.GetKind(), gateway.KindOf(name)), Name: name, MIME: f.GetMime(), Size: f.GetSize(),
		Seconds: f.GetSeconds(), URL: f.GetUrl(), ID: f.GetId(), Path: f.GetPath(), Caption: f.GetCaption()}
}

func filed(f gateway.File) *protocolv1.ChatFile {
	return &protocolv1.ChatFile{Kind: f.Kind, Name: f.Name, Mime: f.MIME, Size: f.Size, Seconds: f.Seconds, Url: f.URL, Id: f.ID, Path: f.Path,
		Caption: f.Caption}
}

// A message as the host takes it
func arrived(m *protocolv1.ChatMessage) gateway.Message {
	out := gateway.Message{ID: m.GetId(), Chat: place(m.GetChat()), From: person(m.GetFrom()), Text: m.GetText(), Mentioned: m.GetMentioned(),
		Others: m.GetOthers(), Joined: m.GetJoined(), Edited: m.GetEdited(), Withdrawn: m.GetWithdrawn(), Stop: m.GetStop(),
		Spoken: m.GetSpoken(), Cut: m.GetCut(), Private: m.GetPrivate(), Waits: m.GetWaits(), Time: time.Now()}
	if at := m.GetTime(); at > 0 {
		out.Time = time.UnixMilli(at)
	}
	if reaction := m.GetReaction(); reaction != nil {
		out.Reaction = &gateway.Reaction{Message: reaction.GetMessage(), Emoji: reaction.GetEmoji(), Removed: reaction.GetRemoved()}
	}
	for _, one := range m.GetFiles() {
		out.Files = append(out.Files, file(one))
	}
	if reply := m.GetReply(); reply != nil {
		out.Reply = &gateway.Quote{ID: reply.GetId(), From: person(reply.GetFrom()), Text: reply.GetText(), Own: reply.GetOwn()}
	}
	if press := m.GetPress(); press != nil {
		out.Press = &gateway.Press{Data: press.GetData(), Message: press.GetMessage(), Token: press.GetToken()}
	}
	return out
}

// A message that arrived as the extension is handed it back
func written(m gateway.Message) *protocolv1.ChatMessage {
	out := &protocolv1.ChatMessage{Id: m.ID, Chat: placed(m.Chat), From: who(m.From), Text: m.Text, Mentioned: m.Mentioned, Others: m.Others,
		Joined: m.Joined, Edited: m.Edited, Withdrawn: m.Withdrawn, Stop: m.Stop, Spoken: m.Spoken, Cut: m.Cut, Private: m.Private,
		Waits: m.Waits}
	if !m.Time.IsZero() {
		out.Time = m.Time.UnixMilli()
	}
	for _, f := range m.Files {
		out.Files = append(out.Files, filed(f))
	}
	if m.Reply != nil {
		out.Reply = &protocolv1.ChatQuote{Id: m.Reply.ID, From: who(m.Reply.From), Text: m.Reply.Text, Own: m.Reply.Own}
	}
	if m.Press != nil {
		out.Press = pressed(*m.Press)
	}
	return out
}

func pressed(p gateway.Press) *protocolv1.ChatPress {
	return &protocolv1.ChatPress{Data: p.Data, Message: p.Message, Token: p.Token}
}

// What the host posts as the extension takes it. A file goes by its path, with its bytes beside it when they are few, since some
// extensions can't read the files of this computer
func outgoing(out gateway.Outgoing) *protocolv1.ChatOutgoing {
	message := &protocolv1.ChatOutgoing{Text: out.Text, Reply: out.Reply, Silent: out.Silent, Growing: out.Growing, Role: out.Role,
		Private: out.Private}
	if out.To.ID != "" {
		message.To = who(out.To)
	}
	for _, f := range out.Files {
		sent := filed(f)
		if info, err := os.Stat(f.Path); f.Path != "" && err == nil && info.Size() <= inlineLimit {
			sent.Data, _ = os.ReadFile(f.Path)
			sent.Size = info.Size()
		}
		message.Files = append(message.Files, sent)
	}
	for _, row := range out.Buttons {
		buttons := &protocolv1.ChatRow{}
		for _, button := range row {
			buttons.Buttons = append(buttons.Buttons, choice(button))
		}
		message.Buttons = append(message.Buttons, buttons)
	}
	for _, button := range out.List {
		message.List = append(message.List, choice(button))
	}
	for _, mention := range out.Mentions {
		message.Mentions = append(message.Mentions, &protocolv1.ChatMention{Person: who(mention.Person), Text: mention.Text})
	}
	return message
}

// A choice as the extension takes it
func choice(button gateway.Button) *protocolv1.ChatButton {
	return &protocolv1.ChatButton{Label: button.Label, Data: button.Data, Url: button.URL, Style: button.Style}
}

func (h *hosted) Identity() gateway.Person { return h.identity }

func (h *hosted) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent protocolv1.ChatSent
	if err := h.ask(ctx, &protocolv1.ChatSend{Chat: placed(chat), Message: outgoing(out)}, &sent, 0); err != nil {
		return gateway.Sent{}, err
	}
	return gateway.Sent{IDs: sent.GetIds(), Thread: sent.GetThread()}, nil
}

// Shows that an answer is being written, where the app shows such a thing
func (h *hosted) Typing(ctx context.Context, chat gateway.Chat) error {
	if !h.spec.GetTyping() {
		return nil
	}
	typing := &protocolv1.ChatTyping{Chat: placed(chat)}
	// An app that shows words of its own is handed those the profile set
	if h.spec.GetWords() {
		typing.Words = h.link.ThinkingWords()
	}
	return h.optional(h.ask(ctx, typing, nil, 0))
}

func (r reactor) React(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return r.optional(r.ask(ctx, &protocolv1.ChatReact{Chat: placed(chat), Target: target, Emoji: emoji}, nil, 0))
}

func (r reactor) Unreact(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return r.optional(r.ask(ctx, &protocolv1.ChatReact{Chat: placed(chat), Target: target, Emoji: emoji, Remove: true}, nil, 0))
}

// The only emoji the app takes as marks, any when it names none
func (r reactor) Marks() []string { return r.spec.GetMarks() }

// Shows the reply being written in the chat's draft, which an app without drafts refuses, so the reply grows the way it otherwise does
func (h *hosted) Draft(ctx context.Context, chat gateway.Chat, text string) error {
	if !h.spec.GetDrafts() {
		return fmt.Errorf("%s shows no drafts.", h.link.Platform.Title)
	}
	return h.ask(ctx, &protocolv1.ChatDraft{Chat: placed(chat), Text: text}, nil, 0)
}

// Has the app draw the Markdown of a whole reply itself, where it draws Markdown: posted, or in the place of the message into. What came
// of it is the extension's answer. A call that failed with no answer of the extension's may have posted it with the answer lost, which
// is said as done with the failure, so the reply is never posted twice. An app that draws none has nothing of it to show
func (h *hosted) Rich(ctx context.Context, chat gateway.Chat, into, markdown string, out gateway.Outgoing) (gateway.Sent, bool, error) {
	if !h.spec.GetRich() {
		return gateway.Sent{}, false, nil
	}
	var shown protocolv1.ChatRichShown
	asked := &protocolv1.ChatRich{Chat: placed(chat), Into: into, Markdown: markdown, Message: outgoing(out)}
	if err := h.ask(ctx, asked, &shown, 0); err != nil {
		if answered, ok := errors.AsType[*sdkwire.Error](err); ok {
			if answered.Code == protocolv1.Code_CODE_UNKNOWN {
				return gateway.Sent{}, false, nil
			}
			return gateway.Sent{}, false, err
		}
		return gateway.Sent{}, true, err
	}
	sent := gateway.Sent{IDs: shown.GetIds(), Thread: shown.GetThread()}
	if failure := strings.TrimSpace(shown.GetFailure()); failure != "" {
		return sent, shown.GetDone(), errors.New(h.named() + " could not show the reply in " + h.link.Platform.Title + ": " + strs.Full(failure))
	}
	return sent, shown.GetDone(), nil
}

// Has the app draw the Markdown of the reply being written in the chat's draft, where it draws its drafts so: whether it did
func (h *hosted) DraftRich(ctx context.Context, chat gateway.Chat, markdown string) bool {
	if !h.spec.GetRichDrafts() {
		return false
	}
	var shown protocolv1.ChatRichShown
	if err := h.ask(ctx, &protocolv1.ChatRichDraft{Chat: placed(chat), Markdown: markdown}, &shown, 0); err != nil {
		h.link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A chat app did not draw a draft as Markdown, so it is shown the usual way")
		return false
	}
	return shown.GetDone()
}

// Hands what the app posted over HTTP to the extension as it arrived and answers what the extension answers, where the app takes posts;
// one that takes none is refused as the HTTP API refuses a connection without them
func (h *hosted) Posted(w http.ResponseWriter, r *http.Request) {
	title := h.link.Platform.Title
	if !h.spec.GetWebhook() {
		http.Error(w, title+" takes nothing posted over HTTP, so the post was not handed on.", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, postLimit+1))
	switch {
	case err != nil:
		http.Error(w, "The post to "+title+" could not be read: "+strs.Full(err.Error()), http.StatusBadRequest)
		return
	case len(body) > postLimit:
		http.Error(w, fmt.Sprintf("The post to %s is larger than %d MB, so it was not handed on.", title, postLimit>>20),
			http.StatusRequestEntityTooLarge)
		return
	}
	post := &protocolv1.ChatPost{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Headers: map[string]string{}, Body: body,
		Remote: r.RemoteAddr}
	for name, values := range r.Header {
		post.Headers[name] = strings.Join(values, ", ")
	}
	// The address it was posted to is part of what a signature of it covers
	if r.Host != "" {
		post.Headers["Host"] = r.Host
	}
	var answer protocolv1.ChatPosted
	if err := h.ask(r.Context(), post, &answer, postWait); err != nil {
		h.link.Log().Warn().Err(err).Msg("The extension of a chat app did not take what the app posted")
		http.Error(w, "The extension that connects "+title+" did not take the post: "+strs.Full(err.Error()), http.StatusBadGateway)
		return
	}
	for name, value := range answer.GetHeaders() {
		w.Header().Set(name, value)
	}
	status := int(answer.GetStatus())
	if status < 100 || status > 599 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	w.Write(answer.GetBody())
}

// An app that answers no such request has no such thing, which is no failure
func (h *hosted) optional(err error) error {
	if answered, ok := errors.AsType[*sdkwire.Error](err); ok && answered.Code == protocolv1.Code_CODE_UNKNOWN {
		return nil
	}
	return err
}

// Tells the app the agent has nothing more to write in the chat, where the app waits for a whole reply
func (h *hosted) Finished(ctx context.Context, chat gateway.Chat) {
	if h.spec.GetFinishes() {
		h.ask(ctx, &protocolv1.ChatFinished{Chat: placed(chat)}, nil, 0)
	}
}

// Reads the bytes of a file a user sent: one named by an id through the extension, and one with an address from there where the app
// reads none itself
func (h *hosted) Fetch(ctx context.Context, f gateway.File) (io.ReadCloser, error) {
	if !h.spec.GetFetches() {
		if f.URL == "" {
			return nil, gateway.Refuse(errors.New("the app gave no way to read it"))
		}
		body, _, err := h.link.Open(ctx, f)
		return body, err
	}
	var got protocolv1.ChatBytes
	asked := &protocolv1.ChatFile{Kind: f.Kind, Name: f.Name, Mime: f.MIME, Size: f.Size, Url: f.URL, Id: f.ID}
	if err := h.ask(ctx, &protocolv1.ChatFetch{File: asked}, &got, 0); err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(got.GetData())), nil
}

// What the app knows of the chat of the id, where it tells such a thing
func (h *hosted) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	if !h.spec.GetDescribes() {
		return gateway.Chat{}, fmt.Errorf("%s tells nothing of its chats.", h.link.Platform.Title)
	}
	var known protocolv1.ChatPlace
	if err := h.ask(ctx, &protocolv1.ChatDescribe{Id: id}, &known, 0); err != nil {
		return gateway.Chat{}, err
	}
	return answered(gateway.Chat{ID: id}, &known), nil
}

// The chats the account is in, none where the app lists none
func (h *hosted) Chats(ctx context.Context) ([]gateway.Chat, error) {
	if !h.spec.GetLists() {
		return nil, nil
	}
	var listed protocolv1.ChatPlaces
	if err := h.ask(ctx, &protocolv1.ChatList{}, &listed, 0); err != nil {
		return nil, err
	}
	var out []gateway.Chat
	for _, chat := range listed.GetChats() {
		out = append(out, answered(gateway.Chat{}, chat))
	}
	return out, nil
}

// Starts a thread in the chat, under the message given or on its own, where the app has threads. None where it has not, so the chat is
// answered in place
func (h *hosted) Thread(ctx context.Context, chat gateway.Chat, under, name string) (gateway.Chat, error) {
	if !h.spec.GetThreads() {
		return gateway.Chat{}, nil
	}
	var thread protocolv1.ChatPlace
	if err := h.ask(ctx, &protocolv1.ChatThread{Chat: placed(chat), Under: under, Name: name}, &thread, 0); err != nil {
		return gateway.Chat{}, err
	}
	return answered(chat, &thread), nil
}

// Whether a talk that begins in a chat of one person goes into a thread made for it
func (h *hosted) ThreadsDirect(gateway.Chat) bool {
	return h.spec.GetThreads() && h.spec.GetDirectThreads()
}

// Gives the thread of the chat another name, where the app has threads
func (h *hosted) Rename(ctx context.Context, chat gateway.Chat, from, to string) error {
	if !h.spec.GetThreads() {
		return nil
	}
	return h.optional(h.ask(ctx, &protocolv1.ChatRename{Chat: placed(chat), From: from, To: to}, nil, 0))
}

// The thread a name stands for in the chat, made when the chat has none of that name, where the app knows its threads by name. The chat
// as it is where it does not
func (h *hosted) Topic(ctx context.Context, chat gateway.Chat, name string) (gateway.Chat, error) {
	if !h.spec.GetTopics() {
		return chat, nil
	}
	var thread protocolv1.ChatPlace
	if err := h.ask(ctx, &protocolv1.ChatTopic{Chat: placed(chat), Name: name}, &thread, 0); err != nil {
		return chat, err
	}
	found := answered(chat, &thread)
	found.Topic = cmp.Or(found.Topic, name)
	return found, nil
}

// Messages written in the chat before, newest last, at most so many and only those before the message given. None where the app reads
// none
func (h *hosted) History(ctx context.Context, chat gateway.Chat, limit int, before string) ([]gateway.Message, error) {
	if !h.spec.GetHistory() {
		return nil, nil
	}
	var found protocolv1.ChatWritten
	if err := h.ask(ctx, &protocolv1.ChatHistory{Chat: placed(chat), Limit: int32(limit), Before: before}, &found, 0); err != nil {
		return nil, err
	}
	var out []gateway.Message
	for _, message := range found.GetMessages() {
		read := arrived(message)
		if message.GetChat().GetId() == "" {
			read.Chat = chat
		}
		out = append(out, read)
	}
	return out, nil
}

// Answers the press of a choice, where the app has choices to press
func (h *hosted) Acknowledge(ctx context.Context, press gateway.Press, text string) error {
	if !h.spec.GetButtons() {
		return nil
	}
	return h.optional(h.ask(ctx, &protocolv1.ChatAcknowledge{Press: pressed(press), Text: text}, nil, 0))
}

// Tells the app a message that showed a reply took its last form, where the app shows a message as still being written until then
func (h *hosted) Settle(ctx context.Context, chat gateway.Chat, id string) error {
	if !h.spec.GetSettles() {
		return nil
	}
	return h.optional(h.ask(ctx, &protocolv1.ChatSettle{Chat: placed(chat), Target: id}, nil, 0))
}

// Has the app answer a command of its own, where it has commands: what is posted in answer, and whether the command was the app's
func (h *hosted) Command(ctx context.Context, message gateway.Message) (string, bool) {
	if !h.spec.GetCommands() {
		return "", false
	}
	var commanded protocolv1.ChatCommanded
	if err := h.ask(ctx, &protocolv1.ChatCommand{Message: written(message)}, &commanded, 0); err != nil {
		h.link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("A chat app did not answer a command, so the agent is sent it")
		return "", false
	}
	return commanded.GetReply(), commanded.GetHandled()
}

// Hands the app the commands a user may run in its chats, where the app has a menu of commands
func (h *hosted) Menu(ctx context.Context, commands []gateway.Command) error {
	if !h.spec.GetMenu() {
		return nil
	}
	menu := &protocolv1.ChatMenu{}
	for _, one := range commands {
		menu.Commands = append(menu.Commands, &protocolv1.ChatMenuItem{Name: one.Name, Aliases: one.Aliases, Usage: one.Usage, Help: one.Help,
			Steers: one.Steers})
	}
	return h.optional(h.ask(ctx, menu, nil, 0))
}

// Sets the line of the chat that says what the bot does, where the app has one
func (h *hosted) ShowStatus(ctx context.Context, chat gateway.Chat, text string) error {
	if !h.spec.GetStatusLine() {
		return nil
	}
	return h.optional(h.ask(ctx, &protocolv1.ChatStatus{Chat: placed(chat), Text: text}, nil, 0))
}

// Shows the tool calls of the reply under way in the chat as a card of tasks, where the app shows such cards
func (h *hosted) Tasks(ctx context.Context, chat gateway.Chat, title string, tasks []gateway.Task) error {
	if !h.spec.GetTasks() {
		return fmt.Errorf("%s shows no cards of tasks.", h.link.Platform.Title)
	}
	card := &protocolv1.ChatTasks{Chat: placed(chat), Title: title}
	for _, task := range tasks {
		card.Tasks = append(card.Tasks, &protocolv1.ChatTask{Id: task.ID, Title: task.Title, Status: task.Status})
	}
	var shown protocolv1.ChatTasksShown
	if err := h.ask(ctx, card, &shown, 0); err != nil {
		return err
	}
	if shown.GetNowhere() {
		return gateway.ErrNoCard
	}
	return nil
}

// Settles the card of tasks of the reply that ended in the chat, where the app shows such cards
func (h *hosted) TasksDone(ctx context.Context, chat gateway.Chat) {
	if h.spec.GetTasks() {
		h.ask(ctx, &protocolv1.ChatTasksDone{Chat: placed(chat)}, nil, 0)
	}
}

// Opens what plays the speech of one reply in the chat, where the app plays speech and does so for the chat now
func (h *hosted) Talk(ctx context.Context, chat gateway.Chat) (gateway.Talk, bool) {
	if !h.spec.GetTalks() {
		return nil, false
	}
	var talking protocolv1.ChatTalking
	if err := h.ask(ctx, &protocolv1.ChatTalk{Chat: placed(chat)}, &talking, speechLimit); err != nil || talking.GetTalk() == "" {
		if err != nil {
			h.link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("A chat app would not take the speech of a reply")
		}
		return nil, false
	}
	return &speech{app: h, talk: talking.GetTalk()}, true
}

// The speech of one reply as the extension's app takes it
type speech struct {
	app  *hosted
	talk string
}

// Sends the app one piece of the speech
func (s *speech) say(piece *protocolv1.ChatSpeech) error {
	ctx, cancel := context.WithTimeout(s.app.link.Context(), speechLimit)
	defer cancel()
	piece.Talk = s.talk
	var spoken protocolv1.ChatSpoken
	if err := s.app.ask(ctx, piece, &spoken, speechLimit); err != nil {
		return err
	}
	// Someone talked over the reply, so the rest of it is read aloud no more
	if spoken.GetCut() {
		return gateway.ErrTalkCut
	}
	return nil
}

func (s *speech) Clip(format string, rate int) error {
	return s.say(&protocolv1.ChatSpeech{Clip: format, Rate: int32(rate)})
}

func (s *speech) Write(data []byte) error {
	for len(data) > 0 {
		piece := data[:min(len(data), speechPiece)]
		if err := s.say(&protocolv1.ChatSpeech{Data: piece}); err != nil {
			return err
		}
		data = data[len(piece):]
	}
	return nil
}

func (s *speech) Close(cut bool) error {
	return s.say(&protocolv1.ChatSpeech{End: true, Cut: cut})
}

// Whether the app has no rooms people talk in, as its extension registered it
func (h *hosted) Roomless() bool { return !h.spec.GetRooms() }

func room(r *protocolv1.ChatRoom) gateway.Room {
	out := gateway.Room{Name: r.GetName(), Chat: place(r.GetChat())}
	for _, person := range r.GetPeople() {
		out.People = append(out.People, gateway.RoomPerson{Name: person.GetName(), Speaking: person.GetSpeaking()})
	}
	return out
}

// Has the app join the room the user is in, with what is said there arriving as messages of the chat
func (h *hosted) Join(ctx context.Context, chat gateway.Chat, person gateway.Person) (gateway.Room, error) {
	var joined protocolv1.ChatRoom
	if err := h.ask(ctx, &protocolv1.ChatJoin{Chat: placed(chat), Person: who(person)}, &joined, 0); err != nil {
		return gateway.Room{}, err
	}
	return room(&joined), nil
}

func (h *hosted) Leave(ctx context.Context, chat gateway.Chat) (bool, error) {
	var left protocolv1.ChatLeft
	if err := h.ask(ctx, &protocolv1.ChatLeave{Chat: placed(chat)}, &left, 0); err != nil {
		return false, err
	}
	return left.GetLeft(), nil
}

// The room the bot is in for the chat, as the app tells it when asked
func (h *hosted) Room(chat gateway.Chat) (gateway.Room, bool) {
	if h.Roomless() {
		return gateway.Room{}, false
	}
	ctx, cancel := context.WithTimeout(h.link.Context(), speechLimit)
	defer cancel()
	var in protocolv1.ChatRoom
	if err := h.ask(ctx, &protocolv1.ChatRoomAsk{Chat: placed(chat)}, &in, speechLimit); err != nil || !in.GetIn() {
		return gateway.Room{}, false
	}
	return room(&in), true
}

// Tells an app that speaks aloud how far the work on a reply got, where it lets the people listening know
func (h *hosted) Working(ctx context.Context, chat gateway.Chat, stage int) {
	if !h.spec.GetTalks() && !h.spec.GetRooms() {
		return
	}
	told := protocolv1.ChatWork_CHAT_WORK_UNSPECIFIED
	switch stage {
	case gateway.WorkLong:
		told = protocolv1.ChatWork_CHAT_WORK_LONG
	case gateway.WorkEnded:
		told = protocolv1.ChatWork_CHAT_WORK_ENDED
	}
	h.optional(h.ask(ctx, &protocolv1.ChatWorking{Chat: placed(chat), Stage: told}, nil, speechLimit))
}

func (h *hosted) Close() error {
	h.stop()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return h.optional(h.guest.Ask(ctx, kind, h.key, &protocolv1.ChatClose{}, nil, 0))
}

func (e editor) Edit(ctx context.Context, chat gateway.Chat, target string, out gateway.Outgoing) error {
	return e.ask(ctx, &protocolv1.ChatEdit{Chat: placed(chat), Target: target, Message: outgoing(out)}, nil, 0)
}

func (d deleter) Delete(ctx context.Context, chat gateway.Chat, target string) error {
	return d.ask(ctx, &protocolv1.ChatDelete{Chat: placed(chat), Target: target}, nil, 0)
}
