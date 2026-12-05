package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest file DingTalk takes
const uploadLimit = 20 << 20

// How long after its last change the card of a reply is closed when nothing says the reply is whole, and how many cards are remembered
const (
	closeAfter = 5 * time.Minute
	mostCards  = 500
)

// What the id of a message starts with, by how it was sent: into a group, to one person, or as a card
const (
	toGroup  = "g|"
	toPerson = "o|"
	asCard   = "c|"
)

// The mark DingTalk draws a robot's reaction as
const (
	emotionID         = "2659900"
	emotionBackground = "im_bg_1"
)

// The card of a reply
type card struct {
	timer   *time.Timer
	content string
	// The card was closed, after which it is changed as a whole rather than written on
	closed bool
}

// Wraps a refusal no later try mends, a chat the robot is not in or a person out of its reach, so the host gives the message up
func settled(err error) error {
	if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status/100 == 4 && failed.Status != http.StatusTooManyRequests &&
		failed.Status != http.StatusUnauthorized {
		return gateway.Refuse(fmt.Errorf("DingTalk refused it: %s", said(failed)))
	}
	return err
}

// Where a chat is written to: the group it is, or the staff id of the user it is with
func (r *robot) target(chat gateway.Chat) (group bool, staff string, err error) {
	r.mu.Lock()
	known, ok := r.chats[chat.ID]
	r.mu.Unlock()
	switch {
	case ok && known.Kind != gateway.Direct:
		return true, "", nil
	case ok && known.Staff != "":
		return false, known.Staff, nil
	case ok:
		return false, "", gateway.Refuse(errors.New("DingTalk did not say who that chat is with, so nothing can be sent there before they " +
			"write again."))
	case strings.HasPrefix(chat.ID, "cid"):
		return true, "", nil
	}
	// A chat the robot never heard from, named by a staff id, is the chat with that person
	return false, chat.ID, nil
}

// Posts one message of the kind into the chat and gives the id it can be taken back by
func (r *robot) say(ctx context.Context, chat gateway.Chat, kind string, param map[string]any) (string, error) {
	group, staff, err := r.target(chat)
	if err != nil {
		return "", err
	}
	encoded, _ := json.Marshal(param)
	var sent struct {
		Key     string   `json:"processQueryKey"`
		Invalid []string `json:"invalidStaffIdList"`
	}
	if group {
		err = r.call(ctx, http.MethodPost, "/v1.0/robot/groupMessages/send", map[string]any{"robotCode": r.code, "openConversationId": chat.ID,
			"msgKey": kind, "msgParam": string(encoded)}, &sent)
		return toGroup + sent.Key, settled(err)
	}
	err = r.call(ctx, http.MethodPost, "/v1.0/robot/oToMessages/batchSend", map[string]any{"robotCode": r.code, "userIds": []string{staff},
		"msgKey": kind, "msgParam": string(encoded)}, &sent)
	if err == nil && len(sent.Invalid) > 0 {
		return "", gateway.Refuse(fmt.Errorf("DingTalk knows nobody with the staff id %s.", staff))
	}
	return toPerson + sent.Key, settled(err)
}

// title returns the message's notification title: its full first line, without Markdown markup. DingTalk does not document a limit for
// a markdown message's title.
func title(text string) string {
	for _, line := range strings.Split(markup.Render(text, markup.Plain), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return "Message"
}

// The text of a message with its choices under it as links: tapping one writes its label into the chat as the user, which is how
// DingTalk lets a robot's message be answered with a tap. What each label sends back is remembered until one is tapped
func (r *robot) withChoices(chat gateway.Chat, text string, rows [][]gateway.Button) (string, map[string]string) {
	data := map[string]string{}
	var lines []string
	for _, row := range rows {
		var links []string
		for _, button := range row {
			if button.URL != "" {
				links = append(links, "["+button.Label+"]("+button.URL+")")
				continue
			}
			data[button.Label] = button.Data
			links = append(links, "["+button.Label+"](dtmd://dingtalkclient/sendMessage?content="+url.PathEscape(button.Label)+")")
		}
		lines = append(lines, strings.Join(links, " | "))
	}
	return strings.TrimSpace(text + "\n\n" + strings.Join(lines, "\n\n")), data
}

// Send posts the message: its text with its choices as links, then each file by its kind. When the links take the text past messageLimit,
// the text is sent first on its own and the choices follow in another message, so nothing is cut.
func (r *robot) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	if out.Text != "" || len(out.Buttons) > 0 {
		text, data := r.withChoices(chat, out.Text, out.Buttons)
		if utf8.RuneCountInString(text) > messageLimit && out.Text != "" {
			id, err := r.say(ctx, chat, "sampleMarkdown", map[string]any{"title": title(out.Text), "text": out.Text})
			if err != nil {
				return sent, err
			}
			sent.IDs = append(sent.IDs, id)
			text, data = r.withChoices(chat, "", out.Buttons)
		}
		id, err := r.say(ctx, chat, "sampleMarkdown", map[string]any{"title": title(text), "text": text})
		if err != nil {
			return sent, err
		}
		if len(data) > 0 {
			r.mu.Lock()
			r.waiting[chat.ID] = choices{message: id, data: data, at: time.Now()}
			r.mu.Unlock()
		}
		sent.IDs = append(sent.IDs, id)
	}
	for _, file := range out.Files {
		id, err := r.file(ctx, chat, file)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	return sent, nil
}

// Uploads a file and posts the message that shows it: a picture as a picture, a voice message as one, and anything else as a document
func (r *robot) file(ctx context.Context, chat gateway.Chat, file gateway.File) (string, error) {
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	picture := file.Kind == gateway.Image || file.Kind == gateway.Sticker || file.Kind == gateway.Animation
	// A picture with an address of its own is shown by that address
	if file.Path == "" && picture {
		return r.say(ctx, chat, "sampleImageMsg", map[string]any{"photoURL": file.URL})
	}
	body, size, err := r.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	defer body.Close()
	if size > uploadLimit {
		return "", gateway.Refuse(fmt.Errorf("The file is %s, more than the %s DingTalk takes.", strs.Size(float64(size)), strs.Size(uploadLimit)))
	}
	ending := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	kind := "file"
	switch {
	case picture:
		kind = "image"
	case file.Kind == gateway.Voice && (ending == "ogg" || ending == "amr"):
		kind = "voice"
	}
	token, err := r.token.Get(ctx)
	if err != nil {
		return "", err
	}
	var uploaded struct {
		Code    int    `json:"errcode"`
		Message string `json:"errmsg"`
		Media   string `json:"media_id"`
	}
	uploading, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	err = wire.Form(uploading, r.client, r.oapi+"/media/upload?access_token="+url.QueryEscape(token)+"&type="+kind, nil, nil,
		[]wire.Part{{Field: "media", Name: name, Body: body}}, &uploaded)
	if err != nil {
		return "", settled(err)
	}
	if uploaded.Code != 0 || uploaded.Media == "" {
		return "", gateway.Refuse(fmt.Errorf("DingTalk would not take the file: %s.", strs.Filled(uploaded.Message, strconv.Itoa(uploaded.Code))))
	}
	switch kind {
	case "image":
		return r.say(ctx, chat, "sampleImageMsg", map[string]any{"photoURL": uploaded.Media})
	case "voice":
		return r.say(ctx, chat, "sampleAudio", map[string]any{"mediaId": uploaded.Media,
			"duration": strconv.Itoa(max(int(file.Seconds*1000), 1000))})
	}
	return r.say(ctx, chat, "sampleFile", map[string]any{"mediaId": uploaded.Media, "fileName": name,
		"fileType": strs.Filled(ending, "file")})
}

// Takes back a message the robot posted
func (r *robot) Delete(ctx context.Context, chat gateway.Chat, target string) error {
	if key, ok := strings.CutPrefix(target, toGroup); ok {
		return settled(r.call(ctx, http.MethodPost, "/v1.0/robot/groupMessages/recall", map[string]any{"robotCode": r.code,
			"openConversationId": chat.ID, "processQueryKeys": []string{key}}, nil))
	}
	if key, ok := strings.CutPrefix(target, toPerson); ok {
		return settled(r.call(ctx, http.MethodPost, "/v1.0/robot/otoMessages/batchRecall", map[string]any{"robotCode": r.code,
			"processQueryKeys": []string{key}}, nil))
	}
	return gateway.Refuse(errors.New("DingTalk can't delete a posted card."))
}

// Sets or takes off the robot's mark on a message
func (r *robot) emotion(ctx context.Context, chat gateway.Chat, target, emoji, action string) error {
	return settled(r.call(ctx, http.MethodPost, "/v1.0/robot/emotion/"+action, map[string]any{"robotCode": r.code, "openMsgId": target,
		"openConversationId": chat.ID, "emotionType": 2, "emotionName": emoji, "textEmotion": map[string]string{"emotionId": emotionID,
			"emotionName": emoji, "text": emoji, "backgroundId": emotionBackground}}, nil))
}

// Marks a message with the emoji
func (r *robot) React(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return r.emotion(ctx, chat, target, emoji, "reply")
}

// Takes the robot's mark off a message
func (r *robot) Unreact(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return r.emotion(ctx, chat, target, emoji, "recall")
}

// Writes the text of a reply into its card, and has the card closed a while after the last change
func (r *robot) write(ctx context.Context, id, content string) error {
	r.mu.Lock()
	shown := r.cards[id]
	closed := shown != nil && shown.closed
	r.mu.Unlock()
	var err error
	if closed {
		err = r.call(ctx, http.MethodPut, "/v1.0/card/instances", map[string]any{"outTrackId": id,
			"cardData":          map[string]any{"cardParamMap": map[string]string{"content": content}},
			"cardUpdateOptions": map[string]bool{"updateCardDataByKey": true}}, nil)
	} else {
		err = r.stream(ctx, id, content, false)
	}
	if err != nil {
		return settled(err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if shown == nil {
		if len(r.cards) >= mostCards {
			for old, card := range r.cards {
				if card.closed {
					delete(r.cards, old)
				}
			}
		}
		shown = &card{}
		r.cards[id] = shown
	}
	shown.content = content
	if !closed {
		if shown.timer != nil {
			shown.timer.Stop()
		}
		shown.timer = time.AfterFunc(closeAfter, func() { r.close(id) })
	}
	return nil
}

// Writes on a card that is open, the last time to close it
func (r *robot) stream(ctx context.Context, id, content string, last bool) error {
	return r.call(ctx, http.MethodPut, "/v1.0/card/streaming", map[string]any{"outTrackId": id, "guid": strs.Random(24), "key": "content",
		"content": content, "isFull": true, "isFinalize": last, "isError": false}, nil)
}

// Closes the card of a reply nothing was written on for a while, so DingTalk no longer shows it as being written
func (r *robot) close(id string) {
	r.mu.Lock()
	shown := r.cards[id]
	if shown == nil || shown.closed {
		r.mu.Unlock()
		return
	}
	shown.closed = true
	content := shown.content
	r.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.link.Context(), callLimit)
	defer cancel()
	if err := r.stream(ctx, id, content, true); err != nil {
		r.link.Log().Warn().Err(err).Msg("A reply's card could not be closed")
	}
}

// Posts the message. The text of a reply that is still being written goes into a card, which is written on as the reply grows; where
// DingTalk gives no card, as for a person whose staff id it never told, the text is posted as any other
func (c cardRobot) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if !out.Growing || out.Text == "" || len(out.Buttons) > 0 {
		return c.robot.Send(ctx, chat, out)
	}
	id, err := c.open(ctx, chat, out.Text)
	if err != nil {
		c.link.Log().Warn().Err(err).Msg("A reply could not be shown in a card and is posted as one message")
		return c.robot.Send(ctx, chat, out)
	}
	sent := gateway.Sent{IDs: []string{asCard + id}}
	if len(out.Files) > 0 {
		rest, err := c.robot.Send(ctx, chat, gateway.Outgoing{Files: out.Files, Silent: out.Silent})
		sent.IDs = append(sent.IDs, rest.IDs...)
		return sent, err
	}
	return sent, nil
}

// Makes a card from the profile's template, puts it into the chat and writes the text on it
func (c cardRobot) open(ctx context.Context, chat gateway.Chat, text string) (string, error) {
	group, staff, err := c.target(chat)
	if err != nil {
		return "", err
	}
	id := "icebath_" + strs.Random(16)
	err = c.call(ctx, http.MethodPost, "/v1.0/card/instances", map[string]any{"cardTemplateId": c.template, "outTrackId": id,
		"callbackType": "STREAM", "cardData": map[string]any{"cardParamMap": map[string]string{"content": ""}},
		"imGroupOpenSpaceModel": map[string]bool{"supportForward": true}, "imRobotOpenSpaceModel": map[string]bool{"supportForward": true}}, nil)
	if err != nil {
		return "", err
	}
	deliver := map[string]any{"outTrackId": id, "userIdType": 1, "openSpaceId": "dtv1.card//IM_ROBOT." + staff,
		"imRobotOpenDeliverModel": map[string]string{"spaceType": "IM_ROBOT"}}
	if group {
		deliver = map[string]any{"outTrackId": id, "userIdType": 1, "openSpaceId": "dtv1.card//IM_GROUP." + chat.ID,
			"imGroupOpenDeliverModel": map[string]string{"robotCode": c.code}}
	}
	if err := c.call(ctx, http.MethodPost, "/v1.0/card/instances/deliver", deliver, nil); err != nil {
		return "", err
	}
	return id, c.write(ctx, id, text)
}

// Closes the card of a reply that took its last form, so DingTalk no longer shows it as being written
func (c cardRobot) Settle(_ context.Context, _ gateway.Chat, target string) error {
	if id, ok := strings.CutPrefix(target, asCard); ok {
		c.close(id)
	}
	return nil
}

// Changes the text of a reply's card
func (c cardRobot) Edit(ctx context.Context, _ gateway.Chat, target string, out gateway.Outgoing) error {
	id, ok := strings.CutPrefix(target, asCard)
	if !ok || len(out.Buttons) > 0 {
		return gateway.Refuse(errors.New("DingTalk only allows edits to a posted reply's card."))
	}
	return c.write(ctx, id, out.Text)
}
