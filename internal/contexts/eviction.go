package contexts

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"slices"
	"strings"
	"sync"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Policy constants for retiring old tool images in batches so prompt caches are only rewritten at batch boundaries.
const (
	// ManyImageLimit is the image-block threshold above which providers enforce ManyImageSide; ImageHardLimit applies when all images qualify.
	ManyImageLimit = 20
	ImageHardLimit = 100
	// ImageBudget caps total image payload characters per request, leaving headroom for text.
	ImageBudget = 24_000_000
	// RetireBatch is the batch size for retiring tool images; ImageFloor is the minimum newest tool results retained.
	RetireBatch = 8
	ImageFloor  = 3
	// ManyImageSide is the maximum dimension (pixels) allowed when exceeding ManyImageLimit.
	ManyImageSide = 2000
	// headerProbe is the decoded byte budget (32 KiB base64) read to inspect PNG or JPEG dimensions.
	headerProbe = 32 * 1024 / 4 * 3
	// retiredImageNote replaces evicted tool-result images.
	retiredImageNote = "[screenshot removed to save context]"
)

// jpegFrameMarkers lists JPEG SOF markers that encode frame dimensions.
var jpegFrameMarkers = []byte{0xC0, 0xC1, 0xC2, 0xC3, 0xC5, 0xC6, 0xC7, 0xC9, 0xCA, 0xCB, 0xCD, 0xCE, 0xCF}

// ImageSize extracts width and height from a PNG or JPEG header, returning false if unreadable or unsupported.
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

// SmallImage reports whether an image's longest dimension is known and at most ManyImageSide.
func SmallImage(raw []byte) bool {
	w, h, ok := ImageSize(raw[:min(len(raw), headerProbe)])
	return ok && max(w, h) <= ManyImageSide
}

// RetireCount computes how many oldest tool-image results (from newest-first slices blocks and sizes) must be retired to satisfy block and byte limits.
// User-attached images (reserved, reservedBytes) are never retired; small raises the block limit to ImageHardLimit.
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

// retireOne computes the batched eviction count for a single prefix of tool-image results.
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

// Retired latches tool-call IDs for images evicted in a session so relaxed limits on later turns do not re-include them and break prompt caches.
// The zero value is ready for use.
type Retired struct {
	mu      sync.Mutex
	session string
	ids     map[string]bool
}

// Latch widens retire to include all results up through the newest previously retired ID in ids (ordered newest first), recording newly retired IDs.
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

// EvictToolImages strips images from the oldest tool results when a request exceeds provider block or byte limits, leaving a placeholder note.
// Non-tool images are counted toward limits and never evicted; evicted results remain latched per session without mutating the input slice.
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

// carriedImages returns all image media attachments on m.
func carriedImages(m *sessionsv1.Message) []*sessionsv1.Media {
	var images []*sessionsv1.Media
	for _, media := range m.GetMedia() {
		if strings.HasPrefix(media.GetMimeType(), "image/") {
			images = append(images, media)
		}
	}
	return images
}

// dataURLChars returns the encoded data URL character length for image.
func dataURLChars(image *sessionsv1.Media) int {
	return len("data:") + len(image.GetMimeType()) + len(";base64,") + base64.StdEncoding.EncodedLen(len(image.GetData()))
}

// retiredCopy returns a copy of m with image attachments replaced by retiredImageNote, preserving non-image media.
func retiredCopy(m *sessionsv1.Message) *sessionsv1.Message {
	out := Rewritten(m, strings.TrimSpace(Text(m)+"\n"+retiredImageNote))
	out.Media = slices.DeleteFunc(out.GetMedia(), func(media *sessionsv1.Media) bool { return strings.HasPrefix(media.GetMimeType(), "image/") })
	if len(out.Media) == 0 {
		out.Media = nil
	}
	return out
}
