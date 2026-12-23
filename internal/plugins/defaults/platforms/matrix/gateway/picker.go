package gateway

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"maunium.net/go/mautrix/id"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/models"
	matrixconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/matrix/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/slash"
)

// Hosts holds the core registries behind the reaction-driven /model and choice pickers. Any of them may be nil, which turns the matching
// picker off.
type Hosts struct {
	Providers   *provider.Registry
	Credentials *credentials.Registry
	Models      *models.Registry
	Sessions    *sessions.Registry
	Slash       *slash.Registry
}

// Picker reactions: keycaps 1 to 10 pick a row, the letter squares pick choices 11 and 12, and the arrows page and go back.
var (
	pickKeys  = []string{"1\ufe0f\u20e3", "2\ufe0f\u20e3", "3\ufe0f\u20e3", "4\ufe0f\u20e3", "5\ufe0f\u20e3", "6\ufe0f\u20e3", "7\ufe0f\u20e3", "8\ufe0f\u20e3", "9\ufe0f\u20e3", "\U0001f51f"}
	choiceKey = []string{"1\ufe0f\u20e3", "2\ufe0f\u20e3", "3\ufe0f\u20e3", "4\ufe0f\u20e3", "5\ufe0f\u20e3", "6\ufe0f\u20e3", "7\ufe0f\u20e3", "8\ufe0f\u20e3", "9\ufe0f\u20e3", "\U0001f51f",
		"\U0001f170\ufe0f", "\U0001f171\ufe0f"}
)

// Picker navigation reactions and limits: how long a picker stays open, and the commands whose bare form gets a choice picker.
const (
	pickBack   = "\u21a9\ufe0f"
	pickBefore = "\u25c0\ufe0f"
	pickAfter  = "\u25b6\ufe0f"
	pickerKept = 30 * time.Minute
)

// choosing lists commands whose bare form gets a choice picker beside the command's own answer.
var choosing = []string{"reasoning", "fast"}

// plain drops emoji variation selectors so reactions sent with or without them compare equal.
func plain(emoji string) string { return strings.ReplaceAll(emoji, "\ufe0f", "") }

// pickProvider is one provider row of the model picker.
type pickProvider struct {
	id, label string
	instance  provider.Instance
	models    []string
}

// picker is an open reaction picker: who opened it, where, and what it currently shows.
type picker struct {
	mu      sync.Mutex
	opener  id.UserID
	place   gateway.Chat
	message string
	at      time.Time
	// Choice picker: the command and its values. Model picker: providers, the chosen one (-1 while choosing), the page, and the
	// current provider and model.
	command  string
	choices  []slash.Offer
	listing  []pickProvider
	selected int
	page     int
	current  string
	model    string
	// Set once a choice closed the picker, so taps still queued behind it do nothing.
	closed bool
}

// rows returns the labels the picker currently offers.
func (p *picker) rows() []string {
	switch {
	case p.command != "":
		out := make([]string, len(p.choices))
		for i, choice := range p.choices {
			out[i] = strings.TrimSpace(choice.Text)
			if shown := strings.TrimSpace(choice.Shown); shown != "" && shown != out[i] {
				out[i] += " (" + shown + ")"
			}
		}
		return out
	case p.selected < 0:
		out := make([]string, len(p.listing))
		for i, row := range p.listing {
			out[i] = row.label
			if row.id == p.current {
				out[i] += " (current)"
			}
		}
		return out
	}
	return p.listing[p.selected].models
}

// view renders the current page of the picker and the reactions it needs.
func (p *picker) view() (string, []string) {
	rows := p.rows()
	keys := pickKeys
	if p.command != "" {
		keys = choiceKey
	}
	pages := max(1, (len(rows)+len(keys)-1)/len(keys))
	p.page = min(max(p.page, 0), pages-1)
	start := p.page * len(keys)
	shown := rows[start:min(len(rows), start+len(keys))]
	var b strings.Builder
	switch {
	case p.command != "":
		fmt.Fprintf(&b, "Choose a value for /%s.\n\n", p.command)
	case p.selected < 0:
		b.WriteString("**Choose a provider for /model.**\n")
		if p.model != "" {
			fmt.Fprintf(&b, "Current: `%s`\n", p.model)
		}
		b.WriteString("\n")
	default:
		fmt.Fprintf(&b, "**Choose a model from %s.**\n\n", p.listing[p.selected].label)
	}
	var marks []string
	for i, row := range shown {
		fmt.Fprintf(&b, "%s %s\n", keys[i], row)
		marks = append(marks, keys[i])
	}
	if len(rows) == 0 {
		b.WriteString("No models are listed for this provider. Send /model with a model name instead.\n")
	}
	if pages > 1 {
		fmt.Fprintf(&b, "\nPage %d of %d. React %s or %s to turn the page.", p.page+1, pages, pickBefore, pickAfter)
		marks = append(marks, pickBefore, pickAfter)
	}
	if p.command == "" && p.selected >= 0 {
		fmt.Fprintf(&b, "\nReact %s to go back to the providers.", pickBack)
		marks = append(marks, pickBack)
	}
	b.WriteString("\nReact with a number to choose.")
	return b.String(), marks
}

// Command opens the reaction pickers: a bare /model opens the model picker in place of the command, and a bare command with listed
// values gets a choice picker beside the command's own answer.
func (a *account) Command(ctx context.Context, message gateway.Message) (string, bool) {
	text := strings.TrimSpace(message.Text)
	if !strings.HasPrefix(text, "/") || strings.ContainsAny(text, " \t\n") {
		return "", false
	}
	word := strings.ToLower(strings.TrimPrefix(text, "/"))
	switch {
	case word == "model" && a.hosts.Providers != nil:
		return a.openModels(ctx, message), true
	case slices.Contains(choosing, word) && a.hosts.Slash != nil:
		a.openChoices(ctx, message, word)
	}
	return "", false
}

// currentModel returns the session, provider and model of the person's current session in the chat.
func (a *account) currentModel(ctx context.Context, place gateway.Chat, person gateway.Person) (string, string, string) {
	listed, err := a.link.Resumable(ctx, place, person)
	if err != nil {
		return "", "", ""
	}
	for _, each := range listed {
		if !each.Current {
			continue
		}
		if a.hosts.Sessions == nil {
			return each.ID, "", ""
		}
		store, err := a.hosts.Sessions.Of(a.link.Config)
		if err != nil {
			return each.ID, "", ""
		}
		record, err := store.Get(ctx, each.ID)
		if err != nil {
			return each.ID, "", ""
		}
		return each.ID, record.GetProvider(), record.GetModel()
	}
	return "", "", ""
}

// catalog returns a provider's model IDs, from the cached listing unless fresh asks for the network.
func (a *account) catalog(ctx context.Context, instance provider.Instance, fresh bool) []string {
	if a.hosts.Models == nil || a.hosts.Credentials == nil {
		return nil
	}
	viewed, _ := a.hosts.Credentials.View(instance, "", instance.Account, nil)
	var found models.Catalog
	if fresh {
		found = a.hosts.Models.Host().Catalog(ctx, a.link.Config, viewed.Route, false)
	} else {
		found, _ = a.hosts.Models.Host().CachedCatalog(a.link.Config, viewed.Route)
	}
	out := make([]string, 0, len(found.Rows))
	for _, row := range found.Rows {
		out = append(out, row.Facts.ID)
	}
	return out
}

// openModels posts the model picker: providers first, then the chosen provider's models, edited in place.
func (a *account) openModels(ctx context.Context, message gateway.Message) string {
	var listing []pickProvider
	for _, instance := range a.hosts.Providers.Instances(a.link.Config) {
		if !instance.Hidden {
			listing = append(listing, pickProvider{id: instance.ID, label: instance.Label(), instance: instance})
		}
	}
	if len(listing) == 0 {
		return "No providers are set up yet. Add one in /settings, then send /model again."
	}
	_, current, model := a.currentModel(ctx, message.Chat, message.From)
	p := &picker{opener: id.UserID(message.From.ID), place: message.Chat, at: time.Now(), listing: listing, selected: -1, current: current,
		model: model}
	if len(listing) == 1 {
		p.selected = 0
		p.listing[0].models = a.catalog(ctx, p.listing[0].instance, true)
	}
	if !a.postPicker(ctx, p, message.ID) {
		return "The model picker could not be shown. Send /model with a model name instead."
	}
	return ""
}

// openChoices posts a choice picker for a bare command whose argument has listed values.
func (a *account) openChoices(ctx context.Context, message gateway.Message, command string) {
	session, _, _ := a.currentModel(ctx, message.Chat, message.From)
	offered := a.hosts.Slash.Complete(ctx, a.link.Config, "/"+command+" ", slash.Where{Session: session, Platform: matrixconfig.Name})
	var choices []slash.Offer
	for _, offer := range offered.Offers {
		if strings.TrimSpace(offer.Text) != "" {
			choices = append(choices, offer)
		}
	}
	if len(choices) == 0 {
		return
	}
	a.postPicker(ctx, &picker{opener: id.UserID(message.From.ID), place: message.Chat, at: time.Now(), command: command, choices: choices,
		selected: -1}, message.ID)
}

// postPicker sends the picker's first view, seeds its reactions, and keeps it open.
func (a *account) postPicker(ctx context.Context, p *picker, reply string) bool {
	text, marks := p.view()
	sent, err := a.Send(ctx, p.place, gateway.Outgoing{Text: text, Reply: reply})
	if err != nil || sent.ID() == "" {
		a.link.Log().Warn().Err(err).Msg("Failed to post a Matrix picker")
		return false
	}
	p.message = sent.ID()
	a.mu.Lock()
	if a.pickers == nil {
		a.pickers = map[string]*picker{}
	}
	for key, open := range a.pickers {
		if time.Since(open.at) > pickerKept {
			delete(a.pickers, key)
		}
	}
	a.pickers[p.message] = p
	a.mu.Unlock()
	a.seed(ctx, p.place, p.message, marks)
	return true
}

// seed adds the picker's reactions in order so people only have to tap them.
func (a *account) seed(ctx context.Context, place gateway.Chat, message string, marks []string) {
	a.background(func(ctx context.Context) {
		for _, mark := range marks {
			if err := a.React(ctx, place, message, mark); err != nil {
				a.link.Log().Debug().Err(err).Str("emoji", mark).Msg("Failed to seed a Matrix picker reaction")
				return
			}
		}
	})
}

// picked handles a reaction on an open picker. Only the person who opened it may use it. It reports whether the reaction belonged to a
// picker, so it is not forwarded as an ordinary reaction.
func (a *account) picked(ctx context.Context, sender id.UserID, target id.EventID, emoji string) bool {
	a.mu.Lock()
	p := a.pickers[string(target)]
	a.mu.Unlock()
	if p == nil {
		return false
	}
	if time.Since(p.at) > pickerKept {
		a.mu.Lock()
		delete(a.pickers, string(target))
		a.mu.Unlock()
		return true
	}
	if sender != p.opener {
		return true
	}
	// The picker answers off the sync loop: a provider pick fetches its model list, and edits go to the homeserver. The picker's own lock
	// keeps one person's quick taps in order.
	a.background(func(ctx context.Context) { a.choose(ctx, p, sender, emoji) })
	return true
}

// choose applies one reaction of the person who opened picker p.
func (a *account) choose(ctx context.Context, p *picker, sender id.UserID, emoji string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	keys := pickKeys
	if p.command != "" {
		keys = choiceKey
	}
	index := slices.IndexFunc(keys, func(key string) bool { return plain(key) == plain(emoji) })
	rows := p.rows()
	pages := max(1, (len(rows)+len(keys)-1)/len(keys))
	update := func() {
		text, marks := p.view()
		if err := a.Edit(ctx, p.place, p.message, gateway.Outgoing{Text: text}); err != nil {
			a.link.Log().Warn().Err(err).Msg("Failed to update a Matrix picker")
		}
		a.seed(ctx, p.place, p.message, marks)
	}
	done := func(text, command string) {
		p.closed = true
		a.mu.Lock()
		delete(a.pickers, p.message)
		a.mu.Unlock()
		if err := a.Edit(ctx, p.place, p.message, gateway.Outgoing{Text: text}); err != nil {
			a.link.Log().Warn().Err(err).Msg("Failed to close a Matrix picker")
		}
		// The choice runs as the person's own command so it takes the normal command path and its access rules.
		a.link.Receive(gateway.Message{Chat: p.place, From: gateway.Person{ID: string(sender), Name: a.named(ctx, id.RoomID(p.place.ID), sender),
			Aliases: []string{sender.Localpart()}}, Text: command, Mentioned: true})
	}
	switch plain(emoji) {
	case plain(pickBefore):
		if p.page > 0 {
			p.page--
			update()
		}
		return
	case plain(pickAfter):
		if p.page < pages-1 {
			p.page++
			update()
		}
		return
	case plain(pickBack):
		if p.command == "" && p.selected >= 0 && len(p.listing) > 1 {
			p.selected, p.page = -1, 0
			update()
		}
		return
	}
	at := p.page*len(keys) + index
	if index < 0 || at >= len(rows) {
		return
	}
	switch {
	case p.command != "":
		value := strings.TrimSpace(p.choices[at].Text)
		done("Setting /"+p.command+" to `"+value+"`.", "/"+p.command+" "+value)
	case p.selected < 0:
		p.selected, p.page = at, 0
		p.listing[at].models = a.catalog(ctx, p.listing[at].instance, true)
		update()
	default:
		row := p.listing[p.selected]
		model := row.models[at]
		done("Switching to `"+model+"` on "+row.label+".", "/model "+model+" --provider "+row.id)
	}
}
