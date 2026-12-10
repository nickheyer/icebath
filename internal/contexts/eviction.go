package contexts

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"slices"
	"strings"
	"sync"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The policy the send path retires old tool images by. Images are held until a request would cross a real limit of the provider and
// then retired in whole batches, so the cached prompt is rewritten once a batch rather than on every new image
const (
	// Image blocks of a request past which the provider holds every image of it to ManyImageSide, and the blocks a request takes when
	// every image is known to be within that side
	ManyImageLimit = 20
	ImageHardLimit = 100
	// Characters of image data one request carries at most, room left for its text under the provider's limit on a request
	ImageBudget = 24_000_000
	// Tool results whose images are retired at once, and the newest ones kept when images the user attached alone fill the request
	RetireBatch = 8
	ImageFloor  = 3
	// Longest side in pixels of an image a request with many images may carry
	ManyImageSide = 2000
	// Bytes of an image read for its size: what 32 KiB of base64 decodes to, room enough for any PNG or JPEG header
	headerProbe = 32 * 1024 / 4 * 3
	// What a tool result says in place of the images taken out of it
	retiredImageNote = "[screenshot removed to save context]"
)

// Markers of a JPEG segment that states the size of the frame
var jpegFrameMarkers = []byte{0xC0, 0xC1, 0xC2, 0xC3, 0xC5, 0xC6, 0xC7, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF}

// ImageSize returns the width and height a PNG or JPEG header states, false for any other image or one whose header can't be read. A
// JPEG is walked segment by segment to its first frame, never past the start of its scan
func ImageSize(raw []byte) (int, int, bool) {
	if bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")) && len(raw) >= 24 {
		return int(binary.BigEndian.Uint32(raw[16:20])), int(binary.BigEndian.Uint32(raw[20:24])), true
	}
	if !bytes.HasPrefix(raw, []byte{0xFF, 0xD8}) || len(raw) <= 4 {
		return 0, 0, false
	}
	for i := 2; i+9 < len(raw); {
		if raw[i] != 0xFF {
			i++
			continue
		}
		mark := raw[i+1]
		i += 2
		for mark == 0xFF && i < len(raw) {
			mark = raw[i]
			i++
		}
		if mark == 0xD8 || mark == 0xD9 {
			continue
		}
		if mark == 0xDA || i+2 > len(raw) {
			break
		}
		size := int(binary.BigEndian.Uint16(raw[i : i+2]))
		if size < 2 || i+size > len(raw) {
			break
		}
		if slices.Contains(jpegFrameMarkers, mark) && size >= 7 {
			return int(binary.BigEndian.Uint16(raw[i+5 : i+7])), int(binary.BigEndian.Uint16(raw[i+3 : i+5])), true
		}
		i += size
	}
	return 0, 0, false
}

// SmallImage reports whether an image's longest side is known from its header and within ManyImageSide. An image whose size can't be read
// is not small, so a request that carries one keeps the stricter limit on its blocks
func SmallImage(raw []byte) bool {
	w, h, ok := ImageSize(raw[:min(len(raw), headerProbe)])
	return ok && max(w, h) <= ManyImageSide
}

// RetireCount returns how many of the oldest tool results with images to retire for a request: blocks and sizes are the image blocks and
// the characters of image data of each such result, newest first, reserved and reservedBytes those of the images the user attached, which
// are never retired. sizes nil leaves the characters out. small says every image of the request is within ManyImageSide, which raises
// the limit on blocks from ManyImageLimit to ImageHardLimit. The count is the largest any newest part of the results asks for, so it
// steps up in whole batches as the overshoot grows and never falls back as newer images arrive
func RetireCount(blocks []int, reserved int, sizes []int, reservedBytes int, small bool) int {
	limit := ManyImageLimit
	if small {
		limit = ImageHardLimit
	}
	total, retire := len(blocks), 0
	for m := 1; m <= total; m++ {
		var tail []int
		if sizes != nil {
			tail = sizes[total-m:]
		}
		retire = max(retire, retireOne(blocks[total-m:], reserved, tail, reservedBytes, limit))
	}
	return retire
}

// Results to retire for one request on its own: none when everything fits; when the images the user attached alone break the limit on
// blocks, whole batches down toward the floor of newest results, the batch narrowed to what the bytes let stay; otherwise whole batches
// until the request fits, a batch never wider than the newest results that fit less the floor
func retireOne(blocks []int, reserved int, sizes []int, reservedBytes, limit int) int {
	total := len(blocks)
	keptBlocks, keptBytes := make([]int, total+1), make([]int, total+1)
	for i := range total {
		keptBlocks[i+1] = keptBlocks[i] + blocks[i]
		keptBytes[i+1] = keptBytes[i]
		if sizes != nil {
			keptBytes[i+1] += sizes[i]
		}
	}
	bytesFit := func(n int) bool { return sizes == nil || reservedBytes+keptBytes[n] <= ImageBudget }
	fits := func(n int) bool { return reserved+keptBlocks[n] <= limit && bytesFit(n) }
	if fits(total) {
		return 0
	}
	floor := min(ImageFloor, total)
	if !fits(0) && bytesFit(floor) {
		window := floor
		for k := floor; k <= total; k++ {
			if bytesFit(k) {
				window = k
			}
		}
		quantum := max(1, min(RetireBatch, window-floor+1))
		excess := total - floor
		return excess - excess%quantum
	}
	window := 0
	if fits(0) {
		for k := 0; k <= total; k++ {
			if fits(k) {
				window = k
			}
		}
	}
	quantum := max(1, min(RetireBatch, window-floor))
	retire := 0
	for retire < total {
		retire = min(retire+quantum, total)
		if fits(total - retire) {
			break
		}
	}
	return retire
}

// Retired holds the call ids of the tool results whose images the send path retired in a session. A request that drops an attached image
// relaxes the limit, and deciding again from nothing would bring back images an earlier request retired, rewriting the cached prompt
// back. The zero value is ready to use
type Retired struct {
	mu      sync.Mutex
	session string
	ids     map[string]bool
}

// Latch returns retire widened to cover every result up to the newest one retired before, of the call ids of the results with images
// newest first, and remembers the results it retires. A session other than the one it holds starts with none retired. A nil Retired
// remembers nothing
func (r *Retired) Latch(session string, retire int, ids []string) int {
	if r == nil {
		return retire
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ids == nil || r.session != session {
		r.session, r.ids = session, map[string]bool{}
	}
	total := len(ids)
	for n, id := range ids {
		if id != "" && r.ids[id] {
			retire = max(retire, total-n)
			break
		}
	}
	retire = min(retire, total)
	for _, id := range ids[total-retire:] {
		if id != "" {
			r.ids[id] = true
		}
	}
	return retire
}

// EvictToolImages returns the messages of a request with the images of its oldest tool results taken out once the request would carry
// more images, or more image data, than the provider takes in one request, the results a note in their place. Images of any other
// message count against the limits and are never taken out. The retired results are latched for the session, so they stay retired on
// later requests. The messages given are not changed: a message that loses its images is a copy
func EvictToolImages(messages []*sessionsv1.Message, retired *Retired, session string) []*sessionsv1.Message {
	type carrier struct {
		at     int
		images []*sessionsv1.Media
	}
	var carriers []carrier
	var reserved []*sessionsv1.Media
	for i := len(messages) - 1; i >= 0; i-- {
		images := carriedImages(messages[i])
		switch {
		case len(images) == 0:
		case messages[i].GetRole() == sessionsv1.Role_ROLE_TOOL:
			carriers = append(carriers, carrier{at: i, images: images})
		default:
			reserved = append(reserved, images...)
		}
	}
	if len(carriers) == 0 {
		return messages
	}
	small := !slices.ContainsFunc(reserved, func(m *sessionsv1.Media) bool { return !SmallImage(m.GetData()) })
	blocks, sizes, ids := make([]int, len(carriers)), make([]int, len(carriers)), make([]string, len(carriers))
	for i, c := range carriers {
		blocks[i], ids[i] = len(c.images), messages[c.at].GetToolCallId()
		for _, image := range c.images {
			sizes[i] += dataURLChars(image)
			small = small && SmallImage(image.GetData())
		}
	}
	reservedBytes := 0
	for _, image := range reserved {
		reservedBytes += dataURLChars(image)
	}
	retire := retired.Latch(session, RetireCount(blocks, len(reserved), sizes, reservedBytes, small), ids)
	if retire == 0 {
		return messages
	}
	out := slices.Clone(messages)
	for _, c := range carriers[len(carriers)-retire:] {
		out[c.at] = retiredCopy(messages[c.at])
	}
	return out
}

// Images a message carries
func carriedImages(m *sessionsv1.Message) []*sessionsv1.Media {
	var images []*sessionsv1.Media
	for _, media := range m.GetMedia() {
		if strings.HasPrefix(media.GetMimeType(), "image/") {
			images = append(images, media)
		}
	}
	return images
}

// Characters an image takes in a request, as the data URL that carries it
func dataURLChars(image *sessionsv1.Media) int {
	return len("data:") + len(image.GetMimeType()) + len(";base64,") + base64.StdEncoding.EncodedLen(len(image.GetData()))
}

// Copy of a tool result with its images taken out and the note in their place, any other media kept
func retiredCopy(m *sessionsv1.Message) *sessionsv1.Message {
	out := Rewritten(m, strings.TrimSpace(Text(m)+"\n"+retiredImageNote))
	out.Media = slices.DeleteFunc(out.GetMedia(), func(media *sessionsv1.Media) bool { return strings.HasPrefix(media.GetMimeType(), "image/") })
	if len(out.Media) == 0 {
		out.Media = nil
	}
	return out
}
