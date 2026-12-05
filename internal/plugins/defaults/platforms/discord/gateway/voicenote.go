package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"

	"github.com/bwmarrin/discordgo"

	"github.com/nickheyer/icebath/v2/internal/gateway"
)

// Most points of the line Discord draws for a voice message
const wavePoints = 256

// Whether the message is one Discord shows as a voice message: a recording to be heard as one, alone, as Discord takes no text, no
// buttons and no other file with it
func voiceNote(out gateway.Outgoing) bool {
	return len(out.Files) == 1 && out.Files[0].Kind == gateway.Voice && len(out.Buttons) == 0
}

// What of a recording Discord asks to be told with a voice message: how long it lasts, and the line that is drawn for it. False for
// what is no Opus in Ogg, the one kind of sound Discord plays as a voice message
func opusNote(data []byte) (seconds float64, wave []byte, ok bool) {
	var sizes []int
	var last uint64
	skip, held, packets := 0, 0, 0
	for at := 0; at+27 <= len(data); {
		if string(data[at:at+4]) != "OggS" {
			return 0, nil, false
		}
		granule := binary.LittleEndian.Uint64(data[at+6 : at+14])
		segments := int(data[at+26])
		if at+27+segments > len(data) {
			break
		}
		table := data[at+27 : at+27+segments]
		body := at + 27 + segments
		for _, lace := range table {
			held += int(lace)
			if body+int(lace) > len(data) {
				return 0, nil, false
			}
			// A segment under the most a segment holds ends its packet
			if lace < 255 {
				start := body + int(lace) - held
				switch packets {
				case 0:
					// The first packet says the sound is Opus, and how much of its start is not to be played
					if start < 0 || held < 19 || string(data[start:start+8]) != "OpusHead" {
						return 0, nil, false
					}
					skip = int(binary.LittleEndian.Uint16(data[start+10 : start+12]))
				case 1:
				default:
					sizes = append(sizes, held)
				}
				packets++
				held = 0
			}
			body += int(lace)
		}
		// A page without a packet end sets its granule position to all ones
		if granule != math.MaxUint64 {
			last = granule
		}
		at = body
	}
	if packets < 2 || len(sizes) == 0 || last <= uint64(skip) {
		return 0, nil, false
	}
	seconds = float64(last-uint64(skip)) / 48000
	// Opus spends its bytes where there is something to hear, so how large the packets are follows how loud the recording is: the
	// line is their sizes, ten points to a second and no more than Discord draws
	points := min(max(int(seconds*10), 1), wavePoints, len(sizes))
	wave = make([]byte, points)
	most := 0.0
	levels := make([]float64, points)
	for i := range levels {
		from, to := i*len(sizes)/points, max((i+1)*len(sizes)/points, i*len(sizes)/points+1)
		sum := 0
		for _, size := range sizes[from:to] {
			sum += size
		}
		levels[i] = float64(sum) / float64(to-from)
		most = max(most, levels[i])
	}
	// A recording of nothing at all draws a flat line
	for i, level := range levels {
		if most > 0 {
			wave[i] = byte(math.Round(level / most * 255))
		}
	}
	return seconds, wave, true
}

// Posts a recording as a voice message, which Discord shows with its line and plays in the chat, calling whom a message of the bot may
// call. False when the recording is none Discord plays so, or one larger than Discord takes from the bot there, which then goes the
// way a file does
func (b *bot) sendVoiceNote(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (string, bool, error) {
	limit := b.uploadLimit(place)
	if out.Files[0].Size > limit {
		return "", false, nil
	}
	body, _, err := b.link.Open(ctx, out.Files[0])
	if err != nil {
		return "", false, err
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	body.Close()
	if err != nil {
		return "", false, err
	}
	seconds, wave, ok := opusNote(data)
	if !ok || int64(len(data)) > limit {
		return "", false, nil
	}
	flags := discordgo.MessageFlagsIsVoiceMessage
	if out.Silent {
		flags |= discordgo.MessageFlagsSuppressNotifications
	}
	payload := map[string]any{"flags": flags, "attachments": []map[string]any{{"id": "0", "filename": "voice-message.ogg",
		"duration_secs": math.Round(seconds*100) / 100, "waveform": base64.StdEncoding.EncodeToString(wave)}},
		"allowed_mentions": b.mentions()}
	if out.Reply != "" {
		payload["message_reference"] = map[string]any{"message_id": out.Reply, "channel_id": target(place), "fail_if_not_exists": false}
	}
	kind, form, err := discordgo.MultipartBodyWithJSON(payload, []*discordgo.File{{Name: "voice-message.ogg", ContentType: "audio/ogg",
		Reader: bytes.NewReader(data)}})
	if err != nil {
		return "", false, err
	}
	endpoint := discordgo.EndpointChannelMessages(target(place))
	raw, err := b.session.RequestRaw(http.MethodPost, endpoint, kind, form, endpoint, 0, discordgo.WithContext(ctx))
	if err != nil {
		// A server or a chat that takes no voice messages still takes the recording as a file
		if refused, ok := errors.AsType[*discordgo.RESTError](err); ok && refused.Response != nil && refused.Response.StatusCode/100 == 4 &&
			refused.Response.StatusCode != http.StatusTooManyRequests {
			b.link.Log().Debug().Str("chat", place.ID).Err(err).Msg("Discord refused a voice message here, so the recording is sent as a file")
			return "", false, nil
		}
		return "", false, settled(err)
	}
	var posted struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &posted); err != nil || posted.ID == "" {
		return "", false, errors.New("Discord gave the voice message no id.")
	}
	b.remember(posted.ID)
	return posted.ID, true, nil
}
