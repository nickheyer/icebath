package gateway

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// post represents the top-level Meta WhatsApp Cloud webhook payload.
type post struct {
	Object string `json:"object"`
	Entry  []struct {
		// WhatsApp Business Account ID for this entry.
		ID      string `json:"id"`
		Changes []struct {
			Field string `json:"field"`
			Value struct {
				Metadata struct {
					ID      string `json:"phone_number_id"`
					Display string `json:"display_phone_number"`
				} `json:"metadata"`
				Contacts []struct {
					ID      string `json:"wa_id"`
					Profile struct {
						Name string `json:"name"`
					} `json:"profile"`
				} `json:"contacts"`
				Messages []incoming `json:"messages"`
				Statuses []status   `json:"statuses"`
				Errors   []problem  `json:"errors"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

// problem describes a Graph API webhook error object.
type problem struct {
	Code    int    `json:"code"`
	Title   string `json:"title"`
	Message string `json:"message"`
	Data    struct {
		Details string `json:"details"`
	} `json:"error_data"`
}

// said formats a problem into a single log line.
func (p problem) said() string {
	return fmt.Sprintf("%d %s", p.Code, strs.Filled(p.Data.Details, p.Message, p.Title))
}

// status describes a delivery status callback for an outgoing message.
type status struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	Recipient string    `json:"recipient_id"`
	Errors    []problem `json:"errors"`
}

// media describes an incoming Cloud API media attachment.
type media struct {
	ID       string `json:"id"`
	MIME     string `json:"mime_type"`
	Caption  string `json:"caption"`
	Filename string `json:"filename"`
	Voice    bool   `json:"voice"`
}

type incoming struct {
	From      string `json:"from"`
	ID        string `json:"id"`
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	// Group ID for group webhooks (field name varies across payloads).
	Group string          `json:"group_id"`
	Chat  json.RawMessage `json:"chat"`
	Text  struct {
		Body string `json:"body"`
	} `json:"text"`
	Image    *media `json:"image"`
	Audio    *media `json:"audio"`
	Video    *media `json:"video"`
	Document *media `json:"document"`
	Sticker  *media `json:"sticker"`
	Button   *struct {
		Payload string `json:"payload"`
		Text    string `json:"text"`
	} `json:"button"`
	Interactive *struct {
		Button *chosen `json:"button_reply"`
		Row    *chosen `json:"list_reply"`
	} `json:"interactive"`
	Location *struct {
		Latitude  float64 `json:"latitude"`
		Longitude float64 `json:"longitude"`
		Name      string  `json:"name"`
		Address   string  `json:"address"`
	} `json:"location"`
	Contacts []card `json:"contacts"`
	Reaction *struct {
		Message string `json:"message_id"`
		Emoji   string `json:"emoji"`
	} `json:"reaction"`
	Context *struct {
		ID   string `json:"id"`
		From string `json:"from"`
	} `json:"context"`
}

// chosen represents a selected button or list row from an interactive reply.
type chosen struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// card represents a shared contact vCard in a Cloud API webhook.
type card struct {
	Name struct {
		Formatted string `json:"formatted_name"`
		First     string `json:"first_name"`
		Last      string `json:"last_name"`
	} `json:"name"`
	Org struct {
		Company string `json:"company"`
	} `json:"org"`
	Phones []struct {
		Phone string `json:"phone"`
	} `json:"phones"`
	Emails []struct {
		Email string `json:"email"`
	} `json:"emails"`
}

// shared formats a shared contact card into a readable summary for the agent.
func (c card) shared() string {
	name := strs.Filled(c.Name.Formatted, strings.TrimSpace(c.Name.First+" "+c.Name.Last))
	shared := "[Shared contact " + strs.Filled(name, "(unnamed)")
	if company := strings.TrimSpace(c.Org.Company); company != "" {
		shared += " at " + company
	}
	var reached []string
	for _, phone := range c.Phones {
		reached = append(reached, strings.TrimSpace(phone.Phone))
	}
	for _, email := range c.Emails {
		reached = append(reached, strings.TrimSpace(email.Email))
	}
	if reached = slices.DeleteFunc(reached, func(way string) bool { return way == "" }); len(reached) > 0 {
		shared += ", " + strs.And(reached)
	}
	return shared + "]"
}

// located formats a shared location with coordinates and a Google Maps link.
func located(name, address string, latitude, longitude float64) string {
	at := fmt.Sprintf("%g, %g", latitude, longitude)
	place := strings.Trim(strings.Join([]string{strings.TrimSpace(name), strings.TrimSpace(address)}, ", "), ", ")
	return fmt.Sprintf("[Shared %s at %s: https://maps.google.com/?q=%s]", strs.Filled(place, "location"), at,
		url.QueryEscape(at))
}

// kept caches an incoming or outgoing message for quote resolution and 24-hour window re-engagement queueing.
type kept struct {
	text  string
	files []gateway.File
	own   bool
	// Last reaction emoji from the user, since Meta sends empty strings when clearing reactions.
	mark string
	// True for template reminder notifications sent when queueing messages.
	template bool
	to       string
	message  map[string]any
	order    int64
}

// keep caches a message by ID, evicting the oldest entry once saidKept is reached. Caller must hold n.mu.
func (n *number) keep(id string, message *kept) {
	if id == "" {
		return
	}
	if _, known := n.said[id]; !known {
		if n.ids = append(n.ids, id); len(n.ids) > saidKept {
			delete(n.said, n.ids[0])
			n.ids = n.ids[1:]
		}
	}
	n.said[id] = message
}

// Posted handles Meta webhook verification (GET) and signed webhook deliveries (POST).
func (n *number) Posted(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		query := r.URL.Query()
		if n.verify == "" {
			http.Error(w, "No verify token is configured for this number.", http.StatusServiceUnavailable)
			return
		}
		if query.Get("hub.mode") != "subscribe" || query.Get("hub.challenge") == "" {
			http.Error(w, "Invalid Meta webhook verification request.", http.StatusBadRequest)
			return
		}
		if subtle.ConstantTimeCompare([]byte(query.Get("hub.verify_token")), []byte(n.verify)) != 1 {
			http.Error(w, "Invalid verify token.", http.StatusForbidden)
			return
		}
		io.WriteString(w, query.Get("hub.challenge"))
		return
	}
	if n.secret == "" {
		http.Error(w, "No app secret is configured; webhook requests cannot be verified.", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost+1))
	if err != nil {
		http.Error(w, "Failed to read webhook request body.", http.StatusBadRequest)
		return
	}
	if len(body) > maxPost {
		http.Error(w, "Webhook request body exceeds maximum size.", http.StatusRequestEntityTooLarge)
		return
	}
	mac := hmac.New(sha256.New, []byte(n.secret))
	mac.Write(body)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(strings.ToLower(strings.TrimSpace(r.Header.Get("X-Hub-Signature-256")))), []byte(want)) != 1 {
		n.mu.Lock()
		n.forged++
		n.mu.Unlock()
		n.link.Log().Warn().Int("length", len(body)).
			Msg("Rejected WhatsApp Business webhook with invalid signature")
		http.Error(w, "Invalid webhook signature.", http.StatusForbidden)
		return
	}
	var p post
	if json.Unmarshal(body, &p) != nil {
		http.Error(w, "Invalid WhatsApp webhook payload.", http.StatusBadRequest)
		return
	}
	// Acknowledge immediately so Meta does not retry delivery while messages are processed.
	w.WriteHeader(http.StatusOK)
	// Ignore non-WhatsApp objects (such as Facebook Page subscriptions).
	if p.Object != "whatsapp_business_account" {
		n.link.Log().Debug().Str("object", p.Object).Msg("Ignored non-WhatsApp Meta webhook event")
		return
	}
	for _, entry := range p.Entry {
		// Ignore events from other WhatsApp Business accounts when WABA ID filtering is configured.
		if n.business != "" && entry.ID != n.business {
			n.link.Log().Warn().Str("account", entry.ID).Str("wanted", n.business).
				Msg("Ignored webhook for another WhatsApp Business account")
			continue
		}
		for _, change := range entry.Changes {
			value := change.Value
			if change.Field != "messages" {
				continue
			}
			// Ignore events addressed to other phone numbers on the same app.
			if value.Metadata.ID != n.id {
				n.link.Log().Debug().Str("number", value.Metadata.ID).Msg("Ignored webhook for another WhatsApp phone number")
				continue
			}
			if display := digits(value.Metadata.Display); display != "" {
				n.mu.Lock()
				n.display = display
				n.mu.Unlock()
			}
			names := map[string]string{}
			for _, contact := range value.Contacts {
				names[contact.ID] = strings.TrimSpace(contact.Profile.Name)
			}
			for _, m := range value.Messages {
				n.arrived(m, names[m.From])
			}
			for _, s := range value.Statuses {
				n.delivered(s)
			}
			for _, e := range value.Errors {
				n.link.Log().Warn().Str("problem", e.said()).Msg("WhatsApp reported an account problem")
			}
		}
	}
}

// fresh reports whether message ID id has not been processed recently, recording duplicates.
func (n *number) fresh(id string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if id == "" {
		return true
	}
	if n.seen[id] {
		n.duplicates++
		return false
	}
	n.seen[id] = true
	if n.posts = append(n.posts, id); len(n.posts) > seenKept {
		delete(n.seen, n.posts[0])
		n.posts = n.posts[1:]
	}
	return true
}

// wrote updates cached contact metadata and the last message ID for read receipts, evicting an unqueued contact if full.
func (n *number) wrote(person, name, id string) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	known := n.people[person]
	if known == nil {
		if len(n.people) >= lastKept {
			for other := range n.people {
				if len(n.held[other]) == 0 {
					delete(n.people, other)
					break
				}
			}
		}
		known = &writer{}
		n.people[person] = known
	}
	known.name = strs.Filled(name, known.name)
	if id != "" {
		known.last = id
	}
	return known.name
}

// hand increments the accepted counter and delivers a message to the host.
func (n *number) hand(out gateway.Message) {
	n.mu.Lock()
	n.accepted++
	n.mu.Unlock()
	n.link.Receive(out)
}

// arrived processes an incoming direct message, flushing queued re-engagement replies first. Group messages are skipped.
func (n *number) arrived(m incoming, name string) {
	if m.Group != "" || len(m.Chat) > 0 && string(m.Chat) != "null" {
		n.link.Log().Warn().Str("message", m.ID).Str("group", strs.Filled(m.Group, string(m.Chat))).
			Msg("Ignored WhatsApp group message; WhatsApp Business supports direct chats only")
		return
	}
	if m.From == "" || !n.fresh(m.ID) {
		return
	}
	at := time.Now()
	if seconds, err := strconv.ParseInt(m.Timestamp, 10, 64); err == nil {
		at = time.Unix(seconds, 0)
	}
	last := m.ID
	if m.Reaction != nil {
		last = ""
	}
	name = n.wrote(m.From, name, last)
	place := gateway.Chat{ID: m.From, Kind: gateway.Direct, Title: name}
	from := gateway.Person{ID: m.From, Name: name, Aliases: []string{"+" + m.From}}
	if m.Reaction != nil {
		n.reacted(m, place, from)
		return
	}
	if queue, done := n.reopen(m.From); queue != nil {
		go n.flush(m.From, queue, done)
	}
	picked := ""
	switch {
	case m.Interactive != nil && m.Interactive.Button != nil:
		picked = m.Interactive.Button.ID
	case m.Interactive != nil && m.Interactive.Row != nil:
		picked = m.Interactive.Row.ID
	}
	if picked != "" {
		press := &gateway.Press{Data: picked}
		if m.Context != nil {
			press.Message = m.Context.ID
		}
		n.hand(gateway.Message{ID: m.ID, Chat: place, From: from, Press: press, Time: at})
		return
	}
	out := gateway.Message{ID: m.ID, Chat: place, From: from, Text: m.Text.Body, Mentioned: true, Time: at}
	// Template quick replies do not carry callback data, so treat them as plain text.
	if m.Button != nil {
		out.Text = strs.Filled(m.Button.Text, m.Button.Payload)
	}
	add := func(kind string, file *media, name string) {
		if file == nil {
			return
		}
		if file.Voice {
			kind = gateway.Voice
		}
		out.Files = append(out.Files, gateway.File{Kind: kind, ID: file.ID, MIME: file.MIME, Name: strs.Filled(file.Filename, name),
			Caption: file.Caption})
		out.Text = strs.Filled(out.Text, file.Caption)
	}
	add(gateway.Image, m.Image, "image.jpg")
	add(gateway.Audio, m.Audio, "audio.ogg")
	add(gateway.Video, m.Video, "video.mp4")
	add(gateway.Document, m.Document, "")
	add(gateway.Sticker, m.Sticker, "sticker.webp")
	if where := m.Location; where != nil {
		out.Text = strings.TrimSpace(out.Text + "\n" + located(where.Name, where.Address, where.Latitude, where.Longitude))
	}
	for _, c := range m.Contacts {
		out.Text = strings.TrimSpace(out.Text + "\n" + c.shared())
	}
	n.mu.Lock()
	n.keep(m.ID, &kept{text: out.Text, files: slices.Clone(out.Files)})
	n.mu.Unlock()
	if m.Context != nil && m.Context.ID != "" {
		var files []gateway.File
		out.Reply, files = n.quote(m.Context.ID, m.Context.From, from)
		// Include attachments from the quoted message so the agent has full context.
		for _, file := range files {
			if !slices.ContainsFunc(out.Files, func(f gateway.File) bool { return f.ID == file.ID && f.URL == file.URL }) {
				out.Files = append(out.Files, file)
			}
		}
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	n.hand(out)
}

// reacted processes an incoming reaction, inferring the removed emoji from cached state when WhatsApp sends an empty string.
func (n *number) reacted(m incoming, place gateway.Chat, from gateway.Person) {
	if m.Reaction.Message == "" {
		return
	}
	emoji := strings.TrimSpace(m.Reaction.Emoji)
	n.mu.Lock()
	if known := n.said[m.Reaction.Message]; known != nil {
		emoji, known.mark = strs.Filled(emoji, known.mark), emoji
	}
	n.mu.Unlock()
	n.hand(gateway.Message{ID: m.ID, Chat: place, From: from, Reaction: &gateway.Reaction{Message: m.Reaction.Message, Emoji: emoji,
		Removed: strings.TrimSpace(m.Reaction.Emoji) == ""}})
}

// quote resolves quoted message metadata and attachments from the message cache.
func (n *number) quote(id, by string, person gateway.Person) (*gateway.Quote, []gateway.File) {
	n.mu.Lock()
	known := n.said[id]
	display := n.display
	n.mu.Unlock()
	quote := &gateway.Quote{ID: id, From: person}
	quote.Own = known != nil && known.own || by != "" && display != "" && digits(by) == display
	if quote.Own {
		quote.From = n.Identity()
	}
	if known == nil {
		return quote, nil
	}
	quote.Text = known.text
	return quote, slices.Clone(known.files)
}

// delivered processes delivery status webhooks, queueing failed messages on 24-hour window expiration and notifying on template errors.
func (n *number) delivered(s status) {
	if s.Status != "failed" {
		n.link.Log().Debug().Str("message", s.ID).Str("status", s.Status).Msg("WhatsApp delivery status update")
		return
	}
	n.mu.Lock()
	known := n.said[s.ID]
	n.mu.Unlock()
	var problems []string
	for _, p := range s.Errors {
		problems = append(problems, p.said())
		if known == nil {
			continue
		}
		switch {
		case known.template && p.Code/100 == 1320:
			n.untaken(known.to, strs.Filled(p.Data.Details, p.Message, p.Title))
			return
		case p.Code == lapsed && !known.template:
			// Deduplicate webhook retries so a message is queued at most once.
			n.mu.Lock()
			message := known.message
			known.message = nil
			n.mu.Unlock()
			if message == nil {
				return
			}
			if err := n.hold(known.to, pending{Message: message, Text: known.text, Files: known.files, Order: known.order,
				At: time.Now()}); err != nil {
				n.link.Log().Warn().Str("chat", known.to).Err(err).
					Msg("Failed to queue undelivered WhatsApp message")
				// Notify the user because the host already treated this message as sent.
				n.link.Tell("WhatsApp failed to deliver a message. " + strs.Full(err.Error()))
			}
			return
		}
	}
	n.link.Log().Warn().Str("message", s.ID).Str("chat", s.Recipient).Str("problem", strings.Join(problems, "; ")).
		Msg("WhatsApp failed to deliver outgoing message")
}
