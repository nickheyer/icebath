package app

import (
	"regexp"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
)

// Marks a value of a reference may be quoted between, in the order one is picked
const quoteMarks = "`\"'"

// A line range at the end of a bare value of a reference, which @file reads as the lines to attach rather than as part of the path
var lineRange = regexp.MustCompile(`:[0-9]+(-[0-9]+)?$`)

// The @ reference that attaches the file, or the listing of the folder, at the path dropped on the terminal as the message is sent, as the
// turn reads @file and @folder: bare when the path holds no space, no quote mark, no line range and no end a sentence puts after a value,
// else between the first quote mark the path holds none of
func referenceTo(path string, folder bool) string {
	prefix := "@file:"
	if folder {
		prefix = "@folder:"
	}
	if path == "" {
		return ""
	}
	if !strings.ContainsAny(path, " \t\r\n"+quoteMarks) && !strings.ContainsAny(path[len(path)-1:], ",.;!?)]}") && !lineRange.MatchString(path) {
		return prefix + path
	}
	for _, mark := range quoteMarks {
		if !strings.ContainsRune(path, mark) {
			return prefix + string(mark) + path + string(mark)
		}
	}
	return prefix + strings.ReplaceAll(path, " ", `\ `)
}

// The images a message of the user handed the model, under it beside what its references attached: each drawn as a picture, otherwise a
// line saying how many where none is drawn, as with Images off or the plain style
func (d *drawer) images(message *sessionsv1.Message) {
	if n := len(message.GetMedia()); n > 0 && !d.media(message) {
		d.add(render.Truncate(render.Dim("  Attached "+strs.Count(n, "image"), d.look), d.w, d.look))
	}
}

// The images of the line sent from the prompt, as the message carries them to the model
func mediaOf(files []cards.Attachment) []*sessionsv1.Media {
	var out []*sessionsv1.Media
	for _, file := range files {
		if strings.HasPrefix(file.MediaType, "image/") && len(file.Data) > 0 {
			out = append(out, &sessionsv1.Media{MimeType: file.MediaType, Data: file.Data})
		}
	}
	return out
}
