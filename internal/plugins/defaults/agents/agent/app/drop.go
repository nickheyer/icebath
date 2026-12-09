package app

import (
	"regexp"
	"strings"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// quoteMarks lists the marks that can quote a reference value, in the order that referenceTo tries them
const quoteMarks = "`\"'"

// lineRange matches a line range at the end of a bare reference value. @file reads that range as the lines to attach, not as part of the
// path
var lineRange = regexp.MustCompile(`:[0-9]+(-[0-9]+)?$`)

// referenceTo returns the @ reference that attaches the file, or the folder listing, at a path dropped on the terminal, in the form that
// the turn reads for @file and @folder when the message is sent. The path stays bare when it has no space, no quote mark and no line
// range, and does not end in punctuation that a sentence could put after a value, such as a period, a comma or a closing bracket.
// A path that does not qualify goes between the first quote mark that it does not contain, and when it contains every quote mark, a
// backslash escapes each space. It returns an empty string when the path is empty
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

// images adds the images that a user's message gave the model, under the message after the reference attachments: each drawn as a picture,
// otherwise a line a block apart with their count where no picture is drawn, such as with Images off or in the plain style.
func (d *drawer) images(message *sessionsv1.Message) {
	if n := len(message.GetMedia()); n > 0 && !d.media(message) {
		d.gap()
		d.text("", "Attached "+strs.Count(n, "image"), d.dim)
	}
}

// mediaOf returns the image attachments from the prompt line as session media for the message to the model. It skips attachments that are
// not images or have no data
func mediaOf(files []cards.Attachment) []*sessionsv1.Media {
	var out []*sessionsv1.Media
	for _, file := range files {
		if strings.HasPrefix(file.MediaType, "image/") && len(file.Data) > 0 {
			out = append(out, &sessionsv1.Media{MimeType: file.MediaType, Data: file.Data})
		}
	}
	return out
}
