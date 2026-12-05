package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	mattermostconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/mattermost/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a post of the server to icebath may hold. How long the server is kept waiting for what a press did before it hears nothing, the
// person then told in a post only they see. How long a press is remembered for that. And how long the server takes the answers of a
// slash command at the address it gave with it
const (
	postedLimit = 1 << 20
	pressWait   = 5 * time.Second
	pressKept   = 10 * time.Minute
	answerKept  = 30 * time.Minute
)

// How a slash command of the server may be named: lowercase, with no space and no slash
var triggerShape = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,127}$`)

// How a button of each look of the host is drawn on the server
var buttonStyles = map[string]string{gateway.ButtonGo: "success", gateway.ButtonMain: "primary", gateway.ButtonStop: "danger"}

// A press the server waits to hear the answer of, and who pressed where, for an answer that comes once it no longer waits
type waiting struct {
	answer        chan string
	user, channel string
	late          bool
}

// A slash command as the server keeps it
type command struct {
	ID      string `json:"id,omitempty"`
	Token   string `json:"token,omitempty"`
	Team    string `json:"team_id"`
	Trigger string `json:"trigger"`
	Method  string `json:"method"`
	URL     string `json:"url"`
	Creator string `json:"creator_id,omitempty"`
	Name    string `json:"display_name"`
	About   string `json:"description"`
	Listed  bool   `json:"auto_complete"`
	Usage   string `json:"auto_complete_hint"`
	Help    string `json:"auto_complete_desc"`
}

// A press of a button or a pick from the menu under a post of the bot, as the server posts it
type pressed struct {
	User    string         `json:"user_id"`
	Channel string         `json:"channel_id"`
	Post    string         `json:"post_id"`
	Context map[string]any `json:"context"`
}

// actionsOf returns the address where the profile's Mattermost server posts the bot's slash commands and button presses. It is empty when
// the profile does not set a public address. The address uses the bot's own port when the profile sets an actions listener, otherwise
// icebath's API under the profile's name, so the posts reach this profile's bot on any profile that runs the API
func actionsOf(cfg *config.Config) string {
	public := strings.TrimRight(strings.TrimSpace(cfg.GetString(mattermostconfig.PublicURL)), "/")
	switch {
	case public == "":
		return ""
	case strings.TrimSpace(cfg.GetString(mattermostconfig.ActionsListen)) == "":
		return public + "/p/" + url.PathEscape(cfg.Profile()) + "/api/platforms/" + mattermostconfig.Name + "/events"
	}
	return public + pathOf(cfg)
}

// Path of the address the bot's own port takes the posts of the server at
func pathOf(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(mattermostconfig.ActionsPath))
}

func (b *bot) actions() string {
	return actionsOf(b.link.Config)
}

// What proves a choice is one the bot put under a post: a hash of it keyed by the bot's token, which only the bot and the server know,
// as the server keeps the choices of a post from the people who see it
func (b *bot) seal(data string) string {
	mac := hmac.New(sha256.New, []byte("icebath choices "+b.token))
	mac.Write([]byte(data))
	return hex.EncodeToString(mac.Sum(nil))
}

func (b *bot) sealed(data, seal string) bool {
	return hmac.Equal([]byte(b.seal(data)), []byte(seal))
}

// The choices of a post as the server lays them out: each row of buttons in an attachment of its own and the list as a menu, each
// carrying what a press sends back, sealed. None where the profile names no address the server posts presses to, as nobody could press
// them, which is said in the log
func (b *bot) choices(rows [][]gateway.Button, list []gateway.Button) []map[string]any {
	pressable := len(list) > 0 || slices.ContainsFunc(rows, func(row []gateway.Button) bool {
		return slices.ContainsFunc(row, func(button gateway.Button) bool { return button.URL == "" && button.Data != "" })
	})
	if !pressable {
		return nil
	}
	address := b.actions()
	if address == "" {
		b.link.Log().Warn().
			Msg("A post's choices were left out because the profile has no public address for button callbacks")
		return nil
	}
	var attachments []map[string]any
	for r, row := range rows {
		var actions []map[string]any
		for i, button := range row {
			if button.URL != "" || button.Data == "" {
				continue
			}
			actions = append(actions, map[string]any{"id": fmt.Sprintf("r%db%d", r, i), "name": button.Label, "type": "button",
				"style": strs.Filled(buttonStyles[button.Style], "default"), "integration": map[string]any{"url": address,
					"context": map[string]any{"data": button.Data, "seal": b.seal(button.Data)}}})
		}
		if len(actions) > 0 {
			attachments = append(attachments, map[string]any{"actions": actions})
		}
	}
	if len(list) > 0 {
		options := make([]map[string]any, 0, len(list))
		values := make([]string, 0, len(list))
		for _, choice := range list {
			options = append(options, map[string]any{"text": choice.Label, "value": choice.Data})
			values = append(values, choice.Data)
		}
		menu := map[string]any{"id": "list", "name": "Pick one", "type": "select", "options": options, "integration": map[string]any{
			"url": address, "context": map[string]any{"choices": values, "seal": b.seal(strings.Join(values, "\n"))}}}
		attachments = append(attachments, map[string]any{"actions": []map[string]any{menu}})
	}
	return attachments
}

// What the choice pressed or picked sends back, false for one the bot did not seal: the data of a button, or the option picked from a
// menu, which must be one of the menu's
func (b *bot) chosen(carried map[string]any) (string, bool) {
	seal, _ := carried["seal"].(string)
	if data, ok := carried["data"].(string); ok {
		return data, data != "" && b.sealed(data, seal)
	}
	picked, _ := carried["selected_option"].(string)
	listed, _ := carried["choices"].([]any)
	values := make([]string, 0, len(listed))
	for _, value := range listed {
		if text, ok := value.(string); ok {
			values = append(values, text)
		}
	}
	return picked, picked != "" && slices.Contains(values, picked) && b.sealed(strings.Join(values, "\n"), seal)
}

// Takes what the server posts to icebath: a slash command of the bot, sent as a form, or the press of a button or a pick from a menu under
// a post of the bot, sent as JSON
func (b *bot) Posted(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Only what the Mattermost server posts is taken here.", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, postedLimit)
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == "application/x-www-form-urlencoded" {
		b.slashed(w, r)
		return
	}
	b.press(w, r)
}

// Writes an answer to the server as JSON
func answered(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

// Hands a press to the host, and answers the server with what the press did once the host says, or with nothing once it waited long
func (b *bot) press(w http.ResponseWriter, r *http.Request) {
	var press pressed
	if err := json.NewDecoder(r.Body).Decode(&press); err != nil || press.User == "" || press.Channel == "" {
		http.Error(w, "The post is not a button press for this bot.", http.StatusBadRequest)
		return
	}
	data, ok := b.chosen(press.Context)
	if !ok {
		http.Error(w, "The button press does not match a choice from this bot.", http.StatusForbidden)
		return
	}
	token := strs.Random(16)
	answer := make(chan string, 1)
	b.mu.Lock()
	b.presses[token] = &waiting{answer: answer, user: press.User, channel: press.Channel}
	b.mu.Unlock()
	time.AfterFunc(pressKept, func() {
		b.mu.Lock()
		delete(b.presses, token)
		b.mu.Unlock()
	})
	go b.handed(press, data, token)
	var text string
	select {
	case text = <-answer:
	case <-time.After(pressWait):
	case <-r.Context().Done():
	}
	// What the host says from here on is told in a post the user alone sees. What it said just now is still in the answer
	b.mu.Lock()
	if waits := b.presses[token]; waits != nil {
		waits.late = true
	}
	b.mu.Unlock()
	if text == "" {
		select {
		case text = <-answer:
		default:
		}
	}
	reply := map[string]any{}
	if text != "" {
		reply["ephemeral_text"] = text
	}
	answered(w, reply)
}

// Hands a press to the host as one of the chat and thread of the post the choice sits under, from the one who pressed
func (b *bot) handed(press pressed, data, token string) {
	asking, cancel := context.WithTimeout(b.link.Context(), callLimit)
	defer cancel()
	place := b.place(asking, press.Channel)
	place.Thread = b.threadOf(asking, press.Post)
	b.link.Receive(gateway.Message{Chat: place, From: b.person(press.User), Mentioned: true,
		Press: &gateway.Press{Data: data, Message: press.Post, Token: token}})
}

// Tells the one who pressed a choice what the press did: in the answer to the press while the server still waits for it, otherwise in a
// post only they see, where the server lets the bot make one
func (b *bot) Acknowledge(ctx context.Context, press gateway.Press, text string) error {
	// The host hands the answer of a press over as Markdown it has not written the way of the app, as it does a post
	text = render(text)
	b.mu.Lock()
	waits := b.presses[press.Token]
	delete(b.presses, press.Token)
	late := waits != nil && waits.late
	if waits != nil && !late {
		waits.answer <- text
	}
	b.mu.Unlock()
	if !late || text == "" {
		return nil
	}
	return b.call(ctx, http.MethodPost, "/posts/ephemeral", map[string]any{"user_id": waits.user,
		"post": map[string]any{"channel_id": waits.channel, "message": text}}, nil)
}

// Takes a slash command of the bot the server posts: answered at once to the one who typed it alone with that it runs, and handed to the
// host as a message of that person that calls the bot, whose answer goes to them alone at the address the server gave with it
func (b *bot) slashed(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "The post could not be read.", http.StatusBadRequest)
		return
	}
	form := r.PostForm
	b.mu.Lock()
	ours := form.Get("token") != "" && b.tokens[form.Get("token")]
	b.mu.Unlock()
	if !ours {
		http.Error(w, "The command does not belong to this bot.", http.StatusForbidden)
		return
	}
	typed, channel, writer := strings.TrimSpace(form.Get("command")), form.Get("channel_id"), form.Get("user_id")
	if !strings.HasPrefix(typed, "/") || channel == "" || writer == "" {
		http.Error(w, "The post has no command, channel or user.", http.StatusBadRequest)
		return
	}
	text := strings.TrimSpace(typed + " " + form.Get("text"))
	id := strs.Filled(form.Get("trigger_id"), strs.Random(16))
	if address := form.Get("response_url"); address != "" {
		b.mu.Lock()
		b.answers[id] = address
		b.mu.Unlock()
		time.AfterFunc(answerKept, func() {
			b.mu.Lock()
			delete(b.answers, id)
			b.mu.Unlock()
		})
	}
	shown := strings.ReplaceAll(strs.Line(text), "`", "'")
	answered(w, map[string]any{"response_type": "ephemeral", "text": "Running `" + shown + "`..."})
	// A command typed in a thread names the post the thread hangs under, and runs there
	root := form.Get("root_id")
	go func() {
		asking, cancel := context.WithTimeout(b.link.Context(), callLimit)
		defer cancel()
		place := b.place(asking, channel)
		place.Thread = root
		b.link.Receive(gateway.Message{ID: id, Chat: place, From: b.person(writer), Text: text, Mentioned: true, Private: true,
			Time: time.Now()})
	}()
}

// The address that shows the answer of a slash command to the one who typed it alone, by the id the command came in under
func (b *bot) answerTo(id string) string {
	if id == "" {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.answers[id]
}

// The teams the bot is in, and the slash commands it made on each
func (b *bot) made(ctx context.Context) ([]string, map[string][]command, error) {
	var teams []struct {
		ID string `json:"id"`
	}
	if err := b.call(ctx, http.MethodGet, "/users/me/teams", nil, &teams); err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(teams))
	made := map[string][]command{}
	for _, team := range teams {
		ids = append(ids, team.ID)
		var listed []command
		if err := b.call(ctx, http.MethodGet, "/commands?custom_only=true&team_id="+url.QueryEscape(team.ID), nil, &listed); err != nil {
			return nil, nil, err
		}
		for _, found := range listed {
			if found.Creator == b.id {
				made[team.ID] = append(made[team.ID], found)
			}
		}
	}
	return ids, made, nil
}

// Learns the tokens of the slash commands the bot made before, so one typed before the host hands its commands over is taken
func (b *bot) learn(ctx context.Context) {
	if b.actions() == "" {
		return
	}
	_, made, err := b.made(ctx)
	if err != nil {
		b.link.Log().Debug().Err(err).Msg("The bot's slash commands could not be read")
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, commands := range made {
		for _, known := range commands {
			b.tokens[known.Token] = true
		}
	}
}

// Gives the bot a slash command on every team it is in for each command the profile's chats run, by name and by alias, posted to icebath
// at the public address. Those it made before that are no longer wanted go. With no public address the bot keeps none, and a command is
// typed with a space before it, which the server then posts as a message. A command the server refuses, such as one of its own, is said
// and the others are still made
func (b *bot) Menu(ctx context.Context, commands []gateway.Command) error {
	address := b.actions()
	wanted := map[string]gateway.Command{}
	for _, offered := range commands {
		for _, name := range append([]string{offered.Name}, offered.Aliases...) {
			trigger := strings.ToLower(strings.TrimSpace(name))
			if _, taken := wanted[trigger]; address != "" && !taken && triggerShape.MatchString(trigger) {
				wanted[trigger] = offered
			}
		}
	}
	teams, made, err := b.made(ctx)
	if err != nil {
		return err
	}
	tokens := map[string]bool{}
	var failed []error
	for _, team := range teams {
		have := map[string]command{}
		for _, old := range made[team] {
			if _, kept := wanted[old.Trigger]; kept && have[old.Trigger].ID == "" {
				have[old.Trigger] = old
				continue
			}
			if err := b.call(ctx, http.MethodDelete, "/commands/"+url.PathEscape(old.ID), nil, nil); err != nil {
				failed = append(failed, fmt.Errorf("/%s could not be taken off the menu: %w", old.Trigger, err))
			}
		}
		for trigger, want := range wanted {
			// A command's display name and description can't be split, so one over Mattermost's documented limit (64 and 128
			// characters) is cut at the limit with "..."
			shaped := command{Team: team, Trigger: trigger, Method: "P", URL: address, Name: strs.Fit(want.Name, 64, "..."),
				About: strs.Fit(want.Help, 128, "..."), Listed: true, Usage: want.Usage, Help: want.Help}
			old, ok := have[trigger]
			switch {
			case !ok:
				var created command
				if err := b.call(ctx, http.MethodPost, "/commands", shaped, &created); err != nil {
					failed = append(failed, fmt.Errorf("/%s could not be put on the menu: %w", trigger, err))
					continue
				}
				old = created
			case old.URL != shaped.URL || old.Name != shaped.Name || old.About != shaped.About || old.Usage != shaped.Usage ||
				old.Help != shaped.Help || old.Method != shaped.Method || !old.Listed:
				shaped.ID, shaped.Token, shaped.Creator = old.ID, old.Token, old.Creator
				var changed command
				if err := b.call(ctx, http.MethodPut, "/commands/"+url.PathEscape(old.ID), shaped, &changed); err != nil {
					failed = append(failed, fmt.Errorf("/%s could not be changed on the menu: %w", trigger, err))
				} else if changed.Token != "" {
					old = changed
				}
			}
			if old.Token != "" {
				tokens[old.Token] = true
			}
		}
	}
	b.mu.Lock()
	b.tokens = tokens
	b.mu.Unlock()
	return errors.Join(failed...)
}
