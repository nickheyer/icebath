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
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	mattermostconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/mattermost/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Limits and retention lifetimes for Mattermost interactive actions and slash commands.
const (
	postedLimit = 1 << 20
	pressWait   = 5 * time.Second
	pressKept   = 10 * time.Minute
	answerKept  = 30 * time.Minute
)

// Validation pattern for Mattermost slash command triggers.
var triggerShape = lazyRegexp(`^[a-z0-9][a-z0-9_.-]{0,127}$`)

// Returns the map from gateway button styles to Mattermost integration button style names.
var buttonStyles = sync.OnceValue(func() map[string]string {
	return map[string]string{gateway.ButtonGo: "success", gateway.ButtonMain: "primary", gateway.ButtonStop: "danger"}
})

// Pending interactive button/menu press awaiting an acknowledgment.
type waiting struct {
	answer        chan string
	user, channel string
	late          bool
}

// Mattermost slash command API object.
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

// Incoming Mattermost interactive action callback payload.
type pressed struct {
	User    string         `json:"user_id"`
	Channel string         `json:"channel_id"`
	Post    string         `json:"post_id"`
	Context map[string]any `json:"context"`
}

// actionsOf returns the webhook callback URL for Mattermost slash commands and button actions, or "" without PublicURL.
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

// pathOf returns the configured action webhook URL path.
func pathOf(cfg *config.Config) string {
	return strings.TrimSpace(cfg.GetString(mattermostconfig.ActionsPath))
}

func (b *bot) actions() string {
	return actionsOf(b.link.Config)
}

// seal computes an HMAC-SHA256 tag over action data so callbacks cannot spoof payload values.
func (b *bot) seal(data string) string {
	mac := hmac.New(sha256.New, []byte("icebath choices "+b.token))
	mac.Write([]byte(data))
	return hex.EncodeToString(mac.Sum(nil))
}

func (b *bot) sealed(data, seal string) bool {
	return hmac.Equal([]byte(b.seal(data)), []byte(seal))
}

// choices builds Mattermost attachment actions for button rows and select menus, omitting callbacks if PublicURL is unset.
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
			Msg("Omitted interactive buttons because Public address is not configured")
		return nil
	}
	var attachments []map[string]any
	styles := buttonStyles()
	for r, row := range rows {
		var actions []map[string]any
		for i, button := range row {
			if button.URL != "" || button.Data == "" {
				continue
			}
			actions = append(actions, map[string]any{"id": fmt.Sprintf("r%db%d", r, i), "name": button.Label, "type": "button",
				"style": strs.Filled(styles[button.Style], "default"), "integration": map[string]any{"url": address,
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
		menu := map[string]any{"id": "list", "name": "Pick an option", "type": "select", "options": options, "integration": map[string]any{
			"url": address, "context": map[string]any{"choices": values, "seal": b.seal(strings.Join(values, "\n"))}}}
		attachments = append(attachments, map[string]any{"actions": []map[string]any{menu}})
	}
	return attachments
}

// chosen verifies the HMAC seal and returns the selected button data or menu option.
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

// Posted dispatches incoming Mattermost webhook callbacks for slash commands and interactive actions.
func (b *bot) Posted(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed. Send a POST request.", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, postedLimit)
	if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind == "application/x-www-form-urlencoded" {
		b.slashed(w, r)
		return
	}
	b.press(w, r)
}

// answered encodes body as a JSON HTTP response.
func answered(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

// press verifies and dispatches an interactive button or select menu callback, returning any timely ephemeral response.
func (b *bot) press(w http.ResponseWriter, r *http.Request) {
	var press pressed
	if err := json.NewDecoder(r.Body).Decode(&press); err != nil || press.User == "" || press.Channel == "" {
		http.Error(w, "Invalid Mattermost action payload.", http.StatusBadRequest)
		return
	}
	data, ok := b.chosen(press.Context)
	if !ok {
		http.Error(w, "Invalid or tampered action signature.", http.StatusForbidden)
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
	// Mark late so delayed acknowledgments post ephemerally instead of writing to the closed HTTP response.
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

// Resolve the target channel/thread and forward a button press to the gateway link.
func (b *bot) handed(press pressed, data, token string) {
	asking, cancel := context.WithTimeout(b.link.Context(), callLimit)
	defer cancel()
	place := b.place(asking, press.Channel)
	place.Thread = b.threadOf(asking, press.Post)
	b.link.Receive(gateway.Message{Chat: place, From: b.person(press.User), Mentioned: true,
		Press: &gateway.Press{Data: data, Message: press.Post, Token: token}})
}

// Acknowledge delivers the button press feedback inline or via an ephemeral post if the HTTP timeout elapsed.
func (b *bot) Acknowledge(ctx context.Context, press gateway.Press, text string) error {
	// Render Markdown to Mattermost syntax before returning or posting ephemerally.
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

// slashed verifies a Mattermost slash command webhook, acknowledges receipt, and forwards it as a private command message.
func (b *bot) slashed(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Failed to parse slash command form.", http.StatusBadRequest)
		return
	}
	form := r.PostForm
	b.mu.Lock()
	ours := form.Get("token") != "" && b.tokens[form.Get("token")]
	b.mu.Unlock()
	if !ours {
		http.Error(w, "Invalid slash command token.", http.StatusForbidden)
		return
	}
	typed, channel, writer := strings.TrimSpace(form.Get("command")), form.Get("channel_id"), form.Get("user_id")
	if !strings.HasPrefix(typed, "/") || channel == "" || writer == "" {
		http.Error(w, "Missing command, channel_id, or user_id in slash command payload.", http.StatusBadRequest)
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
	// Preserve thread context when a slash command is invoked inside a thread.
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

// answerTo returns the stored response_url for a slash command invocation ID.
func (b *bot) answerTo(id string) string {
	if id == "" {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.answers[id]
}

// made returns the bot's team IDs and custom slash commands created by this bot per team.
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

// learn caches existing slash command tokens on startup before Menu runs.
func (b *bot) learn(ctx context.Context) {
	if b.actions() == "" {
		return
	}
	_, made, err := b.made(ctx)
	if err != nil {
		b.link.Log().Debug().Err(err).Msg("Failed to list existing Mattermost slash commands")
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

// Menu syncs gateway slash commands onto each team the bot belongs to when PublicURL is configured.
func (b *bot) Menu(ctx context.Context, commands []gateway.Command) error {
	address := b.actions()
	wanted := map[string]gateway.Command{}
	shape := triggerShape()
	for _, offered := range commands {
		for _, name := range append([]string{offered.Name}, offered.Aliases...) {
			trigger := strings.ToLower(strings.TrimSpace(name))
			if _, taken := wanted[trigger]; address != "" && !taken && shape.MatchString(trigger) {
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
				failed = append(failed, fmt.Errorf("failed to delete slash command /%s: %w", old.Trigger, err))
			}
		}
		for trigger, want := range wanted {
			// Enforce Mattermost's documented 64-character display_name and 128-character description limits.
			shaped := command{Team: team, Trigger: trigger, Method: "P", URL: address, Name: strs.Fit(want.Name, 64, "..."),
				About: strs.Fit(want.Help, 128, "..."), Listed: true, Usage: want.Usage, Help: want.Help}
			old, ok := have[trigger]
			switch {
			case !ok:
				var created command
				if err := b.call(ctx, http.MethodPost, "/commands", shaped, &created); err != nil {
					failed = append(failed, fmt.Errorf("failed to create slash command /%s: %w", trigger, err))
					continue
				}
				old = created
			case old.URL != shaped.URL || old.Name != shaped.Name || old.About != shaped.About || old.Usage != shaped.Usage ||
				old.Help != shaped.Help || old.Method != shaped.Method || !old.Listed:
				shaped.ID, shaped.Token, shaped.Creator = old.ID, old.Token, old.Creator
				var changed command
				if err := b.call(ctx, http.MethodPut, "/commands/"+url.PathEscape(old.ID), shaped, &changed); err != nil {
					failed = append(failed, fmt.Errorf("failed to update slash command /%s: %w", trigger, err))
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
