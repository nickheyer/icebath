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

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// uploadLimit is the maximum DingTalk attachment upload size.
const uploadLimit = 20 << 20

// Streaming card inactivity auto-close timeout and maximum cached cards.
const (
	closeAfter = 5 * time.Minute
	mostCards  = 500
)

// Message ID prefixes distinguishing group, direct, and streaming card messages.
const (
	toGroup  = "g|"
	toPerson = "o|"
	asCard   = "c|"
)

// DingTalk built-in reaction emotion identifiers.
const (
	emotionID         = "2659900"
	emotionBackground = "im_bg_1"
)

// card tracks an active or finalized DingTalk streaming AI card.
type card struct {
	timer   *time.Timer
	content string
	// closed indicates the card is finalized and future edits must use the instance update endpoint.
	closed bool
}

// settled marks 4xx client errors (except 429 and 401) as permanent gateway refusals.
func settled(err error) error {
	if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status/100 == 4 && failed.Status != http.StatusTooManyRequests &&
		failed.Status != http.StatusUnauthorized {
		return gateway.Refuse(fmt.Errorf("DingTalk error: %s", said(failed)))
	}
	return err
}

// target resolves chat into either a group conversation flag or a direct-message staff ID.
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
		return false, "", gateway.Refuse(errors.New("DingTalk has not identified this user yet; wait for them to send a message first."))
	case strings.HasPrefix(chat.ID, "cid"):
		return true, "", nil
	}
	// Treat unknown non-group chat IDs as direct staff IDs.
	return false, chat.ID, nil
}

// say sends a DingTalk message of msgKey kind and returns its prefixed ID.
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
		// A staff ID DingTalk does not know is lost for good, so scheduled deliveries stop trying it until it is reached again.
		return "", gateway.RefuseGone(fmt.Errorf("Unknown DingTalk staff ID %s.", staff))
	}
	return toPerson + sent.Key, settled(err)
}

// title returns the message's notification title (the first non-empty plain-text line). DingTalk documents no length limit.
func title(text string) string {
	for _, line := range strings.Split(markup.Render(text, markup.Plain), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return "Message"
}

// withChoices appends dtmd:// button links to text and returns the label-to-callback-data map.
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

// Send posts text (with optional button links) and attachments, splitting buttons into a follow-up message if needed.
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

// file uploads an attachment (or uses an external image URL) and sends the corresponding DingTalk message.
func (r *robot) file(ctx context.Context, chat gateway.Chat, file gateway.File) (string, error) {
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	picture := file.Kind == gateway.Image || file.Kind == gateway.Sticker || file.Kind == gateway.Animation
	// External image URLs can be embedded directly without uploading.
	if file.Path == "" && picture {
		return r.say(ctx, chat, "sampleImageMsg", map[string]any{"photoURL": file.URL})
	}
	body, size, err := r.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	defer body.Close()
	if size > uploadLimit {
		return "", gateway.Refuse(fmt.Errorf("File size %s exceeds DingTalk's %s limit.", strs.Size(float64(size)), strs.Size(uploadLimit)))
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
		return "", gateway.Refuse(fmt.Errorf("DingTalk rejected file upload: %s.", strs.Filled(uploaded.Message, strconv.Itoa(uploaded.Code))))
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

// Delete recalls a previously sent group or direct DingTalk message.
func (r *robot) Delete(ctx context.Context, chat gateway.Chat, target string) error {
	if key, ok := strings.CutPrefix(target, toGroup); ok {
		return settled(r.call(ctx, http.MethodPost, "/v1.0/robot/groupMessages/recall", map[string]any{"robotCode": r.code,
			"openConversationId": chat.ID, "processQueryKeys": []string{key}}, nil))
	}
	if key, ok := strings.CutPrefix(target, toPerson); ok {
		return settled(r.call(ctx, http.MethodPost, "/v1.0/robot/otoMessages/batchRecall", map[string]any{"robotCode": r.code,
			"processQueryKeys": []string{key}}, nil))
	}
	return gateway.Refuse(errors.New("DingTalk cannot recall a posted card."))
}

// emotion adds or recalls a reaction emoji on a DingTalk message.
func (r *robot) emotion(ctx context.Context, chat gateway.Chat, target, emoji, action string) error {
	return settled(r.call(ctx, http.MethodPost, "/v1.0/robot/emotion/"+action, map[string]any{"robotCode": r.code, "openMsgId": target,
		"openConversationId": chat.ID, "emotionType": 2, "emotionName": emoji, "textEmotion": map[string]string{"emotionId": emotionID,
			"emotionName": emoji, "text": emoji, "backgroundId": emotionBackground}}, nil))
}

// React adds an emoji reaction to target.
func (r *robot) React(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return r.emotion(ctx, chat, target, emoji, "reply")
}

// Unreact removes an emoji reaction from target.
func (r *robot) Unreact(ctx context.Context, chat gateway.Chat, target, emoji string) error {
	return r.emotion(ctx, chat, target, emoji, "recall")
}

// write updates a streaming or finalized AI card and resets its auto-close timer.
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

// stream sends a streaming update (and optional finalize flag) to an open AI card.
func (r *robot) stream(ctx context.Context, id, content string, last bool) error {
	return r.call(ctx, http.MethodPut, "/v1.0/card/streaming", map[string]any{"outTrackId": id, "guid": strs.Random(24), "key": "content",
		"content": content, "isFull": true, "isFinalize": last, "isError": false}, nil)
}

// close finalizes an AI card after inactivity so DingTalk stops showing a typing indicator.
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
		r.link.Log().Warn().Err(err).Msg("Failed to finalize DingTalk streaming card")
	}
}

// Send streams growing text replies in an AI card when possible, falling back to standard messages on error.
func (c cardRobot) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	if !out.Growing || out.Text == "" || len(out.Buttons) > 0 {
		return c.robot.Send(ctx, chat, out)
	}
	id, err := c.open(ctx, chat, out.Text)
	if err != nil {
		c.link.Log().Warn().Err(err).Msg("Failed to open DingTalk streaming card; falling back to standard message")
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

// open creates and delivers a new AI card instance and writes its initial text.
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

// Settle finalizes a streaming AI card once the reply is complete.
func (c cardRobot) Settle(_ context.Context, _ gateway.Chat, target string) error {
	if id, ok := strings.CutPrefix(target, asCard); ok {
		c.close(id)
	}
	return nil
}

// Edit updates the content of a streaming AI card.
func (c cardRobot) Edit(ctx context.Context, _ gateway.Chat, target string, out gateway.Outgoing) error {
	id, ok := strings.CutPrefix(target, asCard)
	if !ok || len(out.Buttons) > 0 {
		return gateway.Refuse(errors.New("DingTalk only supports editing streaming cards."))
	}
	return c.write(ctx, id, out.Text)
}

// Confidential reports that a direct chat here reaches only the person in it (a single chat with one person), so /login may post a sign-in link and code
// there.
func (r *robot) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
