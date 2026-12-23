package gateway

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	connectorconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/connector/wire"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

// Provisioning pace: the waits before each retry after a failed attempt, the last repeating, and the wait after the connector refused
// with a reason, which only changes when an operator acts.
var (
	provisionDelays  = []time.Duration{5 * time.Second, 30 * time.Second, 2 * time.Minute, 5 * time.Minute}
	provisionRefused = 10 * time.Minute
)

// admittedKept bounds the Discord authors remembered as admitted.
const admittedKept = 4096

// hintLimit caps the formatting hint each fronted chat app's descriptor adds to the instructions.
const hintLimit = 600

// choiceLabel is the longest choice that still goes on a button. Clipped labels are unreadable, so a question with a longer choice
// lists its choices in full in the text instead.
const choiceLabel = 48

// hint is the formatting guidance for chats a connector fronts.
const hint = "You are reaching people through a relay connector that carries their chat app. Write normal Markdown: the connector " +
	"adapts it to each app and splits long replies. To send a file, put MEDIA:/absolute/path on its own line."

// Apps is the connector chat app. It provides the Platform and keeps per-profile link state that outlives one connection: issued
// credentials, the provisioning pace and its last problem, revocations, the Discord authors the connector admitted, and the live
// connection the Platform's dynamic capabilities read.
type Apps struct {
	refusals wire.Refusals

	mu       sync.Mutex
	profiles map[string]*profile
}

// profile is one profile's link state.
type profile struct {
	live   *conn
	memory *memory
	// provisioning serializes provisioning attempts, so a reconnect and the retry of a link running without credentials never ask
	// the connector twice at once.
	provisioning sync.Mutex
	// Credentials the connector issued, by dial URL and gateway ID. They live only in memory, so every start provisions again.
	issued map[string]wire.Credentials
	// Why the last provisioning attempt left the link without credentials, the attempts that failed in a row, and when to try again.
	problem  string
	attempts int
	next     time.Time
	// Credential fingerprints the connector revoked.
	revoked map[string]bool
	// Digest of the settings the link last connected with.
	made string
	// Discord authors whose messages the connector delivered here.
	admitted *fifo[string, struct{}]
}

// Register adds the connector chat app to registry and returns it for the account link verbs.
func Register(registry *gateway.Registry) *Apps {
	apps := &Apps{profiles: map[string]*profile{}}
	registry.Register(apps)
	return apps
}

// Platforms implements gateway.Registrant.
func (a *Apps) Platforms(*config.Config) []gateway.Platform {
	return []gateway.Platform{{
		Name:  connectorconfig.Name,
		Title: "Connector",
		About: "Chat apps a relay connector carries for this agent",
		// Lengths are measured in UTF-16 units, which never undercount for apps that count characters.
		Limit:        wire.DefaultLimit,
		Measure:      wire.UTF16Len,
		LimitOf:      a.limit,
		ChoicesOf:    a.choices,
		LongestLabel: choiceLabel,
		Hint:         hint,
		HintOf:       a.hint,
		Address:      address,
		Access:       connectorconfig.Shape,
		Ready:        func(cfg *config.Config) bool { return strings.TrimSpace(cfg.GetString(connectorconfig.URL)) != "" },
		Exclusive:    exclusive,
		Connect:      a.connect,
	}}
}

// state returns the link state of the profile cfg names, creating it.
func (a *Apps) state(name string) *profile {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.profiles[name]
	if p == nil {
		p = &profile{issued: map[string]wire.Credentials{}, revoked: map[string]bool{}, admitted: newFifo[string, struct{}](admittedKept)}
		a.profiles[name] = p
	}
	return p
}

// live returns the profile's live connection, or nil.
func (a *Apps) live(name string) *conn {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := a.profiles[name]; p != nil {
		return p.live
	}
	return nil
}

// limit returns the smallest message limit any chat app of the profile's live link advertised, so no chunk exceeds the strictest app.
func (a *Apps) limit(cfg *config.Config) int {
	c := a.live(cfg.Profile())
	if c == nil {
		return wire.DefaultLimit
	}
	limit := 0
	for _, descriptor := range c.transport.Descriptors() {
		if limit == 0 || descriptor.Limit < limit {
			limit = descriptor.Limit
		}
	}
	return cmp.Or(limit, wire.DefaultLimit)
}

// choices reports buttons when every chat app of the live link renders the prompt op natively; otherwise prompts fall back to typed
// answers everywhere, which every app can take.
func (a *Apps) choices(cfg *config.Config) (bool, int, bool) {
	c := a.live(cfg.Profile())
	if c == nil {
		return false, 0, false
	}
	descriptors := c.transport.Descriptors()
	buttons := len(descriptors) > 0 && !slices.ContainsFunc(descriptors, func(d wire.Descriptor) bool { return !d.Supports(wire.OpPrompt) })
	return buttons, 0, false
}

// hint adds each fronted app's own formatting hint to the base hint.
func (a *Apps) hint(cfg *config.Config) string {
	c := a.live(cfg.Profile())
	if c == nil {
		return hint
	}
	text := hint
	for _, descriptor := range c.transport.Descriptors() {
		if told := sanitized(descriptor.Hint); told != "" {
			text += "\n\nOn " + sanitized(cmp.Or(descriptor.Label, descriptor.Platform)) + ": " + told
		}
	}
	return text
}

// sanitized fits text the connector supplied for the instructions: control characters other than line breaks removed, outer space
// trimmed, at most hintLimit runes.
func sanitized(text string) string {
	text = strings.Map(func(r rune) rune {
		if r != '\n' && unicode.IsControl(r) {
			return -1
		}
		return r
	}, text)
	return cut(strings.TrimSpace(text), hintLimit)
}

// settings are the connector settings a connection is built from.
type settings struct {
	dial       string
	identities []wire.Identity
	bots       map[string]wire.Bot
	pinned     wire.Credentials
	gatewayID  string
	provider   wire.Provider
	endpoint   string
	routes     []string
	instance   string
	wake       string
	display    string
	// Slack behavior and block formatting controls.
	replyInThread, threadSessions bool
	unfurlLinks, unfurlMedia      *bool
	rich, markdown                []string
}

// read snapshots the connector settings of cfg.
func read(cfg *config.Config) settings {
	text := func(key string) string { return strings.TrimSpace(cfg.GetString(key)) }
	s := settings{bots: map[string]wire.Bot{}, endpoint: strings.TrimRight(text(connectorconfig.Endpoint), "/"),
		routes: cleaned(cfg.GetStringSlice(connectorconfig.Routes)), instance: text(connectorconfig.Instance),
		wake: strings.TrimRight(text(connectorconfig.Wake), "/"), display: cut(text(connectorconfig.Display), 64),
		replyInThread: cfg.GetBool(connectorconfig.ReplyInThread), threadSessions: cfg.GetBool(connectorconfig.ThreadSessions),
		unfurlLinks: preview(cfg.GetString(connectorconfig.UnfurlLinks)), unfurlMedia: preview(cfg.GetString(connectorconfig.UnfurlMedia)),
		rich: lowered(cfg.GetStringSlice(connectorconfig.RichBlocks)), markdown: lowered(cfg.GetStringSlice(connectorconfig.MarkdownBlocks))}
	if address := text(connectorconfig.URL); address != "" {
		s.dial = wire.DialURL(address)
	}
	for name, raw := range cast.ToStringMap(cfg.Get(connectorconfig.Bots)) {
		entry := cast.ToStringMap(raw)
		s.bots[strings.ToLower(strings.TrimSpace(name))] = wire.Bot{ID: field(entry, connectorconfig.BotID),
			Username: field(entry, connectorconfig.Username), Phone: field(entry, connectorconfig.Phone, connectorconfig.WANumber)}
	}
	for _, platform := range lowered(cfg.GetStringSlice(connectorconfig.Platforms)) {
		if !slices.ContainsFunc(s.identities, func(identity wire.Identity) bool { return identity.Platform == platform }) {
			// A chat app missing from the bot table gets an empty bot ID, which the connector refuses with a structured failure.
			s.identities = append(s.identities, wire.Identity{Platform: platform, Bot: s.bots[platform].ID})
		}
	}
	if len(s.identities) == 0 {
		s.identities = []wire.Identity{{Platform: generic}}
	}
	s.pinned = wire.Credentials{ID: text(connectorconfig.ID), Secret: text(connectorconfig.Secret)}
	s.gatewayID = s.pinned.ID
	if s.gatewayID == "" {
		host, _ := os.Hostname()
		s.gatewayID = "gw-" + cmp.Or(strings.TrimSpace(host), "icebath")
	}
	s.provider = wire.Provider{URL: text(connectorconfig.TokenURL), Client: text(connectorconfig.ClientID), Secret: text(connectorconfig.ClientSecret),
		Scope: text(connectorconfig.Scope)}
	return s
}

// field returns the first value set in a bot entry under one of names, matching each name without regard to case or underscores, so
// bot_id, botId and botid all read the same field. Among keys that spell one name differently, the one sorting first wins.
func field(entry map[string]any, names ...string) string {
	folded := func(key string) string { return strings.ToLower(strings.ReplaceAll(key, "_", "")) }
	keys := slices.Sorted(maps.Keys(entry))
	for _, name := range names {
		for _, key := range keys {
			if folded(key) != folded(name) {
				continue
			}
			if value := strings.TrimSpace(cast.ToString(entry[key])); value != "" {
				return value
			}
		}
	}
	return ""
}

// digest fingerprints the settings that decide which connector and which credentials the link uses.
func (s settings) digest() string {
	hash := sha256.New()
	fmt.Fprintf(hash, "%s\x00%s\x00%s\x00%s\x00%v\x00%s", s.dial, s.pinned.ID, s.pinned.Secret, s.gatewayID, s.identities, s.provider.URL)
	return hex.EncodeToString(hash.Sum(nil))
}

// fronted returns the fronted chat app names, without the generic identity.
func (s settings) fronted() []string {
	var out []string
	for _, identity := range s.identities {
		if identity.Platform != generic {
			out = append(out, identity.Platform)
		}
	}
	return out
}

// connect builds and opens a connection for link.
func (a *Apps) connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	s := read(link.Config)
	if s.dial == "" {
		return nil, errors.New("The connector has no relay URL. Set Relay URL in the connector chat app settings.")
	}
	p := a.state(link.Profile())
	a.mu.Lock()
	if p.memory == nil {
		p.memory = recall(link.Folder(), link.Log())
	}
	// Changed settings are a new registration: forget an earlier refusal of uncredentialed dials, credentials issued for other
	// settings, and their revocations.
	if digest := s.digest(); p.made != digest {
		p.made = digest
		a.refusals.Forget(s.dial)
		clear(p.issued)
		clear(p.revoked)
		p.problem, p.attempts, p.next = "", 0, time.Time{}
	}
	a.mu.Unlock()
	credentials := a.credentials(ctx, link, s, p)
	if credentials.Ready() {
		a.mu.Lock()
		revoked := p.revoked[fingerprint(credentials)]
		a.mu.Unlock()
		if revoked {
			return nil, wire.ErrRevoked
		}
	}
	c := open(link, a, p, s, credentials)
	if err := c.start(ctx); err != nil {
		c.Close()
		var missing *wire.MissingCredentials
		if errors.As(err, &missing) && s.provider.URL != "" {
			// The connector answers the same until provisioning succeeds, so the next attempt waits until provisioning is due.
			a.mu.Lock()
			next := p.next
			a.mu.Unlock()
			return nil, &gateway.Later{Err: err, Until: next}
		}
		return nil, err
	}
	a.mu.Lock()
	p.live = c
	a.mu.Unlock()
	switch {
	case credentials.Ready():
		c.group.Go(c.declare)
	case s.provider.URL != "":
		// A connector that admits uncredentialed links still wants credentials for media, policy and account linking.
		c.group.Go(c.provisioning)
	}
	return c, nil
}

// exclusive reports whether the connector carries every chat for cfg's profile: its relay URL comes from the environment, the way a
// hosted deployment stamps it, the connector chat app is on, and the operator did not keep direct chat apps alongside. A chat app the
// agent connected itself would then be a second, unmanaged way in: duplicate deliveries and split sessions.
func exclusive(cfg *config.Config) bool {
	if strings.TrimSpace(cfg.GetString(connectorconfig.URL)) == "" || cfg.GetBool(connectorconfig.AllowDirect) ||
		!cfg.GetBool(gatewayconfig.Enabled(connectorconfig.Name)) {
		return false
	}
	_, setting, ok := cfg.Setting(connectorconfig.URL)
	if !ok {
		return false
	}
	source, _ := cfg.Source(setting)
	return source == config.FromEnvironment
}

// credentials returns the credentials to dial with: pinned ones, ones issued earlier in this process, or ones provisioning obtains
// now when its pace allows. Without any the link dials uncredentialed, which a connector that requires credentials refuses.
func (a *Apps) credentials(ctx context.Context, link *gateway.Link, s settings, p *profile) wire.Credentials {
	if s.pinned.Ready() {
		return s.pinned
	}
	if s.provider.URL == "" {
		// Nothing to provision with: the link dials uncredentialed and the connector decides.
		return wire.Credentials{}
	}
	p.provisioning.Lock()
	defer p.provisioning.Unlock()
	key := s.dial + "\x00" + s.gatewayID
	a.mu.Lock()
	issued, ok := p.issued[key]
	due := !time.Now().Before(p.next)
	a.mu.Unlock()
	if ok || !due {
		return issued
	}
	issued, refused, problem := provision(ctx, link, s)
	a.mu.Lock()
	defer a.mu.Unlock()
	if issued.Ready() {
		p.issued[key] = issued
		p.problem, p.attempts, p.next = "", 0, time.Time{}
		return issued
	}
	p.problem = problem
	p.attempts++
	wait := provisionDelays[min(p.attempts-1, len(provisionDelays)-1)]
	if refused {
		wait = provisionRefused
	}
	p.next = time.Now().Add(wait)
	link.Log().Info().Int("attempt", p.attempts).Dur("again", wait).Msg("Connector credentials were not issued; provisioning will retry")
	return wire.Credentials{}
}

// provision asks the connector to issue credentials for every fronted chat app under one gateway ID. A chat app that fails is logged
// and skipped, so the others still come up. It reports whether the connector refused with its own reason, and the problem to show.
func provision(ctx context.Context, link *gateway.Link, s settings) (wire.Credentials, bool, string) {
	log := link.Log()
	token, err := s.provider.Token(ctx, link.Env())
	if err != nil {
		problem := redact.Shapes("Could not get an identity token: "+strings.TrimSuffix(err.Error(), "."), redact.Mode{Force: true, URLs: true}) + "."
		log.Warn().Str("error", problem).Msg("Connector provisioning skipped")
		return wire.Credentials{}, false, problem
	}
	connector := wire.NewConnector(s.dial, link.Env())
	var provisioned []string
	var issued wire.Credentials
	tenant, refused, problem := "", 0, ""
	for _, identity := range s.identities {
		answer, err := connector.Provision(ctx, token, wire.Provision{GatewayID: s.gatewayID, Platform: identity.Platform, Bot: identity.Bot,
			Endpoint: s.endpoint, Routes: s.routes, Instance: s.instance, Wake: s.wake, Display: s.display})
		if err != nil {
			var refusal *wire.Refused
			if errors.As(err, &refusal) {
				refused++
			}
			problem = err.Error()
			log.Warn().Str("platform", identity.Platform).Err(err).Msg("Connector provisioning failed for one chat app; continuing with the rest")
			continue
		}
		provisioned = append(provisioned, identity.Platform)
		// Only a caller that proves ownership or possession receives a secret, and every chat app after the first replays an
		// unchanged binding, so the first answer that carries one wins.
		if answer.Secret != "" && !issued.Ready() {
			issued, tenant = wire.Credentials{ID: cmp.Or(answer.GatewayID, s.gatewayID), Secret: answer.Secret}, answer.Tenant
		}
	}
	if len(provisioned) == 0 {
		log.Warn().Msg("Connector provisioning failed for every chat app; the link connects without credentials and retries")
		return wire.Credentials{}, refused == len(s.identities), problem
	}
	if !issued.Ready() {
		// Every chat app answered and none issued a credential: the connector holds a binding for this gateway ID that this agent
		// could prove neither ownership nor possession of. Routes are bound but upgrades will be refused.
		problem = "The connector withheld credentials for agent ID " + s.gatewayID + ". Rotate its secret on the connector, or set Agent secret."
		log.Warn().Str("gateway", s.gatewayID).Msg("The connector withheld credentials for this agent")
		return wire.Credentials{}, true, problem
	}
	log.Info().Str("gateway", issued.ID).Str("tenant", cmp.Or(tenant, "?")).Strs("platforms", provisioned).Int("routes", len(s.routes)).
		Bool("inbound", s.endpoint != "").Str("instance", cmp.Or(s.instance, "unbound")).Bool("wake", s.wake != "").
		Msg("Connector credentials issued")
	return issued, false, ""
}

// problem returns why the profile's link holds no credentials.
func (a *Apps) problem(p *profile) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return p.problem
}

// revoke records that the connector revoked credentials.
func (a *Apps) revoke(p *profile, credentials wire.Credentials) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p.revoked[fingerprint(credentials)] = true
}

// leave clears the profile's live connection when it is c.
func (a *Apps) leave(p *profile, c *conn) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p.live == c {
		p.live = nil
	}
}

// admit records that the connector delivered a message from a Discord author here.
func (a *Apps) admit(p *profile, author string) {
	if author == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	p.admitted.put(author, struct{}{})
}

// admitted reports whether a Discord author's messages reached this agent.
func (a *Apps) admitted(p *profile, author string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return author != "" && p.admitted.has(author)
}

// relevance projects the connector chat app's own mention gating, free-response chats and bot admission into the connector's
// platform-neutral policy for platform. It is nil when nothing is configured to declare, so the connector's default applies. An
// explicit choice not to require mentions is declared, since the default would gate on mentions, and a policy declared for any other
// reason requires mentions unless that choice was made.
func relevance(cfg *config.Config, platform string, fronted int) *wire.Relevance {
	key := func(name string) string { return accessconfig.Of(connectorconfig.Key, name) }
	var require *bool
	if cfg.Configured(key(accessconfig.RequireMention)) {
		on := cfg.GetBool(key(accessconfig.RequireMention))
		require = &on
	}
	var free []string
	for _, entry := range cleaned(cfg.GetStringSlice(key(accessconfig.FreeChats))) {
		named, chat, scoped := strings.Cut(entry, "/")
		switch {
		case scoped && strings.EqualFold(named, platform):
			free = append(free, chat)
		case !scoped && fronted <= 1:
			free = append(free, entry)
		}
	}
	mode := strings.ToLower(strings.TrimSpace(cfg.GetString(key(accessconfig.AllowBots))))
	bots := mode == accessconfig.BotsMentions || mode == accessconfig.BotsAll
	if require == nil && len(free) == 0 && !bots {
		return nil
	}
	// Group chats gate on mentions unless the operator turned that off, so a policy declared for free chats or bots keeps the gate.
	return &wire.Relevance{Platform: platform, RequireAddress: require == nil || *require, FreeScopes: free, AllowBots: bots}
}

// fingerprint identifies credentials without keeping the secret itself.
func fingerprint(credentials wire.Credentials) string {
	sum := sha256.Sum256([]byte(credentials.ID + "\x00" + credentials.Secret))
	return hex.EncodeToString(sum[:])
}

// preview reads a Slack preview setting: nil leaves Slack's default.
func preview(value string) *bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case connectorconfig.PreviewOn:
		on := true
		return &on
	case connectorconfig.PreviewOff:
		off := false
		return &off
	}
	return nil
}

// cleaned trims entries and drops blank ones.
func cleaned(values []string) []string {
	var out []string
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			out = append(out, value)
		}
	}
	return out
}

// lowered trims, lowercases and drops blank entries.
func lowered(values []string) []string {
	out := cleaned(values)
	for i := range out {
		out[i] = strings.ToLower(out[i])
	}
	return out
}

// cut returns at most n runes of text.
func cut(text string, n int) string {
	if runes := []rune(text); len(runes) > n {
		return strings.TrimSpace(string(runes[:n]))
	}
	return text
}
