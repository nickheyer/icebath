package gateway

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/encoding/htmlindex"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum MIME multipart nesting depth when parsing emails.
const maxDepth = 8

// letter holds parsed headers, body text, and attachments for an email.
type letter struct {
	// Parsed From address and count of From header occurrences.
	from    mail.Address
	senders int
	// Threading and subject metadata.
	subject, id, references, answers string
	date                             time.Time
	// Extracted body text (plain text preferred over stripped HTML).
	text string
	// Decoded non-body attachments.
	files []attached
	// True for automated, mailing-list, or no-reply senders.
	automated bool
	// Authentication-Results header values, most recent hop first.
	results []string
}

type attached struct {
	name, kind string
	data       []byte
}

// Decodes RFC 2047 encoded-words in email headers.
var words = &mime.WordDecoder{CharsetReader: charset}

// charset wraps input with a decoder to UTF-8 for the named MIME character set.
func charset(name string, input io.Reader) (io.Reader, error) {
	encoding, err := htmlindex.Get(name)
	if err != nil {
		return input, nil
	}
	return encoding.NewDecoder().Reader(input), nil
}

// decoded decodes RFC 2047 encoded words in header, falling back to the raw string.
func decoded(header string) string {
	if out, err := words.DecodeHeader(header); err == nil {
		return out
	}
	return header
}

// Address substrings identifying automated or no-reply senders.
var programs = []string{"noreply", "no-reply", "no_reply", "donotreply", "do-not-reply", "mailer-daemon", "postmaster", "bounce",
	"notifications@", "automated@", "auto-confirm", "auto-reply", "automailer"}

// automated reports whether sender or mailing headers indicate an automated or bulk message.
func automated(sender string, header mail.Header) bool {
	for _, part := range programs {
		if strings.Contains(sender, part) {
			return true
		}
	}
	submitted := strings.ToLower(strings.TrimSpace(header.Get("Auto-Submitted")))
	precedence := strings.ToLower(strings.TrimSpace(header.Get("Precedence")))
	return submitted != "" && submitted != "no" || precedence == "bulk" || precedence == "list" || precedence == "junk" ||
		header.Get("X-Auto-Response-Suppress") != "" || header.Get("List-Id") != "" || header.Get("List-Unsubscribe") != ""
}

// parse decodes a raw RFC 5322 email (or header-only slice) into a letter.
func parse(raw []byte) (*letter, error) {
	message, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	header := message.Header
	l := &letter{subject: decoded(header.Get("Subject")), id: strings.TrimSpace(header.Get("Message-ID")),
		references: strings.TrimSpace(header.Get("References")), answers: strings.TrimSpace(header.Get("In-Reply-To")),
		senders: len(header["From"]), results: header["Authentication-Results"]}
	if from, err := (&mail.AddressParser{WordDecoder: words}).Parse(header.Get("From")); err == nil {
		l.from = *from
	} else {
		return nil, fmt.Errorf("missing valid From address: %w", err)
	}
	l.date, _ = header.Date()
	l.automated = automated(strings.ToLower(l.from.Address), header)
	var plain, marked []string
	l.walk(textproto.MIMEHeader(header), message.Body, 0, &plain, &marked)
	l.text = strings.TrimSpace(strings.Join(plain, "\n\n"))
	if l.text == "" {
		l.text = strings.TrimSpace(strings.Join(marked, "\n\n"))
	}
	return l, nil
}

// Regexes for converting HTML email bodies to plain text.
var (
	hidden   = lazyRegexp(`(?is)<(script|style|head)\b.*?</(script|style|head)>`)
	breaking = lazyRegexp(`(?i)<(br|/p|/div|/tr|/li|/h[1-6])\b[^>]*>`)
	tags     = lazyRegexp(`(?s)<[^>]*>`)
	blanks   = lazyRegexp(`\n[ \t]*\n[ \t\n]*`)
)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// unmarked strips HTML tags and script/style/head blocks into plain text.
func unmarked(markup string) string {
	text := hidden().ReplaceAllString(markup, "")
	text = breaking().ReplaceAllString(text, "\n")
	text = html.UnescapeString(tags().ReplaceAllString(text, ""))
	return strings.TrimSpace(blanks().ReplaceAllString(text, "\n\n"))
}

// walk recursively traverses MIME parts, collecting text/plain, text/html, and attachments.
func (l *letter) walk(header textproto.MIMEHeader, body io.Reader, depth int, plain, marked *[]string) {
	kind, params, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil {
		kind, params = "text/plain", map[string]string{}
	}
	if strings.HasPrefix(kind, "multipart/") && depth < maxDepth {
		parts := multipart.NewReader(body, params["boundary"])
		for {
			part, err := parts.NextRawPart()
			if err != nil {
				return
			}
			l.walk(part.Header, part, depth+1, plain, marked)
		}
	}
	switch strings.ToLower(header.Get("Content-Transfer-Encoding")) {
	case "base64":
		body = base64.NewDecoder(base64.StdEncoding, newlineless{body})
	case "quoted-printable":
		body = quotedprintable.NewReader(body)
	}
	// Entire email is already buffered in memory, so reading the part is bounded.
	data, err := io.ReadAll(body)
	if err != nil && len(data) == 0 {
		return
	}
	disposition, named, _ := mime.ParseMediaType(header.Get("Content-Disposition"))
	name := decoded(strs.Filled(named["filename"], params["name"]))
	if disposition == "attachment" || name != "" && !strings.HasPrefix(kind, "text/") || !strings.HasPrefix(kind, "text/") && depth > 0 {
		if name == "" {
			if endings, _ := mime.ExtensionsByType(kind); len(endings) > 0 {
				name = "file" + endings[0]
			} else {
				name = "file"
			}
		}
		l.files = append(l.files, attached{name: filepath.Base(name), kind: kind, data: data})
		return
	}
	if reader, err := charset(params["charset"], bytes.NewReader(data)); err == nil && params["charset"] != "" {
		if converted, err := io.ReadAll(reader); err == nil {
			data = converted
		}
	}
	// Normalize CRLF network line endings to LF.
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	switch kind {
	case "text/plain":
		*plain = append(*plain, text)
	case "text/html":
		*marked = append(*marked, unmarked(text))
	}
}

// newlineless strips CR and LF bytes from a base64 stream before decoding.
type newlineless struct{ io.Reader }

func (n newlineless) Read(p []byte) (int, error) {
	count, err := n.Reader.Read(p)
	kept := 0
	for _, b := range p[:count] {
		if b != '\r' && b != '\n' {
			p[kept] = b
			kept++
		}
	}
	if kept == 0 && count > 0 && err == nil {
		return n.Read(p)
	}
	return kept, err
}

// answering prepends "Re: " to subject if not already present.
func answering(subject string) string {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return "Re: your message"
	}
	if strings.HasPrefix(strings.ToLower(subject), "re:") {
		return subject
	}
	return "Re: " + subject
}

// headerWord RFC 2047 Q-encodes text for email headers.
func headerWord(text string) string {
	return mime.QEncoding.Encode("utf-8", text)
}

// mailed returns the HTML Markdown dialect with <small> tags for subtext.
var mailed = sync.OnceValue(func() markup.Dialect {
	d := markup.HTML
	d.Small = func(text string) string { return "<small>" + text + "</small>" }
	return d
})

// compose builds an RFC 5322 multipart email with plain text, HTML, optional attachments, and threading headers.
func compose(from mail.Address, to, subject, markdown, id, answers, references string, files []attached, at time.Time) []byte {
	var out bytes.Buffer
	header := func(name, value string) {
		if value != "" {
			fmt.Fprintf(&out, "%s: %s\r\n", name, value)
		}
	}
	header("From", from.String())
	header("To", to)
	header("Subject", headerWord(subject))
	header("Date", at.Format(time.RFC1123Z))
	header("Message-ID", id)
	header("In-Reply-To", answers)
	header("References", strings.TrimSpace(references+" "+answers))
	header("Auto-Submitted", "auto-replied")
	header("MIME-Version", "1.0")
	text := markup.Render(markdown, markup.Plain)
	page := `<div style="white-space: pre-wrap; font-family: sans-serif">` + markup.Render(markdown, mailed()) + `</div>`
	alternatives := func(w *multipart.Writer) {
		for _, part := range []struct{ kind, body string }{{"text/plain", text}, {"text/html", page}} {
			head := textproto.MIMEHeader{"Content-Type": {part.kind + "; charset=utf-8"}, "Content-Transfer-Encoding": {"quoted-printable"}}
			body, _ := w.CreatePart(head)
			encoder := quotedprintable.NewWriter(body)
			encoder.Write([]byte(strings.ReplaceAll(part.body, "\n", "\r\n")))
			encoder.Close()
		}
	}
	if len(files) == 0 {
		w := multipart.NewWriter(&out)
		header("Content-Type", `multipart/alternative; boundary="`+w.Boundary()+`"`)
		out.WriteString("\r\n")
		alternatives(w)
		w.Close()
		return out.Bytes()
	}
	w := multipart.NewWriter(&out)
	header("Content-Type", `multipart/mixed; boundary="`+w.Boundary()+`"`)
	out.WriteString("\r\n")
	var inner bytes.Buffer
	both := multipart.NewWriter(&inner)
	alternatives(both)
	both.Close()
	texts, _ := w.CreatePart(textproto.MIMEHeader{"Content-Type": {`multipart/alternative; boundary="` + both.Boundary() + `"`}})
	texts.Write(inner.Bytes())
	for _, file := range files {
		head := textproto.MIMEHeader{"Content-Type": {strs.Filled(file.kind, "application/octet-stream")},
			"Content-Transfer-Encoding": {"base64"},
			"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": file.name})}}
		part, _ := w.CreatePart(head)
		encoded := base64.StdEncoding.EncodeToString(file.data)
		for len(encoded) > 76 {
			part.Write([]byte(encoded[:76] + "\r\n"))
			encoded = encoded[76:]
		}
		part.Write([]byte(encoded + "\r\n"))
	}
	w.Close()
	return out.Bytes()
}

// Regexes for parsing Authentication-Results mechanisms and domain-bearing properties.
var (
	method   = lazyRegexp(`(?i)^\s*(dmarc|dkim|spf)\s*=\s*([a-z]+)`)
	property = lazyRegexp(`(?i)(header\.from|header\.d|smtp\.mailfrom|smtp\.from|envelope-from)\s*=\s*((?:"(?:[^"\\]|\\.)*"|[^\s";])+)` +
		`|(?:"(?:[^"\\]|\\.)*"|[^\s"])+`)
)

// finding represents one DMARC, DKIM, or SPF result from an Authentication-Results header.
type finding struct {
	verdict string
	props   [][2]string
}

// confirmed checks whether the topmost Authentication-Results header from server authenticates sender's domain
// via passing DMARC, SPF, or DKIM alignment.
func confirmed(results []string, sender, server string) (bool, string) {
	domain := domainOf(sender)
	switch {
	case domain == "":
		return false, "sender address has no domain"
	case len(results) == 0:
		return false, "no Authentication-Results header found"
	case server == "":
		return false, "no trusted Mail server ID configured"
	}
	parts, ok := clauses(strings.Join(strings.Fields(results[0]), " "))
	if !ok {
		return false, "malformed Authentication-Results header"
	}
	if named := strings.Fields(parts[0]); len(named) == 0 || strings.ToLower(named[0]) != server {
		return false, "top Authentication-Results header is from an untrusted server"
	}
	found := map[string][]finding{}
	mechanism := method()
	for _, part := range parts[1:] {
		if m := mechanism.FindStringSubmatch(part); m != nil {
			kind := strings.ToLower(m[1])
			found[kind] = append(found[kind], finding{verdict: strings.ToLower(m[2]), props: props(part)})
		}
	}
	// aligned reports whether all specified domain properties align with the sender's domain.
	aligned := func(f finding, required bool, names ...string) bool {
		named := false
		for _, prop := range f.props {
			if !slices.Contains(names, prop[0]) {
				continue
			}
			named = true
			if !alike(domainOf(prop[1]), domain) {
				return false
			}
		}
		return named || !required
	}
	if len(found["dmarc"]) > 1 {
		return false, "multiple DMARC verdicts in Authentication-Results"
	}
	for _, f := range found["dmarc"] {
		if f.verdict == "pass" && aligned(f, false, "header.from") {
			return true, ""
		}
	}
	if spf := found["spf"]; len(spf) == 1 && spf[0].verdict == "pass" && aligned(spf[0], true, "smtp.mailfrom", "smtp.from", "envelope-from") {
		return true, ""
	}
	for _, f := range found["dkim"] {
		name := "header.from"
		if slices.ContainsFunc(f.props, func(prop [2]string) bool { return prop[0] == "header.d" }) {
			name = "header.d"
		}
		if f.verdict == "pass" && aligned(f, true, name) {
			return true, ""
		}
	}
	return false, "sender authentication failed: " + strs.Head(results[0], 120)
}

// clauses splits an Authentication-Results header on unquoted semicolons outside RFC 5322 comments, returning false on unclosed syntax.
func clauses(text string) ([]string, bool) {
	runes := []rune(text)
	var out []string
	var current []rune
	depth, quoting := 0, false
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		if c == '\\' && (quoting || depth > 0) {
			if quoting {
				current = append(current, runes[i:min(i+2, len(runes))]...)
			}
			i++
			continue
		}
		switch {
		case quoting:
			quoting = c != '"'
			current = append(current, c)
		case depth > 0:
			if c == '(' {
				depth++
			} else if c == ')' {
				depth--
			}
			if depth == 0 {
				current = append(current, ' ')
			}
		case c == '(':
			depth = 1
		case c == '"':
			quoting = true
			current = append(current, c)
		case c == ')':
			return nil, false
		case c == ';':
			out = append(out, string(current))
			current = nil
		default:
			current = append(current, c)
		}
	}
	if quoting || depth > 0 {
		return nil, false
	}
	return append(out, string(current)), true
}

// props extracts lowercase key/value property pairs from an Authentication-Results clause.
func props(part string) [][2]string {
	var out [][2]string
	for _, m := range property().FindAllStringSubmatch(part, -1) {
		if m[1] != "" {
			out = append(out, [2]string{strings.ToLower(m[1]), strings.Trim(m[2], `"`)})
		}
	}
	return out
}

// domainOf returns the lowercased domain portion of an email address.
func domainOf(address string) string {
	if at := strings.LastIndex(address, "@"); at >= 0 {
		address = address[at+1:]
	}
	return strings.ToLower(strings.TrimSpace(address))
}

// alike reports whether two domains are equal or share an organizational suffix/prefix relationship.
func alike(a, b string) bool {
	a = strings.TrimRight(strings.ToLower(strings.TrimSpace(a)), ".")
	b = strings.TrimRight(strings.ToLower(strings.TrimSpace(b)), ".")
	return a != "" && b != "" && (a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a))
}

// fileKind maps an attachment filename or MIME type to a gateway file kind.
func fileKind(file attached) string {
	kind := gateway.KindOf(file.name)
	if kind != gateway.Document {
		return kind
	}
	switch family, _, _ := strings.Cut(file.kind, "/"); family {
	case "image":
		return gateway.Image
	case "audio":
		return gateway.Audio
	case "video":
		return gateway.Video
	}
	return gateway.Document
}
