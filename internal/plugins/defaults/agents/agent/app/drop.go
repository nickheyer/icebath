package app

import (
	"regexp"
	"strings"
	"sync"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
)

// quoteMarks lists quoting delimiters tried in order by referenceTo.
const quoteMarks = "`\"'"

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// lineRange matches a trailing :line or :start-end suffix in a reference.
var lineRange = lazyRegexp(`:[0-9]+(-[0-9]+)?$`)

// referenceTo formats a file or folder path as an @file or @folder reference, quoting as needed.
func referenceTo(path string, folder bool) string {
	prefix := "@file:"
	if folder {
		prefix = "@folder:"
	}
	if path == "" {
		return ""
	}
	if !strings.ContainsAny(path, " \t\r\n"+quoteMarks) && !strings.ContainsAny(path[len(path)-1:], ",.;!?)]}") && !lineRange().MatchString(path) {
		return prefix + path
	}
	for _, mark := range quoteMarks {
		if !strings.ContainsRune(path, mark) {
			return prefix + string(mark) + path + string(mark)
		}
	}
	return prefix + strings.ReplaceAll(path, " ", `\ `)
}

// images renders image attachments on a user message, or a count line when graphical rendering is off.
func (d *drawer) images(message *sessionsv1.Message) {
	if n := len(message.GetMedia()); n > 0 && !d.media(message) {
		d.gap()
		d.text("", "Attached "+strs.Count(n, "image"), d.dim)
	}
}

// mediaOf converts image attachments with non-empty data into session media entries.
func mediaOf(files []cards.Attachment) []*sessionsv1.Media {
	var out []*sessionsv1.Media
	for _, file := range files {
		if strings.HasPrefix(file.MediaType, "image/") && len(file.Data) > 0 {
			out = append(out, &sessionsv1.Media{MimeType: file.MediaType, Data: file.Data})
		}
	}
	return out
}
