package pictures

import (
	"encoding/base64"
	"strconv"
)

// itermLimit caps single-sequence iTerm2 inline images; larger images use MultipartFile.
const itermLimit = 1_048_576

// ITermInline encodes png as an iTerm2 File or MultipartFile inline sequence.
func ITermInline(png []byte, cols, rows int) []byte {
	args := "inline=1;size=" + strconv.Itoa(len(png)) + ";width=" + strconv.Itoa(cols) + ";height=" + strconv.Itoa(rows) +
		";preserveAspectRatio=0;doNotMoveCursor=1"
	enc := base64.StdEncoding
	n := enc.EncodedLen(len(png))
	if head := "\x1b]1337;File=" + args + ":"; len(head)+n+1 <= itermLimit {
		out := make([]byte, len(head)+n+1)
		copy(out, head)
		enc.Encode(out[len(head):], png)
		out[len(out)-1] = '\a'
		return out
	}
	const part = "\x1b]1337;FilePart="
	// Size chunks to aligned base64 quads within itermLimit.
	chunk := (itermLimit - len(part) - 1) / 4 * 3
	out := make([]byte, 0, n+len(args)+64+(len(png)/chunk+1)*(len(part)+1))
	out = append(out, "\x1b]1337;MultipartFile="+args+"\a"...)
	for off := 0; off < len(png); off += chunk {
		piece := png[off:min(off+chunk, len(png))]
		out = append(out, part...)
		at := len(out)
		out = out[:at+enc.EncodedLen(len(piece))]
		enc.Encode(out[at:], piece)
		out = append(out, '\a')
	}
	return append(out, "\x1b]1337;FileEnd\a"...)
}
