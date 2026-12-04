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
	"time"

	"golang.org/x/text/encoding/htmlindex"

	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How deep the parts of a mail are read into each other
const maxDepth = 8

// A mail as the mailbox reads it
type letter struct {
	// Who wrote it, with the name the address came with, and how many senders its headers name
	from    mail.Address
	senders int
	// What it is about, its own id, the ids of the mails it answers and the one it answers directly
	subject, id, references, answers string
	date                             time.Time
	// Its text, plain where the mail has such a part, otherwise what its HTML says
	text string
	// Files it carries, each with its bytes
	files []attached
	// A program sent it rather than a person, so it is no message to answer
	automated bool
	// What the servers it passed through found of its sender, that of the server it reached last first
	results []string
}

type attached struct {
	name, kind string
	data       []byte
}

// Reads the headers of a mail the way they were written in, whatever alphabet they are in
var words = &mime.WordDecoder{CharsetReader: charset}

// A reader of text in the alphabet named, as UTF-8
func charset(name string, input io.Reader) (io.Reader, error) {
	encoding, err := htmlindex.Get(name)
	if err != nil {
		return input, nil
	}
	return encoding.NewDecoder().Reader(input), nil
}

// A header as its words read
func decoded(header string) string {
	if out, err := words.DecodeHeader(header); err == nil {
		return out
	}
	return header
}

// Parts of the addresses programs send mail from, which no person writes from
var programs = []string{"noreply", "no-reply", "no_reply", "donotreply", "do-not-reply", "mailer-daemon", "postmaster", "bounce",
	"notifications@", "automated@", "auto-confirm", "auto-reply", "automailer"}

// Whether a program sent the mail, as its sender's address or the headers that mail sent to many people carries say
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

// Reads a mail apart: who it is from, what it is about, its text and the files it carries. Its headers alone are read as far as they go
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
		return nil, fmt.Errorf("the mail names nobody it is from: %w", err)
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

// Tags of a mail's HTML, the blocks whose text is no text of the mail, and the tags that end a line
var (
	hidden   = regexp.MustCompile(`(?is)<(script|style|head)\b.*?</(script|style|head)>`)
	breaking = regexp.MustCompile(`(?i)<(br|/p|/div|/tr|/li|/h[1-6])\b[^>]*>`)
	tags     = regexp.MustCompile(`(?s)<[^>]*>`)
	blanks   = regexp.MustCompile(`\n[ \t]*\n[ \t\n]*`)
)

// What a mail's HTML says, as text
func unmarked(markup string) string {
	text := hidden.ReplaceAllString(markup, "")
	text = breaking.ReplaceAllString(text, "\n")
	text = html.UnescapeString(tags.ReplaceAllString(text, ""))
	return strings.TrimSpace(blanks.ReplaceAllString(text, "\n\n"))
}

// Reads one part of a mail and the parts inside it: text is gathered, plain apart from HTML, and anything named as a file is kept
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
	// The mail is in memory whole, so a part decodes to no more than the mail holds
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
	// Mail ends its lines the way the network does, which is no part of what was written
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	switch kind {
	case "text/plain":
		*plain = append(*plain, text)
	case "text/html":
		*marked = append(*marked, unmarked(text))
	}
}

// A reader that leaves out the line ends base64 is wrapped with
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

// A subject as an answer carries it: the subject answered with Re: before it, once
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

// What a file carries as a line of a header takes it
func headerWord(text string) string {
	return mime.QEncoding.Encode("utf-8", text)
}

// Markdown as the HTML of a mail: the tags of markup.HTML, and a line of small type in the small type of HTML
var mailed = func() markup.Dialect {
	d := markup.HTML
	d.Small = func(text string) string { return "<small>" + text + "</small>" }
	return d
}()

// Writes a mail: the answer's Markdown as plain text and as HTML for the programs that show it, then each file, with the headers that
// tie it to the mail it answers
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
	page := `<div style="white-space: pre-wrap; font-family: sans-serif">` + markup.Render(markdown, mailed) + `</div>`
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

// What a line of a server's findings says of a sender: the kind of check with its verdict, and the parts of the mail a check names the
// domain of, the rest of the line's words matched so that no such name is found inside another word
var (
	method   = regexp.MustCompile(`(?i)^\s*(dmarc|dkim|spf)\s*=\s*([a-z]+)`)
	property = regexp.MustCompile(`(?i)(header\.from|header\.d|smtp\.mailfrom|smtp\.from|envelope-from)\s*=\s*((?:"(?:[^"\\]|\\.)*"|[^\s";])+)` +
		`|(?:"(?:[^"\\]|\\.)*"|[^\s"])+`)
)

// One check a server made of a sender: its verdict, and the parts of the mail it names with their values
type finding struct {
	verdict string
	props   [][2]string
}

// Whether the server the mail arrived at, the one of the name given, confirmed its sender, and why not when it did not. The topmost
// Authentication-Results line is that server's, as each server adds its line above those of the servers before it, and it must say
// that DMARC passed for the sender's domain, or that SPF or DKIM passed for a domain of one family with it
func confirmed(results []string, sender, server string) (bool, string) {
	domain := domainOf(sender)
	switch {
	case domain == "":
		return false, "the sender's address has no domain"
	case len(results) == 0:
		return false, "it has no authentication results for the sender"
	case server == "":
		return false, "no mail server is named whose findings are trusted"
	}
	parts, ok := clauses(strings.Join(strings.Fields(results[0]), " "))
	if !ok {
		return false, "the server's authentication results are malformed"
	}
	if named := strings.Fields(parts[0]); len(named) == 0 || strings.ToLower(named[0]) != server {
		return false, "the first authentication results come from a different server"
	}
	found := map[string][]finding{}
	for _, part := range parts[1:] {
		if m := method.FindStringSubmatch(part); m != nil {
			kind := strings.ToLower(m[1])
			found[kind] = append(found[kind], finding{verdict: strings.ToLower(m[2]), props: props(part)})
		}
	}
	// Whether the domains the finding names under the names given are of one family with the sender's, and it names one where it must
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
		return false, "the server gave more than one DMARC verdict"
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
	return false, "the server did not confirm the sender: " + strs.Head(results[0], 120)
}

// The parts of a line of findings, split at the semicolons outside quotes and comments, each comment become a space. false for a line
// whose quotes or comments do not close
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

// The parts of the mail one finding names, each name in lower case with its value out of its quotes
func props(part string) [][2]string {
	var out [][2]string
	for _, m := range property.FindAllStringSubmatch(part, -1) {
		if m[1] != "" {
			out = append(out, [2]string{strings.ToLower(m[1]), strings.Trim(m[2], `"`)})
		}
	}
	return out
}

// The domain of an address in lower case
func domainOf(address string) string {
	if at := strings.LastIndex(address, "@"); at >= 0 {
		address = address[at+1:]
	}
	return strings.ToLower(strings.TrimSpace(address))
}

// Whether two domains are of one family: the same, or one under the other
func alike(a, b string) bool {
	a = strings.TrimRight(strings.ToLower(strings.TrimSpace(a)), ".")
	b = strings.TrimRight(strings.ToLower(strings.TrimSpace(b)), ".")
	return a != "" && b != "" && (a == b || strings.HasSuffix(a, "."+b) || strings.HasSuffix(b, "."+a))
}

// Kind of file an attachment is, for the host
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
