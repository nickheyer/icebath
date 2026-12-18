package gateway

import (
	"net/url"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// pictureTag matches a markdown image whose target is a web address, and htmlPicture an HTML img tag with one. A tag whose address
// names an image is sent as an attachment instead of shown as text.
var (
	pictureTag  = lazyRegexp(`!\[([^\]]*)\]\((https?://[^\s)]+)\)`)
	htmlPicture = lazyRegexp(`<img\s+src=["']?(https?://[^\s"'<>]+)["']?\s*/?>\s*(?:</img>)?`)
)

// imageMarks are the image extensions whose presence anywhere in a web address (its path or its query) shows it names an image.
var imageMarks = []string{".png", ".jpg", ".jpeg", ".gif", ".webp"}

// picturable reports whether the address of an image tag names an image to send as an attachment. An HTML img tag always does, and a
// markdown image only when its address looks like an image, so a markdown badge or page link stays as written.
func picturable(address string, html bool) bool {
	if html {
		return true
	}
	lower := strings.ToLower(address)
	return slices.ContainsFunc(imageMarks, func(mark string) bool { return strings.Contains(lower, mark) })
}

// taggedImage returns the attachment an image tag's address sends: an animation for a GIF, otherwise an image.
func taggedImage(address string) File {
	name := address
	if parsed, err := url.Parse(address); err == nil {
		name = path.Base(parsed.Path)
	}
	kind := KindOf(name)
	if kind != Animation {
		kind = Image
	}
	return File{Kind: kind, Name: name, URL: address}
}

// pictures returns markdown without the image tags whose address names an image, and those images as attachments in the order the
// tags appear. Other image tags stay as written.
func pictures(markdown string) (string, []File) {
	if !strings.Contains(markdown, "![") && !strings.Contains(markdown, "<img") {
		return markdown, nil
	}
	var files []File
	take := func(pattern *regexp.Regexp, group int, html bool) {
		markdown = pattern.ReplaceAllStringFunc(markdown, func(tag string) string {
			address := pattern.FindStringSubmatch(tag)[group]
			if !picturable(address, html) {
				return tag
			}
			files = append(files, taggedImage(address))
			return ""
		})
	}
	take(pictureTag(), 2, false)
	take(htmlPicture(), 1, true)
	return markdown, files
}

// pictureBreaks matches up to two line breaks, which go with an image tag hidden from a streamed frame.
var pictureBreaks = lazyRegexp(`^(?:\r?\n){0,2}`)

// unpictured hides from a streamed frame the image tags pictures sends as attachments, each with up to two line breaks after it, and
// trims nothing else, so text already shown before a tag is never rewritten and each frame stays a prefix of the next.
func unpictured(markdown string) string {
	if !strings.Contains(markdown, "![") && !strings.Contains(markdown, "<img") {
		return markdown
	}
	breaks := pictureBreaks()
	for _, each := range []struct {
		pattern *regexp.Regexp
		group   int
		html    bool
	}{{pictureTag(), 2, false}, {htmlPicture(), 1, true}} {
		var out strings.Builder
		rest := markdown
		for {
			at := each.pattern.FindStringSubmatchIndex(rest)
			if at == nil {
				out.WriteString(rest)
				break
			}
			out.WriteString(rest[:at[0]])
			if !picturable(rest[at[2*each.group]:at[2*each.group+1]], each.html) {
				out.WriteString(rest[at[0]:at[1]])
				rest = rest[at[1]:]
				continue
			}
			rest = rest[at[1]:]
			rest = rest[len(breaks.FindString(rest)):]
		}
		markdown = out.String()
	}
	return markdown
}

// Streamed text still becoming an image tag: an open markdown image ("![alt", "![alt](https://ho") or the start of an HTML img tag
// or its closing tag. The alt text may span lines; an address with white space in it has left the tag's grammar.
var (
	openPicture = lazyRegexp(`!\[[^\]]*(?:\](?:\([^)\s]*)?)?\z`)
	openHTML    = lazyRegexp(`<(?:i(?:m(?:g(?:\s+(?:s(?:r(?:c(?:=["']?[^\s"'<>]*["']?\s*/?)?)?)?)?)?)?)?)?\z|</(?:i(?:m(?:g)?)?)?\z`)
	// openFlag is the start of a reply directive such as "[[as_doc" at the end of a line.
	openFlag = lazyRegexp(`\[\[?[A-Za-z_]*\]?\z`)
	// openMedia is a word at the end of a line that may still grow into a MEDIA: directive, with up to three quote or emphasis marks
	// before it.
	openMedia = lazyRegexp("M(?:E(?:D(?:I(?:A)?)?)?)?\\z")
)

// heldBack returns where a directive or image tag that is still being typed at the end of streamed text begins, or len(text) when
// none is. The text before it is safe to show: the tag itself is either sent as an attachment once complete or shown whole, so a frame
// never shows part of a tag that a later frame takes back. Directives live on one line; an image tag may span several.
func heldBack(text string) int {
	end := len(text)
	if at := openPicture().FindStringIndex(text); at != nil {
		end = min(end, at[0])
	}
	if at := openHTML().FindStringIndex(text); at != nil {
		end = min(end, at[0])
	}
	// A lone "!" may open an image tag, unless it ends a word or a sentence the way prose ends one ("world!").
	if strings.HasSuffix(text, "!") {
		before, _ := utf8.DecodeLastRuneInString(text[:len(text)-1])
		if len(text) == 1 || !(unicode.IsLetter(before) || unicode.IsNumber(before) || strings.ContainsRune(")]\"'”’!?.*_~`", before)) {
			end = min(end, len(text)-1)
		}
	}
	start := strings.LastIndexByte(text, '\n') + 1
	line := text[start:]
	if at := openFlag().FindStringIndex(line); at != nil {
		if flag := line[at[0]:]; strings.HasPrefix(asVoice, flag) || strings.HasPrefix(asDocument, flag) {
			end = min(end, start+at[0])
		}
	}
	if at := mediaOpen(line); at >= 0 {
		end = min(end, start+at)
	}
	return end
}

// mediaOpen returns where a MEDIA: directive that is still being typed on line begins, or -1. A directive is complete once its path is
// closed by its quote or, unquoted, followed by white space; until then the path may still change.
func mediaOpen(line string) int {
	if at := openMedia().FindStringIndex(line); at != nil {
		// Up to three quote or emphasis marks may open the directive. "MEDIA" glued to an ASCII letter or digit is part of a word, never a
		// directive, while one after other text ("图片：MED") may still be one, since a directive needs nothing before it.
		first := at[0]
		for first > 0 && at[0]-first < 3 && strings.ContainsRune("`\"'*_", rune(line[first-1])) {
			first--
		}
		for start := first; start <= at[0]; start++ {
			if start == 0 || !asciiWord(line[start-1]) {
				return start
			}
		}
	}
	at := strings.LastIndex(line, "MEDIA:")
	if at < 0 {
		return -1
	}
	start := at
	if at > 0 && strings.ContainsRune("`\"'", rune(line[at-1])) {
		start = at - 1
	}
	rest := strings.TrimLeft(line[at+len("MEDIA:"):], " \t")
	switch {
	case rest == "":
		return start
	case strings.ContainsRune("`\"'", rune(rest[0])):
		if !strings.ContainsRune(rest[1:], rune(rest[0])) {
			return start
		}
	case !strings.ContainsFunc(rest, unicode.IsSpace):
		return start
	}
	return -1
}

// asciiWord reports whether b is an ASCII letter or digit.
func asciiWord(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' || '0' <= b && b <= '9'
}
