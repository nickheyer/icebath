package gateway

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// tailRead bounds how much of an audio file's end is read to find its last Ogg page.
const tailRead = 64 << 10

// fileLength reads the duration of a WAV, Ogg (Opus or Vorbis), MP3, or MP4/M4A audio file from its own headers, or 0 when unreadable.
// It covers hosts without ffprobe, since Telegram shows a long voice note or audio clip as 0:00 without an explicit duration.
func fileLength(path string) float64 {
	file, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer file.Close()
	head := make([]byte, 4096)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	info, err := file.Stat()
	if err != nil {
		return 0
	}
	switch {
	case bytes.HasPrefix(head, []byte("RIFF")) && len(head) >= 12 && string(head[8:12]) == "WAVE":
		return wavLength(file)
	case bytes.HasPrefix(head, []byte("OggS")):
		return oggLength(file, head, info.Size())
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		return mp4Length(file, info.Size())
	case strings.EqualFold(filepath.Ext(path), ".mp3") || bytes.HasPrefix(head, []byte("ID3")) || len(head) > 1 && head[0] == 0xFF && head[1]&0xE0 == 0xE0:
		return mp3Length(file, info.Size())
	}
	return 0
}

// wavLength divides a WAV data chunk's size by the format chunk's byte rate.
func wavLength(file *os.File) float64 {
	var rate uint32
	for at := int64(12); ; {
		var chunk [8]byte
		if _, err := file.ReadAt(chunk[:], at); err != nil {
			return 0
		}
		size := int64(binary.LittleEndian.Uint32(chunk[4:]))
		switch string(chunk[:4]) {
		case "fmt ":
			var format [12]byte
			if _, err := file.ReadAt(format[:], at+8); err != nil {
				return 0
			}
			rate = binary.LittleEndian.Uint32(format[8:])
		case "data":
			if rate == 0 {
				return 0
			}
			return float64(size) / float64(rate)
		}
		at += 8 + size + size%2
	}
}

// oggLength divides the last page's granule position by the stream's sample rate, less the Opus pre-skip.
func oggLength(file *os.File, head []byte, size int64) float64 {
	var rate, skip float64
	switch {
	case bytes.Contains(head, []byte("OpusHead")):
		at := bytes.Index(head, []byte("OpusHead"))
		if at+12 > len(head) {
			return 0
		}
		rate, skip = 48000, float64(binary.LittleEndian.Uint16(head[at+10:]))
	case bytes.Contains(head, []byte("\x01vorbis")):
		at := bytes.Index(head, []byte("\x01vorbis"))
		if at+16 > len(head) {
			return 0
		}
		rate = float64(binary.LittleEndian.Uint32(head[at+12:]))
	default:
		return 0
	}
	start := max(size-tailRead, 0)
	tail := make([]byte, size-start)
	if _, err := file.ReadAt(tail, start); err != nil && err != io.EOF {
		return 0
	}
	last := bytes.LastIndex(tail, []byte("OggS"))
	if last < 0 || last+14 > len(tail) || rate == 0 {
		return 0
	}
	granule := float64(binary.LittleEndian.Uint64(tail[last+6:]))
	return max((granule-skip)/rate, 0)
}

// mp4Boxes bounds the boxes mp4Length reads, and mp4Nesting how many movie boxes it follows one inside another, so a crafted file
// cannot keep it reading.
const (
	mp4Boxes   = 4096
	mp4Nesting = 4
)

// mp4Length reads the duration and timescale of an MP4 movie header box. A box that claims more room than the box holding it ends the
// read, so offsets never pass the file or wrap around.
func mp4Length(file *os.File, size int64) float64 {
	to, nested := size, 0
	for at, read := int64(0), 0; at >= 0 && at <= to-8 && read < mp4Boxes; read++ {
		var box [8]byte
		if _, err := file.ReadAt(box[:], at); err != nil {
			return 0
		}
		length, kind := int64(binary.BigEndian.Uint32(box[:4])), string(box[4:])
		header := int64(8)
		switch length {
		case 1:
			var wide [8]byte
			if _, err := file.ReadAt(wide[:], at+8); err != nil {
				return 0
			}
			wider := binary.BigEndian.Uint64(wide[:])
			if wider > uint64(to-at) {
				return 0
			}
			length, header = int64(wider), 16
		case 0:
			length = to - at
		}
		if length < header || length > to-at {
			return 0
		}
		switch kind {
		case "moov":
			if nested++; nested > mp4Nesting {
				return 0
			}
			at, to = at+header, at+length
			continue
		case "mvhd":
			var body [32]byte
			if _, err := file.ReadAt(body[:], at+header); err != nil {
				return 0
			}
			if body[0] == 1 {
				scale, span := binary.BigEndian.Uint32(body[20:]), binary.BigEndian.Uint64(body[24:])
				if scale == 0 {
					return 0
				}
				return float64(span) / float64(scale)
			}
			scale, span := binary.BigEndian.Uint32(body[12:]), binary.BigEndian.Uint32(body[16:])
			if scale == 0 {
				return 0
			}
			return float64(span) / float64(scale)
		}
		at += length
	}
	return 0
}

// MPEG audio bitrates in kbit/s for MPEG-1 and MPEG-2/2.5 Layer III, and sample rates by version. Version 1 is reserved and has no
// sample rates.
var (
	mp3Rates1 = [16]int{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 0}
	mp3Rates2 = [16]int{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160, 0}
	mp3Hertz  = [4][3]int{3: {44100, 48000, 32000}, 2: {22050, 24000, 16000}, 0: {11025, 12000, 8000}}
)

// mp3Length reads an MP3's frame count from its Xing, Info, or VBRI header, or estimates a constant bitrate file from its size.
func mp3Length(file *os.File, size int64) float64 {
	head := make([]byte, 10)
	if _, err := file.ReadAt(head, 0); err != nil {
		return 0
	}
	start := int64(0)
	if bytes.HasPrefix(head, []byte("ID3")) {
		start = 10 + (int64(head[6]&0x7F)<<21 | int64(head[7]&0x7F)<<14 | int64(head[8]&0x7F)<<7 | int64(head[9]&0x7F))
	}
	frame := make([]byte, 4096)
	n, _ := file.ReadAt(frame, start)
	frame = frame[:n]
	at := 0
	for at+4 <= len(frame) && !(frame[at] == 0xFF && frame[at+1]&0xE0 == 0xE0) {
		at++
	}
	if at+4 > len(frame) {
		return 0
	}
	version, layer := frame[at+1]>>3&0x03, frame[at+1]>>1&0x03
	hertzRow, ok := mp3Hertz[version], version != 1
	rateIndex, hertzIndex := frame[at+2]>>4, frame[at+2]>>2&0x03
	if !ok || layer != 1 || hertzIndex == 3 {
		return 0
	}
	hertz := hertzRow[hertzIndex]
	kbps, samples := mp3Rates1[rateIndex], 1152
	if version != 3 {
		kbps, samples = mp3Rates2[rateIndex], 576
	}
	for _, mark := range []string{"Xing", "Info"} {
		if found := bytes.Index(frame[at:], []byte(mark)); found >= 0 && at+found+12 <= len(frame) {
			flags := binary.BigEndian.Uint32(frame[at+found+4:])
			if flags&1 != 0 {
				return float64(binary.BigEndian.Uint32(frame[at+found+8:])) * float64(samples) / float64(hertz)
			}
		}
	}
	if found := bytes.Index(frame[at:], []byte("VBRI")); found >= 0 && at+found+18 <= len(frame) {
		return float64(binary.BigEndian.Uint32(frame[at+found+14:])) * float64(samples) / float64(hertz)
	}
	if kbps == 0 {
		return 0
	}
	return float64(size-start-int64(at)) * 8 / float64(kbps*1000)
}
