package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TIM message element type identifiers.
const (
	textPart   = "TIMTextElem"
	imagePart  = "TIMImageElem"
	soundPart  = "TIMSoundElem"
	videoPart  = "TIMVideoFileElem"
	filePart   = "TIMFileElem"
	customPart = "TIMCustomElem"
	facePart   = "TIMFaceElem"
)

// Custom TIM element subtypes for mentions, forwarded chat logs, share cards, and parsed links.
const (
	mention = 1002
	record  = 1009
	shared  = 1010
	linked  = 1007
)

// Callback commands for recalled messages in group and direct chats.
var recalls = []string{"Group.CallbackAfterRecallMsg", "C2C.CallbackAfterMsgWithDraw"}

// Placeholder strings emitted by Yuanbao when an attachment payload is omitted.
var placeholders = []string{"[image]", "[图片]", "[file]", "[文件]", "[video]", "[视频]", "[voice]", "[语音]"}

// decoded parses an incoming Yuanbao push payload from JSON or protobuf wire format.
func decoded(data []byte) (push, bool) {
	if told, ok := decodeJSONPush(data); ok {
		return told, true
	}
	return decodePush(data)
}

// gather buffers consecutive message frames from the same sender and chat until the merge window elapses.
func (b *bot) gather(data []byte) {
	told, ok := decoded(data)
	if !ok {
		return
	}
	// Process recall events immediately without buffering.
	if slices.Contains(recalls, told.Command) {
		if b.link.Context().Err() != nil {
			return
		}
		b.recalled(told)
		return
	}
	key := told.From + "\x00" + told.Group
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if b.link.Context().Err() != nil {
		b.arrivals++
		waiting := &gathered{arrival: b.arrivals, frames: [][]byte{data}}
		b.mu.Unlock()
		b.deliver(waiting)
		return
	}
	held := b.gathering[key]
	if held == nil {
		b.arrivals++
		held = &gathered{arrival: b.arrivals}
		b.gathering[key] = held
	} else {
		held.timer.Stop()
	}
	held.frames = append(held.frames, data)
	held.timer = time.AfterFunc(gatherFor, func() {
		b.mu.Lock()
		if b.closed || b.gathering[key] != held {
			b.mu.Unlock()
			return
		}
		delete(b.gathering, key)
		b.delivering.Add(1)
		b.mu.Unlock()
		defer b.delivering.Done()
		b.deliver(held)
	})
	b.mu.Unlock()
}

// placed builds the gateway Chat and Person metadata for a decoded push event.
func (b *bot) placed(told push) (gateway.Chat, gateway.Person) {
	from := gateway.Person{ID: told.From, Name: told.Nickname}
	if made := strings.TrimSpace(told.Owner); made != "" && made == told.From {
		from.Roles = []string{owner}
	}
	if told.Group != "" {
		return gateway.Chat{ID: group + told.Group, Kind: gateway.Group, Title: strs.Filled(told.GroupName, told.Group)}, from
	}
	return gateway.Chat{ID: told.From, Kind: gateway.Direct, Title: told.Nickname}, from
}

// recalled delivers message withdrawal events to the host.
func (b *bot) recalled(told push) {
	chat, from := b.placed(told)
	if chat.ID == "" {
		return
	}
	gone := told.Recalled
	if told.Command != "Group.CallbackAfterRecallMsg" {
		gone = []recalled{{ID: told.ID, Seq: told.Seq}}
	}
	for _, one := range gone {
		id := one.ID
		if id == "" && one.Seq != 0 {
			id = strconv.FormatInt(one.Seq, 10)
		}
		if id != "" {
			b.link.Receive(gateway.Message{ID: id, Chat: chat, From: from, Withdrawn: true})
		}
	}
}

// arrived merges buffered push frames and delivers the resulting message to the host.
func (b *bot) arrived(frames [][]byte) {
	var told push
	for i, data := range frames {
		part, ok := decoded(data)
		if !ok {
			continue
		}
		if i == 0 || told.From == "" {
			told = part
			continue
		}
		if len(part.Body) > 0 {
			told.Body = append(append(told.Body, element{Type: textPart, Content: content{Text: "\n"}}), part.Body...)
		}
	}
	self, _ := b.self()
	if told.From == "" || told.From == self {
		return
	}
	chat, from := b.placed(told)
	out := gateway.Message{ID: told.ID, Chat: chat, From: from, Mentioned: chat.Kind == gateway.Direct}
	var words []string
	for _, part := range told.Body {
		c := part.Content
		switch part.Type {
		case textPart:
			words = append(words, c.Text)
		case imagePart:
			// Yuanbao provides multiple image sizes; index 1 is the standard full-resolution variant.
			address := ""
			if len(c.Images) > 1 {
				address = c.Images[1].URL
			}
			if address == "" && len(c.Images) > 0 {
				address = c.Images[0].URL
			}
			if address = strings.TrimSpace(address); address != "" {
				out.Files = append(out.Files, gateway.File{Kind: gateway.Image, Name: "image.jpg", ID: address})
			}
		case soundPart, videoPart, filePart:
			kind, name := gateway.Voice, "voice.amr"
			switch part.Type {
			case videoPart:
				kind, name = gateway.Video, "video.mp4"
			case filePart:
				name = strs.Filled(strings.TrimSpace(c.Name), "file")
				kind = gateway.KindOf(name)
			}
			if address := strings.TrimSpace(c.URL); address != "" {
				out.Files = append(out.Files, gateway.File{Kind: kind, Name: name, Size: c.Size, ID: address})
			} else if part.Type == filePart && c.Name != "" {
				words = append(words, "[file: "+c.Name+"]")
			}
		case facePart:
			var face struct {
				Name string `json:"name"`
			}
			json.Unmarshal([]byte(c.Data), &face)
			if name := strings.TrimSpace(face.Name); name != "" {
				words = append(words, "[emoji: "+name+"]")
			} else {
				words = append(words, "[emoji]")
			}
		case customPart:
			said, named, files := b.custom(c, self)
			out.Mentioned = out.Mentioned || named
			out.Files = append(out.Files, files...)
			if said != "" {
				words = append(words, said)
			}
		default:
			if part.Type != "" {
				words = append(words, "["+part.Type+"]")
			}
		}
	}
	out.Text = strings.TrimSpace(strings.Join(words, " "))
	// Normalize full-width Chinese slash prefix to ASCII slash for command parsing.
	if rest, wide := strings.CutPrefix(out.Text, "／"); wide {
		out.Text = "/" + rest
	}
	if len(out.Files) == 0 && (out.Text == "" || slices.Contains(placeholders, out.Text)) {
		return
	}
	// Always mark group steering commands as mentioned so Command() can inspect and enforce owner permissions.
	if _, steering := b.steers(out.Text); chat.Kind == gateway.Group && steering {
		out.Mentioned = true
	}
	var custom struct {
		Quote *struct {
			ID     string `json:"id"`
			Desc   string `json:"desc"`
			Name   string `json:"sender_nickname"`
			Sender string `json:"sender_id"`
		} `json:"quote"`
	}
	if json.Unmarshal([]byte(told.Custom), &custom) == nil && custom.Quote != nil {
		quote := custom.Quote
		if id, text := strings.TrimSpace(quote.ID), strings.TrimSpace(quote.Desc); id != "" || text != "" {
			own := self != "" && quote.Sender == self
			out.Reply = &gateway.Quote{ID: id, Text: text, From: gateway.Person{ID: quote.Sender, Name: quote.Name, Bot: own}, Own: own}
		}
	}
	if out.Mentioned {
		b.home(chat, from)
	}
	b.link.Receive(out)
}

// custom decodes a TIMCustomElem payload (mentions, forwarded chats, share cards, or links).
func (b *bot) custom(c content, self string) (said string, named bool, files []gateway.File) {
	var held struct {
		Type    int64  `json:"elem_type"`
		Text    string `json:"text"`
		User    string `json:"user_id"`
		Title   string `json:"title"`
		Link    string `json:"link"`
		Card    string `json:"card_content"`
		Wechat  string `json:"wechat_des"`
		Content string `json:"content"`
	}
	if c.Data == "" || json.Unmarshal([]byte(c.Data), &held) != nil {
		return strs.Filled(c.Data, "[unsupported message type]"), false, nil
	}
	switch held.Type {
	case mention:
		// Strip @mentions targeting the bot from the message text.
		if self != "" && held.User == self {
			return "", true, nil
		}
		return strs.Filled(held.Text, "[mention]"), false, nil
	case record:
		lines, files := passedOn(c.More)
		if len(lines) == 0 {
			return strs.Filled(held.Text, "[chat record]"), false, nil
		}
		return "[Forwarded messages from another chat]\n" + strings.Join(lines, "\n"), false, files
	case shared:
		lines := []string{"[share_card: " + held.Title + "]"}
		if held.Link != "" {
			lines[0] = "[share_card: " + held.Title + " | " + held.Link + "]"
		}
		if preview := strs.Filled(held.Card, held.Wechat); preview != "" {
			lines = append(lines, "Preview: "+preview)
		}
		if held.Link != "" {
			lines = append(lines, "[visit link for full content]")
		}
		return strings.Join(lines, "\n"), false, nil
	case linked:
		var inner struct {
			Link string `json:"link"`
		}
		if json.Unmarshal([]byte(held.Content), &inner) == nil && inner.Link != "" {
			return "[link: " + inner.Link + " | visit link for full content]", false, nil
		}
	}
	return "[unsupported message type]", false, nil
}

// passedOn decodes forwarded chat logs from a custom element's extension map into text lines and file attachments.
func passedOn(more map[string]string) (lines []string, files []gateway.File) {
	for _, key := range slices.Sorted(maps.Keys(more)) {
		value := more[key]
		if !strings.HasPrefix(key, "wexin_forward_msg_") || value == "" {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			continue
		}
		records, ok := decodeForwarded(raw)
		if !ok {
			continue
		}
		for _, one := range records {
			var parts []string
			for _, part := range one.Parts {
				switch part.Type {
				case 1:
					parts = append(parts, part.Text)
				case 2:
					for _, media := range part.Media {
						kind := map[string]string{"image": gateway.Image, "file": gateway.Document, "document": gateway.Document, "code": gateway.Document,
							"video": gateway.Video}[strings.ToLower(strings.TrimSpace(media.Type))]
						address := strings.TrimSpace(media.URL)
						switch {
						case kind != "" && address != "":
							// Prefer Yuanbao's resource ID for authenticated download resolution when available.
							name := strs.Filled(media.Name, kind)
							files = append(files, gateway.File{Kind: kind, Name: name, Size: media.Size, ID: strs.Filled(strings.TrimSpace(media.ID), address)})
							parts = append(parts, "["+kind+": "+name+"]")
						case strings.EqualFold(media.Type, "url"):
							parts = append(parts, strings.TrimSpace("[link] "+media.Name+" "+address))
						default:
							parts = append(parts, strings.TrimSpace("["+strs.Filled(strings.ToLower(media.Type), "media")+"] "+strs.Filled(media.Name, address)))
						}
					}
				case 3:
					parts = append(parts, "[a chat record within this one]")
				default:
					if one.Plain != "" {
						parts = append(parts, one.Plain)
					}
				}
			}
			body := strings.TrimSpace(strings.Join(parts, "  "))
			if body == "" {
				body = one.Plain
			}
			lines = append(lines, strs.Filled(one.Sender, "Someone")+": "+body)
		}
		return lines, files
	}
	return nil, nil
}

// credentials builds HTTP auth headers for Yuanbao resource API calls.
func (b *bot) credentials(ctx context.Context, from string) (http.Header, error) {
	token, err := b.token.Get(ctx)
	if err != nil {
		return nil, err
	}
	id, _ := b.self()
	header := http.Header{"X-ID": {strs.Filled(id, b.app)}, "X-Token": {token}, "X-Source": {from}}
	if b.route != "" {
		header.Set("X-Route-Env", b.route)
	}
	return header, nil
}

// resource extracts the Yuanbao resource ID from a raw ID or resource download URL.
func resource(address string) string {
	address = strings.TrimSpace(address)
	if address != "" && !strings.Contains(address, "://") {
		return address
	}
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	query := parsed.Query()
	return strings.TrimSpace(strs.Filled(query.Get("resourceId"), query.Get("resourceid")))
}

// Fetch resolves a Yuanbao resource ID to a signed download URL and streams the file.
func (b *bot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	address := strs.Filled(file.ID, file.URL)
	if id := resource(address); id != "" {
		for try := 0; ; try++ {
			// Resource API calls require the sign-in source header.
			_, source := b.self()
			header, err := b.credentials(ctx, strs.Filled(source, "web"))
			if err != nil {
				return nil, err
			}
			var answer struct {
				Code    int    `json:"code"`
				Message string `json:"msg"`
				Data    struct {
					URL  string `json:"url"`
					Real string `json:"realUrl"`
				} `json:"data"`
				URL  string `json:"url"`
				Real string `json:"realUrl"`
			}
			calling, cancel := context.WithTimeout(ctx, callLimit)
			err = wire.JSON(calling, b.client, http.MethodGet, b.api+"/api/resource/v1/download?resourceId="+url.QueryEscape(id), header, nil, &answer)
			cancel()
			if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status == http.StatusUnauthorized && try == 0 {
				b.token.Drop()
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("failed to request Yuanbao download URL: %w", err)
			}
			if answer.Code != 0 {
				return nil, fmt.Errorf("Yuanbao failed to resolve download URL: %s.", strs.Filled(answer.Message, fmt.Sprintf("code %d", answer.Code)))
			}
			if address = strings.TrimSpace(strs.Filled(answer.Data.URL, answer.Data.Real, answer.URL, answer.Real)); address == "" {
				return nil, errors.New("Yuanbao returned an empty download URL.")
			}
			break
		}
	}
	body, _, err := b.link.Open(ctx, gateway.File{URL: address})
	return body, err
}
