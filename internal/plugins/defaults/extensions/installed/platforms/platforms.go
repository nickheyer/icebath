// Package platforms registers chat platform adapters implemented by profile extensions.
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	extensionsconfig "github.com/lotekrelay/icebath/v2/internal/extensions/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	sdkwire "github.com/lotekrelay/icebath/v2/pkg/extensionsdk/wire"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind identifies the ChatApp extension spec.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.ChatApp{}) })

// pollLimit and pollPause configure long-poll timeout and minimum backoff for inbound chat events.
const (
	pollLimit = 2 * time.Minute
	pollPause = 250 * time.Millisecond
)

// inlineLimit is the maximum file size sent inline alongside its path.
const inlineLimit = 8 << 20

// speechPiece and speechLimit bound streamed audio chunk size and RPC timeout.
const (
	speechPiece = 256 << 10
	speechLimit = 30 * time.Second
)

// postLimit and postWait bound incoming webhook payload size and processing timeout.
const (
	postLimit = 32 << 20
	postWait  = 25 * time.Second
)

// order places extension chat platform sections after built-in platforms.
const order = 300

// Grant key and user-facing trust description for chat app extensions.
const (
	grant = "chats"
	trust = "Connects a chat platform to the agent, reading agent replies and identifying message senders for access control."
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

// registered describes a ChatApp registered by an extension.
type registered struct {
	guest *extensions.Guest
	key   string
	spec  *protocolv1.ChatApp
	name  string
}

// offered returns valid extension chat apps from guests, skipping invalid, duplicate, or built-in names, and names of surfaces that are
// no chat platform, which would pass the chat off as a local client (surface.Reserved).
func offered(cfg *config.Config, guests []*extensions.Guest) []registered {
	var out []registered
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.ChatApp](guest) {
			name := name(item.Key, item.Spec)
			if !config.Named(name) || surface.Reserved(name) || taken[name] || cfg.Fixed(gatewayconfig.Platform(name)) {
				continue
			}
			taken[name] = true
			out = append(out, registered{guest: guest, key: item.Key, spec: item.Spec, name: name})
		}
	}
	return out
}

// name normalizes a chat app identifier to lowercase alphanumeric and underscores (extensions.ChatAppName).
func name(key string, spec *protocolv1.ChatApp) string {
	return extensions.ChatAppName(key, spec)
}

// shape builds access-control capabilities from a ChatApp spec.
func shape(name string, spec *protocolv1.ChatApp) access.Shape {
	return access.Shape{Env: gatewayconfig.Env(name), Groups: spec.GetGroups(), Mentions: spec.GetMentions(), Bots: spec.GetBots(),
		ID: spec.GetId(), Trusted: spec.GetTrusted()}
}

// title returns the display title for the chat app.
func (r registered) title() string {
	return cmp.Or(r.spec.GetTitle(), r.name)
}

// about returns the chat app description, defaulting to its extension name.
func (r registered) about() string {
	return cmp.Or(r.spec.GetAbout(), "From "+r.guest.Extension().Title()+" extension")
}

// has builds shared chat app capability flags. Apps without required env vars stay disabled until configured.
func (r registered) has() gatewayconfig.Has {
	spec := r.spec
	has := gatewayconfig.Has{Reactions: spec.GetReacts(), ReactionsOn: spec.GetReacts() && spec.GetReactionsOn(), Silent: spec.GetSilent(),
		Threads: spec.GetThreads(), Off: len(spec.GetNeeds()) == 0, Quotes: spec.GetQuotes(), Private: spec.GetPrivate(), Tasks: spec.GetTasks(),
		Words: spec.GetWords(), Display: displays(spec.GetDisplay())}
	// Unknown tier values fall back to default settings.
	switch tier := strings.TrimSpace(spec.GetTier()); tier {
	case gatewayconfig.TierHigh, gatewayconfig.TierMedium, gatewayconfig.TierLow, gatewayconfig.TierMinimal:
		has.Tier = tier
	}
	return has
}

// allowed lists valid string values for display settings, built on first use.
var allowed = sync.OnceValue(func() map[string][]string {
	return map[string][]string{
		gatewayconfig.LeafProgress: {gatewayconfig.ProgressOff, gatewayconfig.ProgressNew, gatewayconfig.ProgressAll,
			gatewayconfig.ProgressVerbose, gatewayconfig.ProgressLog},
		gatewayconfig.LeafGrouping:       {gatewayconfig.ProgressTogether, gatewayconfig.ProgressApart},
		gatewayconfig.LeafLongRunning:    {gatewayconfig.LongOn, gatewayconfig.LongGeneric, gatewayconfig.LongOff},
		gatewayconfig.LeafReasoningStyle: {gatewayconfig.ReasoningCode, gatewayconfig.ReasoningQuote, gatewayconfig.ReasoningSubtext},
		gatewayconfig.LeafLiveStatus:     {gatewayconfig.StatusFull, gatewayconfig.StatusVerb, gatewayconfig.StatusOff},
		gatewayconfig.LeafFooterFields: {gatewayconfig.FooterModel, gatewayconfig.FooterServed, gatewayconfig.FooterContext,
			gatewayconfig.FooterLatency, gatewayconfig.FooterFolder},
	}
})

// switches lists boolean display settings.
var switches = []string{gatewayconfig.LeafCleanup, gatewayconfig.LeafStreaming, gatewayconfig.LeafInterim, gatewayconfig.LeafBusyDetail,
	gatewayconfig.LeafSteerAck, gatewayconfig.LeafReasoning, gatewayconfig.LeafThinking, gatewayconfig.LeafFriendly,
	gatewayconfig.LeafQuietWarnings, gatewayconfig.LeafFooter, gatewayconfig.LeafTyping}

// displays extracts valid default display overrides from a ChatApp spec.
func displays(given *structpb.Struct) map[string]any {
	out := map[string]any{}
	valid := allowed()
	for leaf, value := range given.AsMap() {
		switch v := value.(type) {
		case bool:
			if slices.Contains(switches, leaf) {
				out[leaf] = v
			}
		case string:
			if leaf == gatewayconfig.LeafTypingText || leaf != gatewayconfig.LeafFooterFields && slices.Contains(valid[leaf], v) {
				out[leaf] = v
			}
		case []any:
			fields := []string{}
			for _, one := range v {
				if field, ok := one.(string); ok && slices.Contains(valid[gatewayconfig.LeafFooterFields], field) {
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

// Prefixes returns config key prefixes for extension chat platform settings.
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

// Platforms returns gateway adapters for profile extension chat apps.
func (a apps) Platforms(cfg *config.Config) []gateway.Platform {
	var out []gateway.Platform
	for _, app := range offered(cfg, a.host.Guests(cfg)) {
		out = append(out, app.platform())
	}
	return out
}

// platform converts a registered extension chat app into a gateway.Platform.
func (r registered) platform() gateway.Platform {
	spec, guest, key := r.spec, r.guest, r.key
	needs := spec.GetNeeds()
	out := gateway.Platform{Name: r.name, Title: r.title(), About: r.about(), Limit: int(spec.GetLimit()), Buttons: spec.GetButtons(),
		Hint: spec.GetHint(), Access: shape(r.name, spec), Soundless: soundless(spec)}
	out.VoiceFormat, out.VoiceLongest = gateway.VoiceFormat(spec.GetVoiceFormat()), spec.GetVoiceLongest().AsDuration()
	out.MostButtons, out.Lists = int(spec.GetMostButtons()), spec.GetChoiceLists()
	out.MostFiles, out.SharedThreads = int(spec.GetMostFiles()), spec.GetSharedThreads()
	out.Ready = func(cfg *config.Config) bool { return cfg != nil && extensions.Unset(cfg, needs) == "" }
	// Enable interactive buttons and lists only when the required environment variable is set.
	if variable := strings.TrimSpace(spec.GetChoicesVariable()); variable != "" {
		buttons, most, lists := out.Buttons, out.MostButtons, out.Lists
		out.ChoicesOf = func(cfg *config.Config) (bool, int, bool) {
			on := strings.TrimSpace(cfg.Getenv(variable)) != ""
			return buttons && on, most, lists && on
		}
	}
	// Let the configured environment variable override the registered message length limit.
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
	// Skip colon splitting when chat IDs contain colons.
	if spec.GetColons() {
		out.Address = func(address string) gateway.Chat { return gateway.Chat{ID: strings.TrimSpace(address)} }
	}
	if signin := spec.GetSignIn(); signin != nil && strings.TrimSpace(signin.GetProvider()) != "" {
		out.SignIn = r.signIn(signin)
	}
	// Register an HTTP webhook route if the app declares a listen setting.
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

// signIn reads OAuth credentials only from manifest-declared readable variables.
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

// rendered wraps markdown rendering for the chat dialect.
func rendered(dialect markup.Dialect) func(markdown string) string {
	return func(markdown string) string { return markup.Render(markdown, dialect) }
}

// soundless reports whether audio is disabled and the app neither plays speech nor joins voice rooms.
func soundless(spec *protocolv1.ChatApp) bool {
	return spec.GetSoundless() && !spec.GetTalks() && !spec.GetRooms()
}

// connect connects the chat app, starts event polling, and returns a connection with declared capabilities.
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
	// Wrap the connection with optional Editor, Deleter, and Reactor interfaces.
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

// asker abstracts extension RPC calls.
type asker interface {
	Call(ctx context.Context, kind, key string, request, result proto.Message, limit time.Duration) error
	Ask(ctx context.Context, kind, key string, request, result proto.Message, limit time.Duration) error
}

// hosted manages an active extension chat app connection.
type hosted struct {
	link  *gateway.Link
	guest asker
	key   string
	// Spec metadata and user-facing extension title.
	spec     *protocolv1.ChatApp
	from     string
	identity gateway.Person
	stop     context.CancelFunc
	done     chan struct{}

	mu sync.Mutex
	// Queued query responses sent on the next poll.
	answers []*protocolv1.ChatAnswer
}

// later wraps connection errors with optional retry delay.
func later(why string, wait time.Duration) error {
	err := errors.New(strs.Full(why))
	if wait <= 0 {
		return err
	}
	return &gateway.Later{Err: err, Until: time.Now().Add(wait)}
}

// Optional capability mixins embedded based on ChatApp spec flags.
type (
	editor  struct{ *hosted }
	deleter struct{ *hosted }
	reactor struct{ *hosted }
)

// Concrete connection wrappers implementing subsets of Editor, Deleter, and Reactor.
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

// ask invokes the extension chat app.
func (h *hosted) ask(ctx context.Context, request, result proto.Message, limit time.Duration) error {
	return h.guest.Call(ctx, kind(), h.key, request, result, limit)
}

// poll continuously fetches inbound events, dispatches messages and queries, and reports lost connections.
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
		// Extension restarts drop connection state, so report the connection as lost.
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
		// Closing a voice room reverts the chat to text-only mode.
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
		// Pause briefly after fast empty polls, and poll immediately when answering queries.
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

// fell formats a connection-lost error naming the extension and recovery condition.
func (h *hosted) fell(err error) error {
	return fmt.Errorf("%s connecting %s stopped responding: %s It will reconnect once the extension runs.", h.named(), h.link.Platform.Title,
		strs.Full(err.Error()))
}

// named returns the user-facing extension label.
func (h *hosted) named() string {
	if h.from == "" {
		return "The extension"
	}
	return "Extension " + h.from
}

// answer resolves access checks and resumable session queries from the extension.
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

// who converts a gateway.Person to protobuf.
func who(p gateway.Person) *protocolv1.ChatPerson {
	return &protocolv1.ChatPerson{Id: p.ID, Name: p.Name, Aliases: p.Aliases, Bot: p.Bot, Roles: p.Roles, Language: p.Language}
}

// place converts a protobuf ChatPlace to gateway.Chat, defaulting kind to Direct.
func place(c *protocolv1.ChatPlace) gateway.Chat {
	return gateway.Chat{ID: c.GetId(), Kind: cmp.Or(c.GetKind(), gateway.Direct), Title: c.GetTitle(), Thread: c.GetThread(),
		Topic: c.GetTopic(), Scope: c.GetScope()}
}

// answered merges updated chat fields onto the baseline chat.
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

// arrived converts a protobuf ChatMessage to gateway.Message.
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

// written converts a gateway.Message to protobuf.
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

// outgoing converts gateway.Outgoing to protobuf, inlining files up to inlineLimit.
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

// choice converts a gateway.Button to protobuf.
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

// Typing sends a typing indicator if supported by the app.
func (h *hosted) Typing(ctx context.Context, chat gateway.Chat) error {
	if !h.spec.GetTyping() {
		return nil
	}
	typing := &protocolv1.ChatTyping{Chat: placed(chat)}
	// Supply configured thinking words when supported.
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

// Marks returns allowed reaction emojis, or nil if unrestricted.
func (r reactor) Marks() []string { return r.spec.GetMarks() }

// Draft updates the chat draft text if supported.
func (h *hosted) Draft(ctx context.Context, chat gateway.Chat, text string) error {
	if !h.spec.GetDrafts() {
		return fmt.Errorf("%s does not support drafts.", h.link.Platform.Title)
	}
	return h.ask(ctx, &protocolv1.ChatDraft{Chat: placed(chat), Text: text}, nil, 0)
}

// Rich sends or updates a rich markdown message. RPC failures after unknown delivery return done=true to avoid duplicate sends.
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
		return sent, shown.GetDone(), errors.New(h.named() + " failed to render the reply in " + h.link.Platform.Title + ": " + strs.Full(failure))
	}
	return sent, shown.GetDone(), nil
}

// DraftRich renders a markdown draft if supported.
func (h *hosted) DraftRich(ctx context.Context, chat gateway.Chat, markdown string) bool {
	if !h.spec.GetRichDrafts() {
		return false
	}
	var shown protocolv1.ChatRichShown
	if err := h.ask(ctx, &protocolv1.ChatRichDraft{Chat: placed(chat), Markdown: markdown}, &shown, 0); err != nil {
		h.link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Chat app failed to render markdown draft, falling back to plain text")
		return false
	}
	return shown.GetDone()
}

// Posted forwards incoming HTTP webhook requests to the extension.
func (h *hosted) Posted(w http.ResponseWriter, r *http.Request) {
	title := h.link.Platform.Title
	if !h.spec.GetWebhook() {
		http.Error(w, title+" does not accept HTTP webhooks.", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, postLimit+1))
	switch {
	case err != nil:
		http.Error(w, "Failed to read request to "+title+": "+strs.Full(err.Error()), http.StatusBadRequest)
		return
	case len(body) > postLimit:
		http.Error(w, fmt.Sprintf("Request to %s exceeds %d MB limit.", title, postLimit>>20),
			http.StatusRequestEntityTooLarge)
		return
	}
	post := &protocolv1.ChatPost{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Headers: map[string]string{}, Body: body,
		Remote: r.RemoteAddr}
	for name, values := range r.Header {
		post.Headers[name] = strings.Join(values, ", ")
	}
	// Preserve Host header for webhook signature verification.
	if r.Host != "" {
		post.Headers["Host"] = r.Host
	}
	var answer protocolv1.ChatPosted
	if err := h.ask(r.Context(), post, &answer, postWait); err != nil {
		h.link.Log().Warn().Err(err).Msg("Extension failed to handle chat webhook")
		http.Error(w, "Extension connecting "+title+" failed to handle webhook: "+strs.Full(err.Error()), http.StatusBadGateway)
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

// optional ignores CODE_UNKNOWN errors for unsupported optional RPCs.
func (h *hosted) optional(err error) error {
	if answered, ok := errors.AsType[*sdkwire.Error](err); ok && answered.Code == protocolv1.Code_CODE_UNKNOWN {
		return nil
	}
	return err
}

// Finished notifies the app when a full reply completes.
func (h *hosted) Finished(ctx context.Context, chat gateway.Chat) {
	if h.spec.GetFinishes() {
		h.ask(ctx, &protocolv1.ChatFinished{Chat: placed(chat)}, nil, 0)
	}
}

// Fetch downloads an attachment by ID via the extension, or from its URL if unsupported.
func (h *hosted) Fetch(ctx context.Context, f gateway.File) (io.ReadCloser, error) {
	if !h.spec.GetFetches() {
		if f.URL == "" {
			return nil, gateway.Refuse(errors.New("the app provided no way to fetch this file"))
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

// Describe fetches chat metadata if supported.
func (h *hosted) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	if !h.spec.GetDescribes() {
		return gateway.Chat{}, fmt.Errorf("%s does not support describing chats.", h.link.Platform.Title)
	}
	var known protocolv1.ChatPlace
	if err := h.ask(ctx, &protocolv1.ChatDescribe{Id: id}, &known, 0); err != nil {
		return gateway.Chat{}, err
	}
	return answered(gateway.Chat{ID: id}, &known), nil
}

// Chats lists available chats if supported.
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

// Thread creates or opens a thread in chat, returning an empty chat if unsupported.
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

// ThreadsDirect reports whether direct chats automatically open a thread.
func (h *hosted) ThreadsDirect(gateway.Chat) bool {
	return h.spec.GetThreads() && h.spec.GetDirectThreads()
}

// Rename renames a thread if supported.
func (h *hosted) Rename(ctx context.Context, chat gateway.Chat, from, to string) error {
	if !h.spec.GetThreads() {
		return nil
	}
	return h.optional(h.ask(ctx, &protocolv1.ChatRename{Chat: placed(chat), From: from, To: to}, nil, 0))
}

// Topic resolves or creates a named topic thread, returning chat unchanged if unsupported.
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

// History fetches prior messages before a given message ID if supported.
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

// Acknowledge responds to an interactive button press if supported.
func (h *hosted) Acknowledge(ctx context.Context, press gateway.Press, text string) error {
	if !h.spec.GetButtons() {
		return nil
	}
	return h.optional(h.ask(ctx, &protocolv1.ChatAcknowledge{Press: pressed(press), Text: text}, nil, 0))
}

// Settle marks a message as finalized if supported.
func (h *hosted) Settle(ctx context.Context, chat gateway.Chat, id string) error {
	if !h.spec.GetSettles() {
		return nil
	}
	return h.optional(h.ask(ctx, &protocolv1.ChatSettle{Chat: placed(chat), Target: id}, nil, 0))
}

// Command lets the app handle a slash command before routing to the agent.
func (h *hosted) Command(ctx context.Context, message gateway.Message) (string, bool) {
	if !h.spec.GetCommands() {
		return "", false
	}
	var commanded protocolv1.ChatCommanded
	if err := h.ask(ctx, &protocolv1.ChatCommand{Message: written(message)}, &commanded, 0); err != nil {
		h.link.Log().Warn().Str("chat", message.Chat.ID).Err(err).Msg("Chat app failed to handle command, passing to agent")
		return "", false
	}
	return commanded.GetReply(), commanded.GetHandled()
}

// Menu publishes the command menu to the app if supported.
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

// ShowStatus updates the chat status line if supported.
func (h *hosted) ShowStatus(ctx context.Context, chat gateway.Chat, text string) error {
	if !h.spec.GetStatusLine() {
		return nil
	}
	return h.optional(h.ask(ctx, &protocolv1.ChatStatus{Chat: placed(chat), Text: text}, nil, 0))
}

// Tasks displays active tool calls as a task card if supported.
func (h *hosted) Tasks(ctx context.Context, chat gateway.Chat, title string, tasks []gateway.Task) error {
	if !h.spec.GetTasks() {
		return fmt.Errorf("%s does not support task cards.", h.link.Platform.Title)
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

// TasksDone closes the active task card when the reply finishes.
func (h *hosted) TasksDone(ctx context.Context, chat gateway.Chat) {
	if h.spec.GetTasks() {
		h.ask(ctx, &protocolv1.ChatTasksDone{Chat: placed(chat)}, nil, 0)
	}
}

// Talk opens an audio stream for playing spoken replies in chat.
func (h *hosted) Talk(ctx context.Context, chat gateway.Chat) (gateway.Talk, bool) {
	if !h.spec.GetTalks() {
		return nil, false
	}
	var talking protocolv1.ChatTalking
	if err := h.ask(ctx, &protocolv1.ChatTalk{Chat: placed(chat)}, &talking, speechLimit); err != nil || talking.GetTalk() == "" {
		if err != nil {
			h.link.Log().Debug().Str("chat", chat.ID).Err(err).Msg("Chat app refused audio playback stream")
		}
		return nil, false
	}
	return &speech{app: h, talk: talking.GetTalk()}, true
}

// speech streams synthesized audio chunks to an extension chat app.
type speech struct {
	app  *hosted
	talk string
}

// say sends one speech chunk and checks whether playback was interrupted.
func (s *speech) say(piece *protocolv1.ChatSpeech) error {
	ctx, cancel := context.WithTimeout(s.app.link.Context(), speechLimit)
	defer cancel()
	piece.Talk = s.talk
	var spoken protocolv1.ChatSpoken
	if err := s.app.ask(ctx, piece, &spoken, speechLimit); err != nil {
		return err
	}
	// Stop sending remaining audio if interrupted by speech.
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

// Roomless reports whether the app has no voice rooms.
func (h *hosted) Roomless() bool { return !h.spec.GetRooms() }

func room(r *protocolv1.ChatRoom) gateway.Room {
	out := gateway.Room{Name: r.GetName(), Chat: place(r.GetChat())}
	for _, person := range r.GetPeople() {
		out.People = append(out.People, gateway.RoomPerson{Name: person.GetName(), Speaking: person.GetSpeaking()})
	}
	return out
}

// Join enters the user's current voice room.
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

// Room returns the active voice room state for chat.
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

// Working notifies voice-enabled apps of reply progress.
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
	return h.optional(h.guest.Ask(ctx, kind(), h.key, &protocolv1.ChatClose{}, nil, 0))
}

func (e editor) Edit(ctx context.Context, chat gateway.Chat, target string, out gateway.Outgoing) error {
	return e.ask(ctx, &protocolv1.ChatEdit{Chat: placed(chat), Target: target, Message: outgoing(out)}, nil, 0)
}

func (d deleter) Delete(ctx context.Context, chat gateway.Chat, target string) error {
	return d.ask(ctx, &protocolv1.ChatDelete{Chat: placed(chat), Target: target}, nil, 0)
}
