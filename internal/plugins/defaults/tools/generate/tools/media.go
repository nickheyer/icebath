package tools

import (
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/generation"
	"github.com/lotekrelay/icebath/v2/pkg/pictures"
)

// described adds to envelope what a client needs to size and fetch the file a generation saved on the server's computer: file, its
// path, which ToolService.Saved reads in full; mime_type, read from its first bytes; bytes, its size; and width and height in pixels,
// upright, when the file says them. A result that is only an address elsewhere names no file and gets none of them.
func described(envelope map[string]any, media string) {
	if !filepath.IsAbs(media) {
		return
	}
	f, err := os.Open(media)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	head := make([]byte, 512)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return
	}
	head = head[:n]
	mime := generation.Sniff(head)
	if mime == "" {
		mime = http.DetectContentType(head)
	}
	envelope["file"], envelope["mime_type"], envelope["bytes"] = media, mime, info.Size()
	var width, height int
	switch {
	case strings.HasPrefix(mime, "image/") && info.Size() <= maxSource:
		data, err := os.ReadFile(media)
		if err != nil {
			return
		}
		width, height, err = pictures.Dimensions(data)
		if errors.Is(err, pictures.ErrTooBig) {
			_, width, height, err = pictures.Probe(data)
		}
		if err != nil {
			return
		}
	case strings.HasPrefix(mime, "video/"):
		width, height = videoSize(f, info.Size())
	}
	if width > 0 && height > 0 {
		envelope["width"], envelope["height"] = width, height
	}
}

// videoSize reads the width and height of the first video track of an MP4 or QuickTime file of size bytes from its track headers,
// without reading the media data, or returns zeros when the file holds no such track.
func videoSize(r io.ReadSeeker, size int64) (int, int) {
	width, height, _ := trackSize(r, 0, size, 0)
	return width, height
}

// trackSize walks the boxes between start and end, into the movie and its tracks, and returns the size the first track header with
// one gives.
func trackSize(r io.ReadSeeker, start, end int64, depth int) (int, int, bool) {
	for at := start; at+8 <= end; {
		var head [16]byte
		if _, err := r.Seek(at, io.SeekStart); err != nil {
			return 0, 0, false
		}
		if _, err := io.ReadFull(r, head[:8]); err != nil {
			return 0, 0, false
		}
		length, kind, body := int64(binary.BigEndian.Uint32(head[:4])), string(head[4:8]), at+8
		switch length {
		case 0:
			length = end - at
		case 1:
			if _, err := io.ReadFull(r, head[8:16]); err != nil {
				return 0, 0, false
			}
			length, body = int64(binary.BigEndian.Uint64(head[8:16])), at+16
		}
		if length < body-at || length > end-at {
			return 0, 0, false
		}
		switch kind {
		case "moov", "trak":
			if depth < 2 {
				if width, height, ok := trackSize(r, body, at+length, depth+1); ok {
					return width, height, true
				}
			}
		case "tkhd":
			if width, height, ok := trackHeader(r, body, at+length); ok {
				return width, height, true
			}
		}
		at += length
	}
	return 0, 0, false
}

// trackHeader reads the width and height a track header box between start and end holds, as 16.16 fixed-point numbers at the end of
// the box, and reports whether both are above zero, which they are only for a video track.
func trackHeader(r io.ReadSeeker, start, end int64) (int, int, bool) {
	var version [1]byte
	if _, err := r.Seek(start, io.SeekStart); err != nil {
		return 0, 0, false
	}
	if _, err := io.ReadFull(r, version[:]); err != nil {
		return 0, 0, false
	}
	at := start + 76
	if version[0] == 1 {
		at = start + 88
	}
	if at+8 > end {
		return 0, 0, false
	}
	var size [8]byte
	if _, err := r.Seek(at, io.SeekStart); err != nil {
		return 0, 0, false
	}
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return 0, 0, false
	}
	width, height := int(binary.BigEndian.Uint32(size[:4])>>16), int(binary.BigEndian.Uint32(size[4:])>>16)
	return width, height, width > 0 && height > 0
}
