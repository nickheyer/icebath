package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/gatewaytest"
)

// A recording of Opus in Ogg whose packets are of the sizes given, each twenty milliseconds of sound, as many to a page as said
func recording(skip int, perPage int, sizes ...int) []byte {
	var out bytes.Buffer
	sequence := uint32(0)
	page := func(granule uint64, packets ...[]byte) {
		var table, body []byte
		for _, packet := range packets {
			for left := len(packet); ; left -= 255 {
				if left < 255 {
					table = append(table, byte(left))
					break
				}
				table = append(table, 255)
			}
			body = append(body, packet...)
		}
		head := make([]byte, 27)
		copy(head, "OggS")
		binary.LittleEndian.PutUint64(head[6:], granule)
		binary.LittleEndian.PutUint32(head[14:], 7)
		binary.LittleEndian.PutUint32(head[18:], sequence)
		head[26] = byte(len(table))
		sequence++
		out.Write(head)
		out.Write(table)
		out.Write(body)
	}
	opening := make([]byte, 19)
	copy(opening, "OpusHead")
	opening[8], opening[9] = 1, 1
	binary.LittleEndian.PutUint16(opening[10:], uint16(skip))
	binary.LittleEndian.PutUint32(opening[12:], 48000)
	page(0, opening)
	page(0, append([]byte("OpusTags"), make([]byte, 8)...))
	played := uint64(skip)
	for at := 0; at < len(sizes); at += perPage {
		var packets [][]byte
		for _, size := range sizes[at:min(at+perPage, len(sizes))] {
			packets = append(packets, bytes.Repeat([]byte{0x55}, size))
			played += 960
		}
		page(played, packets...)
	}
	return out.Bytes()
}

// Discord's side of the posts a bot makes, which keeps each and answers the voice messages as told
type posts struct {
	mu sync.Mutex
	// The fields of each post by their names, the bytes of a file under the name of its field
	made []map[string]string
	// What a voice message is answered with, taken for none
	refuse int
}

func (p *posts) RoundTrip(request *http.Request) (*http.Response, error) {
	fields := map[string]string{"path": request.URL.Path}
	_, params, _ := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if params["boundary"] != "" {
		reader := multipart.NewReader(request.Body, params["boundary"])
		for {
			part, err := reader.NextPart()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(part)
			fields[part.FormName()] = string(data)
			if part.FileName() != "" {
				fields[part.FormName()+" name"] = part.FileName() + " " + part.Header.Get("Content-Type")
			}
		}
	} else {
		data, _ := io.ReadAll(request.Body)
		fields["payload_json"] = string(data)
	}
	p.mu.Lock()
	p.made = append(p.made, fields)
	id := "m" + string(rune('0'+len(p.made)))
	refuse := p.refuse
	p.mu.Unlock()
	answer := func(status int, body string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	}
	if refuse != 0 && strings.Contains(fields["payload_json"], `"flags":8192`) {
		return answer(refuse, `{"code":50173,"message":"Cannot send voice messages in this channel"}`)
	}
	return answer(http.StatusOK, `{"id":"`+id+`","channel_id":"c"}`)
}

// The posts made since they were last asked for
func (p *posts) taken() []map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := p.made
	p.made = nil
	return out
}

func TestVoiceMessages(t *testing.T) {
	// How long a recording lasts and the line drawn for it come from its pages: what is not played of its start does not count, a
	// packet may fill more than one segment, and the louder half draws the higher line
	quiet, loud := 20, 600
	sizes := append(slicesOf(quiet, 50), slicesOf(loud, 50)...)
	data := recording(312, 7, sizes...)
	seconds, wave, ok := opusNote(data)
	if !ok || seconds != 2 || len(wave) != 20 {
		t.Fatalf("the recording lasts %v seconds with a line of %d points, %v", seconds, len(wave), ok)
	}
	for i, point := range wave {
		if i < 10 && point != 9 || i >= 10 && point != 255 {
			t.Fatalf("the line is %v", wave)
		}
	}
	if seconds, wave, ok := opusNote(recording(0, 1, slicesOf(40, 3000)...)); !ok || seconds != 60 || len(wave) != wavePoints {
		t.Errorf("a long recording lasts %v seconds with a line of %d points, %v", seconds, len(wave), ok)
	}
	if _, wave, ok := opusNote(recording(0, 1, 0, 0, 0)); !ok || !bytes.Equal(wave, []byte{0}) {
		t.Errorf("a recording of nothing draws %v, %v", wave, ok)
	}
	vorbis := bytes.Replace(data, []byte("OpusHead"), []byte("\x01vorbis\x00"), 1)
	for what, other := range map[string][]byte{"sound of another kind in Ogg": vorbis, "an MP3": []byte("ID3\x04 and so on, for a while longer"),
		"nothing": nil, "a recording cut short": data[:len(data)-100], "a recording with no sound": recording(0, 1)} {
		if _, _, ok := opusNote(other); ok {
			t.Errorf("%s was taken for a voice message", what)
		}
	}

	b, _ := offline(t, nil)
	api := &posts{}
	b.session.Client = &http.Client{Transport: api}
	ctx := context.Background()
	dir := t.TempDir()
	file := func(name string, data []byte) gateway.File {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return gateway.File{Kind: gateway.Voice, Name: name, Path: path, MIME: "audio/ogg"}
	}
	place := gateway.Chat{ID: "c", Kind: gateway.Group}
	// A recording goes as a voice message, told with how long it lasts and its line, answering what it answers
	sent, err := b.Send(ctx, place, gateway.Outgoing{Files: []gateway.File{file("reply.ogg", data)}, Reply: "m0", Silent: true})
	if err != nil || len(sent.IDs) != 1 || sent.IDs[0] != "m1" {
		t.Fatalf("Send = %+v, %v", sent, err)
	}
	made := api.taken()
	if len(made) != 1 || made[0]["path"] != "/api/v9/channels/c/messages" || made[0]["files[0]"] != string(data) ||
		made[0]["files[0] name"] != "voice-message.ogg audio/ogg" {
		t.Fatalf("the voice message went as %d posts to %q", len(made), made[0]["path"])
	}
	var told struct {
		Flags       int `json:"flags"`
		Attachments []struct {
			ID       string  `json:"id"`
			Name     string  `json:"filename"`
			Seconds  float64 `json:"duration_secs"`
			Waveform string  `json:"waveform"`
		} `json:"attachments"`
		Reference map[string]any `json:"message_reference"`
		Content   string         `json:"content"`
	}
	if err := json.Unmarshal([]byte(made[0]["payload_json"]), &told); err != nil {
		t.Fatal(err)
	}
	line, _ := base64.StdEncoding.DecodeString(told.Attachments[0].Waveform)
	if told.Flags != 8192|4096 || len(told.Attachments) != 1 || told.Attachments[0].ID != "0" || told.Attachments[0].Name != "voice-message.ogg" ||
		told.Attachments[0].Seconds != 2 || !bytes.Equal(line, wave) || told.Reference["message_id"] != "m0" || told.Content != "" {
		t.Errorf("the voice message was told as %s", made[0]["payload_json"])
	}
	// The text that came with it goes in a message after it, as Discord takes none with a voice message
	sent, err = b.Send(ctx, place, gateway.Outgoing{Text: "Here it is.", Files: []gateway.File{file("reply.ogg", data)}, Reply: "m0"})
	if err != nil || len(sent.IDs) != 2 {
		t.Fatalf("Send = %+v, %v", sent, err)
	}
	if made = api.taken(); len(made) != 2 || !strings.Contains(made[0]["payload_json"], `"flags":8192`) ||
		!strings.Contains(made[1]["payload_json"], `"content":"Here it is."`) || strings.Contains(made[1]["payload_json"], "message_reference") {
		t.Errorf("a voice message with text went as %v", made)
	}
	// A recording Discord plays as no voice message goes as the file it is, with its text
	sent, err = b.Send(ctx, place, gateway.Outgoing{Text: "A song.", Files: []gateway.File{file("song.mp3", []byte("ID3 song"))}})
	if err != nil || len(sent.IDs) != 1 {
		t.Fatalf("Send = %+v, %v", sent, err)
	}
	if made = api.taken(); len(made) != 1 || made[0]["files[0]"] != "ID3 song" || !strings.HasPrefix(made[0]["files[0] name"], "song.mp3 ") ||
		!strings.Contains(made[0]["payload_json"], `"content":"A song."`) || strings.Contains(made[0]["payload_json"], "8192") {
		t.Errorf("a recording of another kind went as %v", made)
	}
	// So does one Discord takes no voice message for where it is posted, and one that came with buttons or other files
	api.refuse = http.StatusBadRequest
	if sent, err = b.Send(ctx, place, gateway.Outgoing{Files: []gateway.File{file("reply.ogg", data)}}); err != nil || len(sent.IDs) != 1 {
		t.Fatalf("Send = %+v, %v", sent, err)
	}
	if made = api.taken(); len(made) != 2 || !strings.Contains(made[0]["payload_json"], `"flags":8192`) || made[1]["files[0]"] != string(data) ||
		!strings.HasPrefix(made[1]["files[0] name"], "reply.ogg ") || strings.Contains(made[1]["payload_json"], "8192") {
		t.Errorf("a voice message Discord would not take went as %d posts", len(made))
	}
	api.refuse = 0
	if _, err = b.Send(ctx, place, gateway.Outgoing{Files: []gateway.File{file("a.ogg", data), file("b.ogg", data)}}); err != nil {
		t.Fatal(err)
	}
	if made = api.taken(); len(made) != 1 || strings.Contains(made[0]["payload_json"], "8192") || made[0]["files[1]"] != string(data) {
		t.Errorf("two recordings went as %d posts", len(made))
	}
	if platform := gatewaytest.Platform(t, func(registry *gateway.Registry) { Register(registry, nil) }); platform.VoiceFormat != "ogg" {
		t.Errorf("Discord says it plays %q as a voice message", platform.VoiceFormat)
	}
}

// As many of the number as asked
func slicesOf(value, count int) []int {
	out := make([]int, count)
	for i := range out {
		out[i] = value
	}
	return out
}
