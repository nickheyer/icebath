package gateway

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest file that is sent, and how long putting one where the service keeps files may take
const (
	uploadLimit = 100 << 20
	uploadFor   = 2 * time.Minute
)

// What tells the service that an answer is being written, and that it no longer is
const (
	typingOn  = 1
	typingOff = 2
)

// Posts items to a person or a group as a whole message of the account's, with what the person's last message carried, without which
// the service takes an answer only for a while. One message goes out at a time, the next to a chat no sooner than the gap the settings
// give after the last. An answer the service refuses for a session that ran out goes again without what the message carried; one that
// failed, or that the service refused as too much, is tried again a few times after a wait that grows, and refusals of too much pause
// all sending for a while
func (a *account) post(ctx context.Context, to string, items []map[string]any) (string, error) {
	a.sending.Lock()
	defer a.sending.Unlock()
	a.mu.Lock()
	carried, linked := a.contexts[to], a.Token != ""
	a.mu.Unlock()
	if !linked {
		return "", gateway.ErrOffline
	}
	if wait := time.Until(a.posted[to].Add(a.gap)); wait > 0 && !wire.Sleep(ctx, wait) {
		return "", ctx.Err()
	}
	id := "icebath-weixin-" + strs.Random(24)
	for try := 0; ; {
		if left := a.pause(); left > 0 {
			return "", fmt.Errorf("WeChat said too much was sent, so nothing is sent to it for %s.", strs.Span(left))
		}
		message := map[string]any{"from_user_id": "", "to_user_id": to, "client_id": id, "message_type": fromBot, "message_state": whole,
			"item_list": items}
		if carried != "" {
			message["context_token"] = carried
		}
		var said status
		err := a.call(ctx, a.base, "ilink/bot/sendmessage", map[string]any{"msg": message}, &said, callLimit)
		if err == nil && said.over() && carried != "" {
			carried = ""
			a.mu.Lock()
			delete(a.contexts, to)
			a.mu.Unlock()
			continue
		}
		if err == nil && said.over() {
			return "", gateway.Refuse(errors.New("WeChat takes no message for that person until they write to the account again."))
		}
		if err == nil {
			if err = said.failed(); err == nil {
				a.mu.Lock()
				a.limited, a.paused = nil, time.Time{}
				a.mu.Unlock()
				a.posted[to] = time.Now()
				return id, nil
			}
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		wait := a.retryGap * time.Duration(try+1)
		if said.many() {
			if a.throttled() {
				return "", fmt.Errorf("WeChat said too much was sent, so nothing is sent to it for %s.", strs.Span(a.pause()))
			}
			wait = 3 * a.retryGap
		}
		if try >= a.retries {
			return "", err
		}
		try++
		a.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("A message to WeChat failed and is tried again")
		if !wire.Sleep(ctx, wait) {
			return "", ctx.Err()
		}
	}
}

// Counts a refusal of too much, and says whether all sending pauses for it: once as many came within the window as the settings
// allow, nothing is sent for the pause they give
func (a *account) throttled() bool {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	var recent []time.Time
	for _, at := range a.limited {
		if now.Sub(at) <= a.limitWindow {
			recent = append(recent, at)
		}
	}
	a.limited = append(recent, now)
	if len(a.limited) < a.limitCount || a.limitPause <= 0 {
		return false
	}
	if until := now.Add(a.limitPause); until.After(a.paused) {
		a.paused = until
	}
	return true
}

// How long all sending still pauses for refusals of too much, nothing or less when it does not
func (a *account) pause() time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return time.Until(a.paused)
}

// Posts the message: its text as the messages it reads best in, then each file encrypted and put where the service keeps files, a
// recording WeChat does not play said to come as a file. Once the answer went out the person is no longer shown it is being written
func (a *account) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	if strings.TrimSpace(out.Text) != "" {
		for _, unit := range units(out.Text, a.apart) {
			id, err := a.post(ctx, chat.ID, []map[string]any{{"type": itemText, "text_item": map[string]string{"text": unit}}})
			if err != nil {
				return sent, err
			}
			sent.IDs = append(sent.IDs, id)
		}
	}
	for _, file := range out.Files {
		name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
		if file.Kind == gateway.Voice && !strings.EqualFold(filepath.Ext(name), ".silk") {
			told, err := a.post(ctx, chat.ID, []map[string]any{{"type": itemText, "text_item": map[string]string{
				"text": "The voice message is sent as a file."}}})
			if err != nil {
				return sent, err
			}
			sent.IDs = append(sent.IDs, told)
		}
		id, err := a.file(ctx, chat, file, name)
		if err != nil {
			return sent, err
		}
		sent.IDs = append(sent.IDs, id)
	}
	if out.Role == gateway.Answer {
		a.quiet(ctx, chat)
	}
	return sent, nil
}

// Encrypts a file with a key of its own, puts it where the service keeps files and posts the message that shows it: an image or a
// video as such, a voice message in the form WeChat plays, and anything else as a document
func (a *account) file(ctx context.Context, chat gateway.Chat, file gateway.File, name string) (string, error) {
	body, _, err := a.link.Open(ctx, file)
	if err != nil {
		return "", err
	}
	plain, err := io.ReadAll(io.LimitReader(body, uploadLimit+1))
	body.Close()
	if err != nil {
		return "", err
	}
	if len(plain) > uploadLimit {
		return "", gateway.Refuse(fmt.Errorf("The file is more than the %s that is sent to WeChat.", strs.Size(uploadLimit)))
	}
	if len(plain) == 0 {
		return "", gateway.Refuse(errors.New("The file holds nothing, and WeChat takes no such file."))
	}
	keptAs, shownAs, field := keptFile, itemFile, "file_item"
	switch {
	case file.Kind == gateway.Image || file.Kind == gateway.Sticker || file.Kind == gateway.Animation:
		keptAs, shownAs, field = keptImage, itemImage, "image_item"
	case file.Kind == gateway.Video:
		keptAs, shownAs, field = keptVideo, itemVideo, "video_item"
	case file.Kind == gateway.Voice && strings.EqualFold(filepath.Ext(name), ".silk"):
		keptAs, shownAs, field = keptVoice, itemVoice, "voice_item"
	}
	key, word := make([]byte, 16), make([]byte, 16)
	rand.Read(key)
	rand.Read(word)
	sum := md5.Sum(plain)
	sealed := seal(key, plain)
	var slot struct {
		status
		Param string `json:"upload_param"`
		URL   string `json:"upload_full_url"`
	}
	err = a.call(ctx, a.base, "ilink/bot/getuploadurl", map[string]any{"filekey": hex.EncodeToString(word), "media_type": keptAs,
		"to_user_id": chat.ID, "rawsize": len(plain), "rawfilemd5": hex.EncodeToString(sum[:]), "filesize": len(sealed), "no_need_thumb": true,
		"aeskey": hex.EncodeToString(key)}, &slot, callLimit)
	if err == nil {
		err = slot.failed()
	}
	if err != nil {
		return "", fmt.Errorf("WeChat gave no place to put the file: %w", err)
	}
	address := slot.URL
	if address == "" && slot.Param != "" {
		address = a.cdn + "/upload?encrypted_query_param=" + url.QueryEscape(slot.Param) + "&filekey=" + hex.EncodeToString(word)
	}
	if address == "" {
		return "", errors.New("WeChat named no place to put the file.")
	}
	uploading, cancel := context.WithTimeout(ctx, uploadFor)
	defer cancel()
	request, err := http.NewRequestWithContext(uploading, http.MethodPost, address, strings.NewReader(string(sealed)))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := a.client.Do(request)
	if err != nil {
		return "", err
	}
	io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	response.Body.Close()
	// The service says where the file is kept in a header of its answer
	where := response.Header.Get("x-encrypted-param")
	if response.StatusCode != http.StatusOK || where == "" {
		return "", &wire.Error{Status: response.StatusCode, Body: "the file was not taken"}
	}
	shown := map[string]any{"media": map[string]any{"encrypt_query_param": where, "encrypt_type": 1,
		"aes_key": base64.StdEncoding.EncodeToString([]byte(hex.EncodeToString(key)))}}
	switch shownAs {
	case itemFile:
		shown["file_name"], shown["len"] = name, strconv.Itoa(len(plain))
	case itemImage:
		shown["mid_size"] = len(sealed)
	case itemVideo:
		shown["video_size"], shown["play_length"], shown["video_md5"] = len(sealed), int(file.Seconds), hex.EncodeToString(sum[:])
	case itemVoice:
		shown["encode_type"], shown["bits_per_sample"], shown["sample_rate"], shown["playtime"] = 6, 16, 24000, int(file.Seconds*1000)
	}
	return a.post(ctx, chat.ID, []map[string]any{{"type": shownAs, field: shown}})
}

// The ticket that showing a person an answer is being written takes, asked of the service when the one kept is too old; empty when the
// service gives none
func (a *account) ticket(ctx context.Context, to string) (string, error) {
	a.mu.Lock()
	held, carried, linked := a.tickets[to], a.contexts[to], a.Token != ""
	a.mu.Unlock()
	if !linked {
		return "", nil
	}
	if held.value != "" && time.Since(held.at) < ticketFor {
		return held.value, nil
	}
	var got struct {
		status
		Ticket string `json:"typing_ticket"`
	}
	asked := map[string]any{"ilink_user_id": to}
	if carried != "" {
		asked["context_token"] = carried
	}
	if err := a.call(ctx, a.base, "ilink/bot/getconfig", asked, &got, callLimit); err != nil || got.Ticket == "" {
		return "", err
	}
	a.mu.Lock()
	a.tickets[to] = ticket{value: got.Ticket, at: time.Now()}
	a.mu.Unlock()
	return got.Ticket, nil
}

// Shows that an answer is being written, which the service takes a ticket for that it hands out per person
func (a *account) Typing(ctx context.Context, chat gateway.Chat) error {
	held, err := a.ticket(ctx, chat.ID)
	if err != nil || held == "" {
		return err
	}
	return a.call(ctx, a.base, "ilink/bot/sendtyping", map[string]any{"ilink_user_id": chat.ID, "typing_ticket": held, "status": typingOn}, nil,
		callLimit)
}

// Shows the person that no answer is being written any more, where a ticket to show that it was is kept
func (a *account) quiet(ctx context.Context, chat gateway.Chat) {
	a.mu.Lock()
	held := a.tickets[chat.ID]
	a.mu.Unlock()
	if held.value == "" || time.Since(held.at) >= ticketFor {
		return
	}
	a.call(ctx, a.base, "ilink/bot/sendtyping", map[string]any{"ilink_user_id": chat.ID, "typing_ticket": held.value, "status": typingOff}, nil,
		callLimit)
}
