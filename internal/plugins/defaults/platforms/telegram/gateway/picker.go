package gateway

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/models"
	telegramconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/telegram/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Picker layout: providers per page, models per page, picker lifetime, and the button text budget a phone shows on a full-width button.
const (
	providerPage = 10
	modelPage    = 8
	pickerKept   = 30 * time.Minute
	labelBudget  = 44
	picksMost    = 64
)

// pickPrefix starts the callback data of picker buttons, which the bot handles itself.
const pickPrefix = "tp:"

// Commands whose bare form opens a choice picker beside the command's own answer.
var choosing = []string{"reasoning", "fast"}

// pickProvider is one provider row of the /model picker: its ID, label, and models in provider order with their picker notes.
type pickProvider struct {
	id, label string
	models    []string
	notes     []string
	listed    bool
	instance  provider.Instance
}

// picker is an open /model or choice picker: who opened it, where it is, and what it shows.
type picker struct {
	mu       sync.Mutex
	opener   string
	place    gateway.Chat
	message  string
	at       time.Time
	command  string
	choices  []slash.Offer
	model    string
	current  string
	selected int
	page     int
	listing  []pickProvider
}

// pickKey identifies a picker by chat and message.
func pickKey(chat, message string) string { return chat + "\x00" + message }

// keepPicker stores an open picker, dropping expired ones and the oldest past picksMost.
func (b *bot) keepPicker(p *picker) {
	b.mu.Lock()
	defer b.mu.Unlock()
	oldest, oldestKey := time.Now(), ""
	for key, each := range b.pickers {
		switch {
		case time.Since(each.at) > pickerKept:
			delete(b.pickers, key)
		case each.at.Before(oldest):
			oldest, oldestKey = each.at, key
		}
	}
	if len(b.pickers) >= picksMost && oldestKey != "" {
		delete(b.pickers, oldestKey)
	}
	b.pickers[pickKey(p.place.ID, p.message)] = p
}

// currentModel returns the provider and model of the session the person's chat uses, read from its record.
func (b *bot) currentModel(ctx context.Context, place gateway.Chat, person gateway.Person) (string, string, string) {
	listed, err := b.link.Resumable(ctx, place, person)
	if err != nil {
		return "", "", ""
	}
	for _, each := range listed {
		if !each.Current {
			continue
		}
		if b.hosts.Sessions == nil {
			return each.ID, "", ""
		}
		store, err := b.hosts.Sessions.Of(b.link.Config)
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

// providers lists the visible providers with model counts from cached listings, without waiting on the network.
func (b *bot) providers() []pickProvider {
	cfg := b.link.Config
	var out []pickProvider
	for _, instance := range b.hosts.Providers.Instances(cfg) {
		if instance.Hidden {
			continue
		}
		row := pickProvider{id: instance.ID, label: instance.Label(), instance: instance}
		if b.hosts.Models != nil && b.hosts.Credentials != nil {
			viewed, _ := b.hosts.Credentials.View(instance, "", instance.Account, nil)
			if catalog, ok := b.hosts.Models.Host().CachedCatalog(cfg, viewed.Route); ok {
				row.fill(catalog)
			}
		}
		out = append(out, row)
	}
	return out
}

// fill copies a catalog's models and notes into the row.
func (p *pickProvider) fill(catalog models.Catalog) {
	p.models, p.notes, p.listed = nil, nil, true
	for _, row := range catalog.Rows {
		p.models = append(p.models, row.Facts.ID)
		p.notes = append(p.notes, row.Note)
	}
}

// openModels posts the inline /model picker: a provider list that drills down into each provider's models, edited in place. Picking a
// model sends /model with that model and provider as the person's own command, so the session switches through the normal command path.
func (b *bot) openModels(ctx context.Context, message gateway.Message) string {
	if b.hosts.Providers == nil {
		return ""
	}
	listing := b.providers()
	if len(listing) == 0 {
		return "No providers are set up yet. Add one in /settings, then send /model again."
	}
	_, current, model := b.currentModel(ctx, message.Chat, message.From)
	p := &picker{opener: message.From.ID, place: message.Chat, at: time.Now(), listing: listing, current: current, model: model, selected: -1}
	text, rows := p.providerView(0)
	sent, err := b.Send(ctx, message.Chat, gateway.Outgoing{Text: render(text), Buttons: rows, Reply: message.ID})
	if err != nil {
		b.link.Log().Warn().Err(err).Msg("Failed to post the model picker")
		return "The model picker could not be shown. Send /model with a model name instead."
	}
	p.message = sent.ID()
	b.keepPicker(p)
	return ""
}

// openChoices posts a choice picker for a bare command whose argument has listed values, such as /reasoning, beside the command's own
// answer. Picking a value sends the command with that value as the person's own command.
func (b *bot) openChoices(ctx context.Context, message gateway.Message, command string) {
	if b.hosts.Slash == nil {
		return
	}
	session, _, _ := b.currentModel(ctx, message.Chat, message.From)
	offered := b.hosts.Slash.Complete(ctx, b.link.Config, "/"+command+" ", slash.Where{Session: session, Platform: telegramconfig.Name})
	var choices []slash.Offer
	for _, offer := range offered.Offers {
		if strings.TrimSpace(offer.Text) != "" {
			offer.Text = strings.TrimSpace(offer.Text)
			choices = append(choices, offer)
		}
	}
	if len(choices) == 0 || len(choices) > buttonsMost {
		return
	}
	p := &picker{opener: message.From.ID, place: message.Chat, at: time.Now(), command: command, choices: choices}
	var buttons []gateway.Button
	for i, choice := range choices {
		buttons = append(buttons, gateway.Button{Label: shownOr(choice.Shown, choice.Text), Data: pickPrefix + "c:" + strconv.Itoa(i)})
	}
	sent, err := b.Send(ctx, message.Chat, gateway.Outgoing{Text: render("Choose a value for /" + command + "."), Buttons: pairs(buttons)})
	if err != nil {
		b.link.Log().Debug().Err(err).Str("command", command).Msg("Failed to post a choice picker")
		return
	}
	p.message = sent.ID()
	b.keepPicker(p)
}

// shownOr returns shown when it is set, or text.
func shownOr(shown, text string) string {
	if strings.TrimSpace(shown) != "" {
		return strings.TrimSpace(shown)
	}
	return text
}

// pairs lays buttons out two per row, which keeps labels readable on a phone.
func pairs(buttons []gateway.Button) [][]gateway.Button {
	var rows [][]gateway.Button
	for i := 0; i < len(buttons); i += 2 {
		rows = append(rows, buttons[i:min(i+2, len(buttons))])
	}
	return rows
}

// navigation returns the previous, position, and next buttons of a paged list.
func navigation(page, pages int, kind string) []gateway.Button {
	var row []gateway.Button
	if page > 0 {
		row = append(row, gateway.Button{Label: "◀ Prev", Data: pickPrefix + kind + ":" + strconv.Itoa(page-1)})
	}
	row = append(row, gateway.Button{Label: fmt.Sprintf("%d/%d", page+1, pages), Data: pickPrefix + "n"})
	if page < pages-1 {
		row = append(row, gateway.Button{Label: "Next ▶", Data: pickPrefix + kind + ":" + strconv.Itoa(page+1)})
	}
	return row
}

// pageOf returns the bounds of page of a list of total items in pages of size, clamping page.
func pageOf(total, size, page int) (int, int, int, int) {
	pages := max((total+size-1)/size, 1)
	page = min(max(page, 0), pages-1)
	return page, pages, page * size, min(page*size+size, total)
}

// providerView renders the provider list at page.
func (p *picker) providerView(page int) (string, [][]gateway.Button) {
	page, pages, start, end := pageOf(len(p.listing), providerPage, page)
	p.page = page
	var buttons []gateway.Button
	label := p.current
	for i, row := range p.listing[start:end] {
		text := row.label
		if row.listed {
			text += " (" + strconv.Itoa(len(row.models)) + ")"
		}
		if row.id == p.current {
			text, label = "✓ "+text, row.label
		}
		buttons = append(buttons, gateway.Button{Label: text, Data: pickPrefix + "p:" + strconv.Itoa(start+i)})
	}
	rows := pairs(buttons)
	if pages > 1 {
		rows = append(rows, navigation(page, pages, "pv"))
	}
	rows = append(rows, []gateway.Button{{Label: "✖ Cancel", Data: pickPrefix + "x"}})
	model := p.model
	if model == "" {
		model = "unknown"
	}
	text := "⚙ **Model**\n\nCurrent model: `" + model + "`\nProvider: " + shownOr(label, "unknown") + "\n\nSelect a provider"
	if pages > 1 {
		text += fmt.Sprintf(" (%d–%d of %d)", start+1, end, len(p.listing))
	}
	return text + ":", rows
}

// modelView renders the selected provider's models at page.
func (p *picker) modelView(page int) (string, [][]gateway.Button) {
	row := p.listing[p.selected]
	page, pages, start, end := pageOf(len(row.models), modelPage, page)
	p.page = page
	labels := modelLabels(row.models, row.notes)
	var rows [][]gateway.Button
	for i := start; i < end; i++ {
		rows = append(rows, []gateway.Button{{Label: labels[i], Data: pickPrefix + "m:" + strconv.Itoa(i)}})
	}
	if pages > 1 {
		rows = append(rows, navigation(page, pages, "mg"))
	}
	rows = append(rows, []gateway.Button{{Label: "◀ Back", Data: pickPrefix + "b"}, {Label: "✖ Cancel", Data: pickPrefix + "x"}})
	text := "⚙ **Model**\n\nProvider: **" + row.label + "**"
	if pages > 1 {
		text += fmt.Sprintf(" (%d–%d of %d)", start+1, end, len(row.models))
	}
	if len(row.models) == 0 {
		return text + "\n\nThis provider lists no models right now. Send /model with a model name instead.", rows
	}
	return text + "\nSelect a model:", rows
}

// picked reports whether pressed is a picker press and handles it. The press may fetch a provider's model list and edits the card, so it
// runs beside the update loop rather than stalling every later update.
func (b *bot) picked(pressed gateway.Message) bool {
	data, ok := strings.CutPrefix(pressed.Press.Data, pickPrefix)
	if !ok {
		return false
	}
	go b.pick(pressed, data)
	return true
}

// pick handles a press of a picker button: only its opener may use it, and only while it is open.
func (b *bot) pick(pressed gateway.Message, data string) {
	ctx := b.link.Context()
	answer := func(text string) { b.Acknowledge(ctx, *pressed.Press, text) }
	if !b.link.Lets(pressed.Chat, pressed.From) {
		answer("You are not allowed to use this picker.")
		return
	}
	b.mu.Lock()
	p := b.pickers[pickKey(pressed.Chat.ID, pressed.Press.Message)]
	b.mu.Unlock()
	if p == nil || time.Since(p.at) > pickerKept {
		answer("This picker has expired. Send the command again.")
		return
	}
	if p.opener != pressed.From.ID {
		answer("Only the person who opened this picker can use it.")
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	// Another press of the same picker may have closed it while this one waited.
	b.mu.Lock()
	open := b.pickers[pickKey(p.place.ID, p.message)] == p
	b.mu.Unlock()
	if !open {
		answer("This picker has expired. Send the command again.")
		return
	}
	kind, arg, _ := strings.Cut(data, ":")
	index, parsed := strconv.Atoi(arg)
	show := func(text string, rows [][]gateway.Button) {
		answer("")
		if err := b.Edit(ctx, p.place, p.message, gateway.Outgoing{Text: render(text), Buttons: rows}); err != nil {
			b.link.Log().Warn().Err(err).Msg("Failed to update the picker")
		}
	}
	closePicker := func(text string) {
		b.mu.Lock()
		delete(b.pickers, pickKey(p.place.ID, p.message))
		b.mu.Unlock()
		show(text, nil)
	}
	command := func(text string) {
		b.link.Receive(gateway.Message{Chat: p.place, From: pressed.From, Text: text, Mentioned: true})
	}
	switch {
	case kind == "n":
		answer("")
	case kind == "x":
		closePicker("Picker closed.")
	case kind == "c" && parsed == nil && index >= 0 && index < len(p.choices):
		value := p.choices[index].Text
		closePicker("Setting /" + p.command + " to `" + value + "`.")
		command("/" + p.command + " " + value)
	case kind == "pv" && parsed == nil:
		show(p.providerView(index))
	case kind == "b":
		p.selected = -1
		show(p.providerView(0))
	case kind == "p" && parsed == nil && index >= 0 && index < len(p.listing):
		p.selected = index
		row := &p.listing[index]
		if b.hosts.Models != nil && b.hosts.Credentials != nil {
			viewed, _ := b.hosts.Credentials.View(row.instance, "", row.instance.Account, nil)
			row.fill(b.hosts.Models.Host().Catalog(ctx, b.link.Config, viewed.Route, false))
		}
		show(p.modelView(0))
	case kind == "mg" && parsed == nil && p.selected >= 0:
		show(p.modelView(index))
	case kind == "m" && parsed == nil && p.selected >= 0 && index >= 0 && index < len(p.listing[p.selected].models):
		row := p.listing[p.selected]
		model := row.models[index]
		closePicker("Switching to `" + model + "` on " + row.label + ".")
		command("/model " + strs.Quote(model) + " --provider " + strs.Quote(row.id))
	default:
		answer("That choice is no longer available. Send the command again.")
	}
}

// labelRoomLeast is the least room a shortened label keeps: a head, the ellipsis, and a tail, however long its note is.
const labelRoomLeast = 8

// labelRoom returns the room a label has before its note.
func labelRoom(note string) int {
	if note == "" {
		return labelBudget
	}
	return max(labelBudget-(len([]rune(note))+3), labelRoomLeast)
}

// withNote appends a picker note to a label.
func withNote(label, note string) string {
	if note == "" {
		return label
	}
	return label + " · " + note
}

// sharedPrefix returns the namespace every model ID shares, cut after a dot so no label starts mid-word, when some ID is over the label
// budget; it is computed over the whole list so labels stay stable across pages.
func sharedPrefix(ids []string) string {
	if len(ids) < 2 || slices.IndexFunc(ids, func(id string) bool { return len([]rune(id)) > labelBudget }) < 0 {
		return ""
	}
	common := ids[0]
	for _, id := range ids[1:] {
		for !strings.HasPrefix(id, common) {
			common = common[:len(common)-1]
		}
	}
	cut := strings.LastIndexByte(common, '.') + 1
	for _, id := range ids {
		if len(id) <= cut {
			return ""
		}
	}
	return common[:cut]
}

// shortLabel returns a model ID without the shared namespace and its path; over budget, the middle goes so the distinguishing tail stays.
func shortLabel(id, prefix, note string) string {
	short := strings.TrimPrefix(id, prefix)
	if at := strings.LastIndexByte(short, '/'); at >= 0 {
		short = short[at+1:]
	}
	chars, room := []rune(short), max(labelRoom(note), labelRoomLeast)
	if len(chars) > room {
		head := max(room/3, 4)
		chars = append(append(append([]rune{}, chars[:head]...), '\u2026'), chars[len(chars)-(room-head-1):]...)
	}
	return withNote(string(chars), note)
}

// aroundDifference shortens name to room, keeping a short head and the span where it differs from its look-alikes.
func aroundDifference(name string, others []string, room int) string {
	chars, room := []rune(name), max(room, labelRoomLeast)
	if len(chars) <= room {
		return name
	}
	diff := 0
	for _, other := range others {
		shared := 0
		for o := []rune(other); shared < len(chars) && shared < len(o) && chars[shared] == o[shared]; shared++ {
		}
		diff = max(diff, shared)
	}
	if diff < room-4 {
		return string(chars[:room-1]) + "\u2026"
	}
	head := max(room/4, 4)
	start := max(diff-4, head+1)
	body := chars[start:min(start+room-head-1, len(chars))]
	if start+len(body) < len(chars) {
		body = append(append([]rune{}, body[:len(body)-1]...), '\u2026')
	}
	return string(chars[:head]) + "\u2026" + string(body)
}

// clashes returns the groups of indexes whose labels read the same.
func clashes(labels []string) [][]int {
	groups := map[string][]int{}
	var order []string
	for i, label := range labels {
		if _, seen := groups[label]; !seen {
			order = append(order, label)
		}
		groups[label] = append(groups[label], i)
	}
	var out [][]int
	for _, label := range order {
		if len(groups[label]) > 1 {
			out = append(out, groups[label])
		}
	}
	return out
}

// modelLabels returns readable button labels for a whole catalog, unique within it: IDs whose shortened names collide are shortened
// again around the span where they differ, and a catalog position is the last resort, so two buttons never read the same while selecting
// different models. The full model ID is what a press selects.
func modelLabels(ids, notes []string) []string {
	prefix := sharedPrefix(ids)
	note := func(i int) string {
		if i < len(notes) {
			return notes[i]
		}
		return ""
	}
	labels, bare := make([]string, len(ids)), make([]string, len(ids))
	for i, id := range ids {
		labels[i], bare[i] = shortLabel(id, prefix, note(i)), shortLabel(id, prefix, "")
	}
	for _, group := range clashes(bare) {
		for _, i := range group {
			var others []string
			for _, j := range group {
				if ids[j] != ids[i] {
					others = append(others, ids[j])
				}
			}
			if len(others) == 0 {
				others = []string{""}
			}
			labels[i] = withNote(aroundDifference(ids[i], others, labelRoom(note(i))), note(i))
		}
	}
	for _, group := range clashes(labels) {
		for _, i := range group {
			tag := " #" + strconv.Itoa(i+1)
			labels[i] = withNote(aroundDifference(ids[i], []string{""}, labelRoom(note(i))-len(tag))+tag, note(i))
		}
	}
	return labels
}
