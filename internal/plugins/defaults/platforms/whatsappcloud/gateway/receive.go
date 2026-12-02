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

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What Meta posts: what people wrote to the number and what became of the messages it sent, among other things it tells of
type post struct {
	Object string `json:"object"`
	Entry  []struct {
		// Id of the business account the post is of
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

// What Meta says went wrong
type problem struct {
	Code    int    `json:"code"`
	Title   string `json:"title"`
	Message string `json:"message"`
	Data    struct {
		Details string `json:"details"`
	} `json:"error_data"`
}

// What Meta says of a problem, as a line for the log
func (p problem) said() string {
	return fmt.Sprintf("%d %s", p.Code, strs.Filled(p.Data.Details, p.Message, p.Title))
}

// What became of a message the number sent: sent, delivered, read or failed
type status struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	Recipient string    `json:"recipient_id"`
	Errors    []problem `json:"errors"`
}

// A file as the Cloud API describes it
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
	// The group it was written in, for a message of a group, which WhatsApp names in the one field or the other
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

// A button or a row of a list a person picked
type chosen struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// A contact card a person shared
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

// The card as a line the agent reads, with the name, the company and the numbers and addresses the card holds
func (c card) shared() string {
	name := strs.Filled(c.Name.Formatted, strings.TrimSpace(c.Name.First+" "+c.Name.Last))
	shared := "[The person shared the contact " + strs.Filled(name, "without a name")
	if company := strings.TrimSpace(c.Org.Company); company != "" {
		shared += " of " + company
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

// A place a person shared, as a line the agent reads with a link to the map
func located(name, address string, latitude, longitude float64) string {
	at := fmt.Sprintf("%g, %g", latitude, longitude)
	place := strings.Trim(strings.Join([]string{strings.TrimSpace(name), strings.TrimSpace(address)}, ", "), ", ")
	return fmt.Sprintf("[The person shared %s at %s: https://maps.google.com/?q=%s]", strs.Filled(place, "a place"), at,
		url.QueryEscape(at))
}

// A message kept a while by its id, the number's or a person's: what it said and the files it carried, for a reply that answers it. Of
// one the number posted, also whom it went to, what was posted and where it stood among what the number posted, so one WhatsApp says
// later it did not deliver can wait for the person to write again
type kept struct {
	text  string
	files []gateway.File
	own   bool
	// The emoji the person set on it last, empty for none, as WhatsApp names none it took off
	mark string
	// A template that told the person a message waits for them
	template bool
	to       string
	message  map[string]any
	order    int64
}

// Keeps the message by its id, the oldest let go once so many are kept; the lock held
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

// Takes one request to the address: Meta proving itself as the address is set up, or a post of what people wrote, which must carry the
// signature of the app's secret. Without a secret nothing can tell Meta's posts from anyone else's, so none is taken
func (n *number) Posted(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		query := r.URL.Query()
		if n.verify == "" {
			http.Error(w, "No verify token is set for this number, so the address can't be set up.", http.StatusServiceUnavailable)
			return
		}
		if query.Get("hub.mode") != "subscribe" || query.Get("hub.challenge") == "" {
			http.Error(w, "That is no check of Meta's.", http.StatusBadRequest)
			return
		}
		if subtle.ConstantTimeCompare([]byte(query.Get("hub.verify_token")), []byte(n.verify)) != 1 {
			http.Error(w, "The verify token is wrong.", http.StatusForbidden)
			return
		}
		io.WriteString(w, query.Get("hub.challenge"))
		return
	}
	if n.secret == "" {
		http.Error(w, "No app secret is set for this number, so no post can be checked and none is taken.", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost+1))
	if err != nil {
		http.Error(w, "The post could not be read.", http.StatusBadRequest)
		return
	}
	if len(body) > maxPost {
		http.Error(w, "The post is larger than any of Meta's.", http.StatusRequestEntityTooLarge)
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
			Msg("A post to the address of WhatsApp Business was refused, as its signature is wrong")
		http.Error(w, "The signature is wrong.", http.StatusForbidden)
		return
	}
	var p post
	if json.Unmarshal(body, &p) != nil {
		http.Error(w, "That is no post of WhatsApp's.", http.StatusBadRequest)
		return
	}
	// Meta sends a post again until it is taken, so it is taken before anything is made of it
	w.WriteHeader(http.StatusOK)
	// The app may post of other things it is subscribed to, such as a page
	if p.Object != "whatsapp_business_account" {
		n.link.Log().Debug().Str("object", p.Object).Msg("A post of Meta's that is of no WhatsApp Business account was left alone")
		return
	}
	for _, entry := range p.Entry {
		// A post of another business account of the same app is not this profile's
		if n.business != "" && entry.ID != n.business {
			n.link.Log().Warn().Str("account", entry.ID).Str("wanted", n.business).
				Msg("A post of another WhatsApp Business account was left alone")
			continue
		}
		for _, change := range entry.Changes {
			value := change.Value
			if change.Field != "messages" {
				continue
			}
			// A post for another number of the same app, or for none, is not this profile's
			if value.Metadata.ID != n.id {
				n.link.Log().Debug().Str("number", value.Metadata.ID).Msg("A post of another WhatsApp number was left alone")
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
				n.link.Log().Warn().Str("problem", e.said()).Msg("WhatsApp told of a problem with the number")
			}
		}
	}
}

// Whether the message is one not seen before, as Meta sends a post again until it is taken; one seen is counted as come again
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

// Keeps what is known of the person who wrote: the name they wrote under, and the message, none for a mark they set on a message; the
// person of a number not known yet takes the place of another once so many are known. The name they are known by, as the post may not
// tell it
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

// Hands the message to the host, counted as taken
func (n *number) hand(out gateway.Message) {
	n.mu.Lock()
	n.accepted++
	n.mu.Unlock()
	n.link.Receive(out)
}

// Hands one message to the host: a picked button or row as a press, anything else as what the person wrote and sent, with the message it
// answers as far as it is known. Messages that waited for the person to write again go first, as WhatsApp takes them now. A message of
// a group is left out, as the number answers direct chats alone
func (n *number) arrived(m incoming, name string) {
	if m.Group != "" || len(m.Chat) > 0 && string(m.Chat) != "null" {
		n.link.Log().Warn().Str("message", m.ID).Str("group", strs.Filled(m.Group, string(m.Chat))).
			Msg("A message of a WhatsApp group was left out, as WhatsApp Business answers direct chats alone")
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
	// A quick reply of a template carries no data of icebath's, so it is what the person said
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
		// The files of the message answered come with the reply, as what was answered is read with it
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

// Hands the host a mark the person set on a message, or took off it: WhatsApp sends one taken off with no emoji, which is the one the
// person set on the message last as far as it is known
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

// The message a reply answers, with its files, as far as it is known: its text where it was kept, and whether the number wrote it, which
// it did where it posted the message or where WhatsApp names the number's own phone number as the writer. A direct chat holds the
// person's messages besides, so any other is theirs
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

// Takes what became of a message the number sent. One WhatsApp did not deliver as more than a day passed since the person last wrote
// waits for them to write again, a template telling them so; a template WhatsApp did not take is said to the person, as only the
// settings mend that; any other failure is said in the log with what Meta said of it
func (n *number) delivered(s status) {
	if s.Status != "failed" {
		n.link.Log().Debug().Str("message", s.ID).Str("status", s.Status).Msg("WhatsApp told what became of a message")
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
			// Meta may tell of it twice, and the message waits once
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
					Msg("A message WhatsApp did not deliver can't wait for the person to write again")
				// The host took the message for sent, so the person on the profile hears that it was not
				n.link.Tell("WhatsApp did not deliver a message. " + strs.Full(err.Error()))
			}
			return
		}
	}
	n.link.Log().Warn().Str("message", s.ID).Str("chat", s.Recipient).Str("problem", strings.Join(problems, "; ")).
		Msg("WhatsApp did not deliver a message the number sent")
}
