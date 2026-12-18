package images

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// MaxSVGPixels is the maximum declared SVG canvas area allowed before rasterization.
const MaxSVGPixels = 100_000_000

// svgPaintAttrs lists SVG presentation attributes that accept CSS url(...) references.
var svgPaintAttrs = sync.OnceValue(func() map[string]bool {
	return map[string]bool{
		"fill":             true,
		"stroke":           true,
		"filter":           true,
		"clip-path":        true,
		"mask":             true,
		"marker":           true,
		"marker-start":     true,
		"marker-mid":       true,
		"marker-end":       true,
		"cursor":           true,
		"background":       true,
		"background-image": true,
		"shape-inside":     true,
		"shape-subtract":   true,
		"color-profile":    true,
	}
})

// SafeSVG validates that data is a well-formed SVG free of DOCTYPE/entity declarations, scripts, XInclude, external references,
// disallowed CSS rules, and oversized declared canvases.
func SafeSVG(data []byte) error {
	_, err := InspectSVG(data)
	return err
}

// InspectSVG validates data like SafeSVG and reports whether the SVG declares its canvas size. An SVG that sets neither an absolute
// width and height nor a usable viewBox on its root leaves the canvas to the renderer, which sizes it to the drawing itself, so such
// an SVG must be drawn at a bounded size.
func InspectSVG(data []byte) (sized bool, err error) {
	decoder := xml.NewDecoder(bytes.NewReader(data))
	decoder.Strict = true
	decoder.Entity = map[string]string{}

	seenRoot := false
	styleDepth := 0
	var styleBuf strings.Builder
	var root svgRoot
	var sheets []string

	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return false, fmt.Errorf("invalid SVG XML: %w", err)
		}
		switch t := token.(type) {
		case xml.Directive:
			return false, errors.New("SVG DOCTYPE and entity declarations are not allowed.")
		case xml.ProcInst:
			if !strings.EqualFold(t.Target, "xml") {
				return false, fmt.Errorf("SVG processing instruction %q is not allowed.", t.Target)
			}
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if !seenRoot {
				seenRoot = true
				if local != "svg" {
					return false, fmt.Errorf("SVG root element must be <svg>, found <%s>.", t.Name.Local)
				}
				root = svgRootOf(t.Attr)
			}
			if local == "script" {
				return false, errors.New("SVG <script> elements are not allowed.")
			}
			if local == "include" || strings.EqualFold(t.Name.Space, "http://www.w3.org/2001/XInclude") || strings.EqualFold(t.Name.Space, "xi") {
				return false, errors.New("SVG XInclude elements are not allowed.")
			}
			for _, attr := range t.Attr {
				if err := checkSVGAttr(attr); err != nil {
					return false, err
				}
			}
			if local == "style" {
				if styleDepth == 0 {
					styleBuf.Reset()
				}
				styleDepth++
			}
		case xml.CharData:
			if styleDepth > 0 {
				styleBuf.Write(t)
			}
		case xml.EndElement:
			if strings.EqualFold(t.Name.Local, "style") && styleDepth > 0 {
				styleDepth--
				if styleDepth == 0 {
					sheet := styleBuf.String()
					if err := checkSVGCSS(sheet); err != nil {
						return false, err
					}
					sheets = append(sheets, sheet)
					styleBuf.Reset()
				}
			}
		}
	}
	if !seenRoot {
		return false, errors.New("SVG is missing a root element.")
	}
	return root.canvas(sheets)
}

func checkSVGAttr(attr xml.Attr) error {
	local := strings.ToLower(attr.Name.Local)
	switch {
	case local == "href" || local == "src":
		val := strings.TrimSpace(attr.Value)
		if val == "" || strings.HasPrefix(val, "#") || safeDataImage(val) {
			return nil
		}
		return fmt.Errorf("SVG %s attribute cannot reference external resource %q.", attr.Name.Local, val)
	case local == "style":
		return checkSVGCSS(attr.Value)
	case svgPaintAttrs()[local]:
		return checkSVGCSS(attr.Value)
	}
	return nil
}

// safeDataImage reports whether val is a data URI carrying a PNG, JPEG, GIF, or WebP raster image.
func safeDataImage(val string) bool {
	lower := strings.ToLower(strings.TrimSpace(val))
	for _, prefix := range []string{"data:image/png", "data:image/jpeg", "data:image/gif", "data:image/webp"} {
		if rest, ok := strings.CutPrefix(lower, prefix); ok && (strings.HasPrefix(rest, ";") || strings.HasPrefix(rest, ",")) {
			return true
		}
	}
	return false
}

// checkSVGCSS rejects @import rules, malformed url(...) tokens, and resource references targeting anything other than internal
// #fragments or raster data URIs. It reads raw as CSS tokens the way renderers do, so comments, escapes, strings, and unquoted url(...)
// bodies hide nothing; references are url(...) in both forms, src(...), and the image candidates of image-set(...) and image(...).
// The namespace URI of an @namespace rule names a vocabulary and is never fetched, so it is not judged.
func checkSVGCSS(raw string) error {
	// cssFrame is an open block or function: the token that closes it, whether the strings directly inside are image references, and
	// whether it is a url(...) or src(...) that may hold nothing but its quoted reference.
	type cssFrame struct {
		closer       cssKind
		images, sole bool
	}
	var frames []cssFrame
	namespace := false
	for _, tok := range cssTokens(raw) {
		var top cssFrame
		if len(frames) > 0 {
			top = frames[len(frames)-1]
		}
		quoted := tok.kind == cssString || tok.kind == cssBadString
		if top.sole && !quoted && tok.kind != cssWhitespace && tok.kind != cssCloseParen {
			return fmt.Errorf("SVG CSS url(...) and src(...) must hold a single quoted reference, found %q.", tok.raw)
		}
		switch tok.kind {
		case cssAtKeyword:
			switch strings.ToLower(tok.value) {
			case "import":
				return errors.New("SVG CSS @import rules are not allowed.")
			case "namespace":
				namespace = len(frames) == 0
			}
		case cssSemicolon:
			namespace = false
		case cssOpenCurly, cssOpenSquare, cssOpenParen, cssFunction:
			if tok.kind == cssOpenCurly {
				namespace = false
			}
			name, function := strings.ToLower(tok.value), tok.kind == cssFunction
			frames = append(frames, cssFrame{closer: cssCloser(tok.kind),
				images: function && (name == "image-set" || name == "-webkit-image-set" || name == "image"),
				sole:   function && (name == "url" || name == "src")})
		case cssCloseCurly, cssCloseSquare, cssCloseParen:
			if tok.kind == cssCloseCurly {
				namespace = false
			}
			if len(frames) > 0 && top.closer == tok.kind {
				frames = frames[:len(frames)-1]
			}
		case cssBadURL:
			return fmt.Errorf("SVG CSS contains a malformed url(...) reference %q.", strings.TrimSpace(tok.raw))
		case cssURL:
			if !namespace {
				if err := checkCSSRef(tok.value); err != nil {
					return err
				}
			}
		case cssString, cssBadString:
			if (top.images || top.sole) && !namespace {
				if err := checkCSSRef(tok.value); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// checkCSSRef rejects a CSS reference to anything other than an internal #fragment or a raster data URI.
func checkCSSRef(ref string) error {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "#") || safeDataImage(ref) {
		return nil
	}
	return fmt.Errorf("SVG CSS url(%q) cannot reference external resources.", ref)
}

// cssKind classifies a CSS token as defined by the CSS Syntax Module Level 3 tokenizer.
type cssKind int

const (
	cssWhitespace cssKind = iota
	cssIdent
	cssFunction
	cssAtKeyword
	cssHash
	cssString
	cssBadString
	cssURL
	cssBadURL
	cssDelim
	cssNumber
	cssPercentage
	cssDimension
	cssCDO
	cssCDC
	cssColon
	cssSemicolon
	cssComma
	cssOpenSquare
	cssCloseSquare
	cssOpenParen
	cssCloseParen
	cssOpenCurly
	cssCloseCurly
)

// cssToken is one CSS token. value holds the decoded name of an identifier, function, at-keyword, or hash, the decoded contents of a
// string or url, or the delimiter character; number and unit hold a numeric value and a dimension's unit; raw is the source text. For a
// token opening a block or function, span is the distance to the token closing it, or to the end of the input when nothing does.
type cssToken struct {
	kind   cssKind
	value  string
	number float64
	unit   string
	raw    string
	span   int
}

// cssCloser returns the token kind that closes a block or function opened by kind.
func cssCloser(kind cssKind) cssKind {
	switch kind {
	case cssOpenCurly:
		return cssCloseCurly
	case cssOpenSquare:
		return cssCloseSquare
	}
	return cssCloseParen
}

// cssTokens splits raw CSS into tokens the way renderers read it: comments separate tokens without producing any, escapes are decoded,
// a string ends at an unescaped newline, and the body of an unquoted url( is one token in which "/*" opens no comment.
func cssTokens(raw string) []cssToken {
	raw = strings.ReplaceAll(raw, "\r\n", "\n")
	in := make([]rune, 0, len(raw))
	for _, r := range raw {
		switch r {
		case '\r', '\f':
			r = '\n'
		case 0:
			r = utf8.RuneError
		}
		in = append(in, r)
	}
	t := cssTokenizer{in: in}
	var out []cssToken
	for {
		t.comments()
		start := t.at
		if start >= len(t.in) {
			break
		}
		tok := t.token()
		tok.raw = string(t.in[start:t.at])
		out = append(out, tok)
	}
	// A closing token ends the innermost open block only when it matches it; any other closing token is an ordinary token.
	var open []int
	for i, tok := range out {
		switch tok.kind {
		case cssOpenCurly, cssOpenSquare, cssOpenParen, cssFunction:
			open = append(open, i)
		case cssCloseCurly, cssCloseSquare, cssCloseParen:
			if n := len(open); n > 0 && cssCloser(out[open[n-1]].kind) == tok.kind {
				out[open[n-1]].span = i - open[n-1]
				open = open[:n-1]
			}
		}
	}
	for _, at := range open {
		out[at].span = len(out) - at
	}
	return out
}

// cssEOF is the code point a cssTokenizer reads past the end of its input.
const cssEOF rune = -1

// cssTokenizer reads CSS tokens from preprocessed code points.
type cssTokenizer struct {
	in []rune
	at int
}

func (t *cssTokenizer) peek(n int) rune {
	if t.at+n < len(t.in) {
		return t.in[t.at+n]
	}
	return cssEOF
}

// comments skips the comments at the current position, including an unterminated one that runs to the end.
func (t *cssTokenizer) comments() {
	for t.peek(0) == '/' && t.peek(1) == '*' {
		t.at += 2
		for t.at < len(t.in) && (t.peek(0) != '*' || t.peek(1) != '/') {
			t.at++
		}
		t.at = min(t.at+2, len(t.in))
	}
}

// token consumes one token at the current position, which is not at the end of the input.
func (t *cssTokenizer) token() cssToken {
	c := t.peek(0)
	switch c {
	case '(':
		t.at++
		return cssToken{kind: cssOpenParen}
	case ')':
		t.at++
		return cssToken{kind: cssCloseParen}
	case '[':
		t.at++
		return cssToken{kind: cssOpenSquare}
	case ']':
		t.at++
		return cssToken{kind: cssCloseSquare}
	case '{':
		t.at++
		return cssToken{kind: cssOpenCurly}
	case '}':
		t.at++
		return cssToken{kind: cssCloseCurly}
	case ',':
		t.at++
		return cssToken{kind: cssComma}
	case ':':
		t.at++
		return cssToken{kind: cssColon}
	case ';':
		t.at++
		return cssToken{kind: cssSemicolon}
	}
	switch {
	case cssSpace(c):
		for cssSpace(t.peek(0)) {
			t.at++
		}
		return cssToken{kind: cssWhitespace}
	case c == '"' || c == '\'':
		t.at++
		return t.quoted(c)
	case c == '#':
		if cssNameRune(t.peek(1)) || cssEscape(t.peek(1), t.peek(2)) {
			t.at++
			return cssToken{kind: cssHash, value: t.name()}
		}
	case c == '+' || c == '.':
		if cssNumberStart(c, t.peek(1), t.peek(2)) {
			return t.numeric()
		}
	case c == '-':
		switch {
		case cssNumberStart(c, t.peek(1), t.peek(2)):
			return t.numeric()
		case t.peek(1) == '-' && t.peek(2) == '>':
			t.at += 3
			return cssToken{kind: cssCDC}
		case cssIdentStart(c, t.peek(1), t.peek(2)):
			return t.identLike()
		}
	case c == '<':
		if t.peek(1) == '!' && t.peek(2) == '-' && t.peek(3) == '-' {
			t.at += 4
			return cssToken{kind: cssCDO}
		}
	case c == '@':
		if cssIdentStart(t.peek(1), t.peek(2), t.peek(3)) {
			t.at++
			return cssToken{kind: cssAtKeyword, value: t.name()}
		}
	case c == '\\':
		if cssEscape(c, t.peek(1)) {
			return t.identLike()
		}
	case cssDigit(c):
		return t.numeric()
	case cssNameStart(c):
		return t.identLike()
	}
	t.at++
	return cssToken{kind: cssDelim, value: string(c)}
}

// quoted consumes a string after its opening quote. An unescaped newline ends it as a bad string, leaving the newline in place.
func (t *cssTokenizer) quoted(ending rune) cssToken {
	var b strings.Builder
	for {
		switch c := t.peek(0); {
		case c == cssEOF:
			return cssToken{kind: cssString, value: b.String()}
		case c == ending:
			t.at++
			return cssToken{kind: cssString, value: b.String()}
		case c == '\n':
			return cssToken{kind: cssBadString, value: b.String()}
		case c == '\\':
			switch t.peek(1) {
			case cssEOF:
				t.at++
			case '\n':
				t.at += 2
			default:
				t.at++
				b.WriteRune(t.escaped())
			}
		default:
			t.at++
			b.WriteRune(c)
		}
	}
}

// escaped consumes the code point after a backslash, decoding up to six hex digits and one whitespace after them.
func (t *cssTokenizer) escaped() rune {
	c := t.peek(0)
	switch {
	case c == cssEOF:
		return utf8.RuneError
	case !cssHex(c):
		t.at++
		return c
	}
	code := 0
	for n := 0; n < 6 && cssHex(t.peek(0)); n++ {
		code = code*16 + cssHexValue(t.peek(0))
		t.at++
	}
	if cssSpace(t.peek(0)) {
		t.at++
	}
	if code == 0 || code > unicode.MaxRune || code >= 0xD800 && code <= 0xDFFF {
		return utf8.RuneError
	}
	return rune(code)
}

// name consumes an identifier sequence and returns it decoded.
func (t *cssTokenizer) name() string {
	var b strings.Builder
	for {
		switch c := t.peek(0); {
		case cssNameRune(c):
			t.at++
			b.WriteRune(c)
		case cssEscape(c, t.peek(1)):
			t.at++
			b.WriteRune(t.escaped())
		default:
			return b.String()
		}
	}
}

// numeric consumes a number, percentage, or dimension.
func (t *cssTokenizer) numeric() cssToken {
	start := t.at
	if c := t.peek(0); c == '+' || c == '-' {
		t.at++
	}
	t.digits()
	if t.peek(0) == '.' && cssDigit(t.peek(1)) {
		t.at++
		t.digits()
	}
	if c := t.peek(0); c == 'e' || c == 'E' {
		switch next := t.peek(1); {
		case cssDigit(next):
			t.at++
			t.digits()
		case (next == '+' || next == '-') && cssDigit(t.peek(2)):
			t.at += 2
			t.digits()
		}
	}
	// Out-of-range numbers parse as infinities, which the length checks refuse.
	number, _ := strconv.ParseFloat(string(t.in[start:t.at]), 64)
	switch {
	case cssIdentStart(t.peek(0), t.peek(1), t.peek(2)):
		return cssToken{kind: cssDimension, number: number, unit: t.name()}
	case t.peek(0) == '%':
		t.at++
		return cssToken{kind: cssPercentage, number: number}
	}
	return cssToken{kind: cssNumber, number: number}
}

func (t *cssTokenizer) digits() {
	for cssDigit(t.peek(0)) {
		t.at++
	}
}

// identLike consumes an identifier, a function name with its opening parenthesis, or an unquoted url(...).
func (t *cssTokenizer) identLike() cssToken {
	name := t.name()
	if t.peek(0) != '(' {
		return cssToken{kind: cssIdent, value: name}
	}
	t.at++
	if !strings.EqualFold(name, "url") {
		return cssToken{kind: cssFunction, value: name}
	}
	for cssSpace(t.peek(0)) && cssSpace(t.peek(1)) {
		t.at++
	}
	if c, next := t.peek(0), t.peek(1); c == '"' || c == '\'' || cssSpace(c) && (next == '"' || next == '\'') {
		return cssToken{kind: cssFunction, value: name}
	}
	return t.url()
}

// url consumes the body of an unquoted url( through its closing parenthesis.
func (t *cssTokenizer) url() cssToken {
	var b strings.Builder
	for cssSpace(t.peek(0)) {
		t.at++
	}
	for {
		c := t.peek(0)
		switch {
		case c == ')':
			t.at++
			return cssToken{kind: cssURL, value: b.String()}
		case c == cssEOF:
			return cssToken{kind: cssURL, value: b.String()}
		case cssSpace(c):
			for cssSpace(t.peek(0)) {
				t.at++
			}
			if end := t.peek(0); end == ')' || end == cssEOF {
				t.at = min(t.at+1, len(t.in))
				return cssToken{kind: cssURL, value: b.String()}
			}
		case c == '"' || c == '\'' || c == '(' || cssNonPrintable(c):
		case c == '\\':
			if cssEscape(c, t.peek(1)) {
				t.at++
				b.WriteRune(t.escaped())
				continue
			}
		default:
			t.at++
			b.WriteRune(c)
			continue
		}
		t.badURL()
		return cssToken{kind: cssBadURL, value: b.String()}
	}
}

// badURL consumes what is left of a malformed url( through its closing parenthesis.
func (t *cssTokenizer) badURL() {
	for {
		switch c := t.peek(0); {
		case c == cssEOF:
			return
		case c == ')':
			t.at++
			return
		case cssEscape(c, t.peek(1)):
			t.at++
			t.escaped()
		default:
			t.at++
		}
	}
}

func cssSpace(c rune) bool { return c == '\n' || c == '\t' || c == ' ' }

func cssDigit(c rune) bool { return c >= '0' && c <= '9' }

func cssHex(c rune) bool { return cssDigit(c) || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F' }

func cssHexValue(c rune) int {
	switch {
	case cssDigit(c):
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	}
	return int(c-'A') + 10
}

// cssNameStart reports whether c can begin an identifier.
func cssNameStart(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= utf8.RuneSelf
}

// cssNameRune reports whether c can continue an identifier.
func cssNameRune(c rune) bool { return cssNameStart(c) || cssDigit(c) || c == '-' }

func cssNonPrintable(c rune) bool {
	return c >= 0 && c <= 8 || c == 0x0B || c >= 0x0E && c <= 0x1F || c == 0x7F
}

// cssEscape reports whether a and b form a valid escape.
func cssEscape(a, b rune) bool { return a == '\\' && b != '\n' }

// cssIdentStart reports whether a, b, and c would start an identifier sequence.
func cssIdentStart(a, b, c rune) bool {
	switch {
	case a == '-':
		return cssNameStart(b) || b == '-' || cssEscape(b, c)
	case a == '\\':
		return cssEscape(a, b)
	}
	return cssNameStart(a)
}

// cssNumberStart reports whether a, b, and c would start a number.
func cssNumberStart(a, b, c rune) bool {
	switch {
	case a == '+' || a == '-':
		return cssDigit(b) || b == '.' && cssDigit(c)
	case a == '.':
		return cssDigit(b)
	}
	return cssDigit(a)
}

// cssBlockEnd returns the index of the token closing the block or function opened at tokens[open], or len(tokens) when tokens end
// first.
func cssBlockEnd(tokens []cssToken, open int) int {
	return min(open+tokens[open].span, len(tokens))
}

// cssSkip returns the index of the first token at or after i that is one of stops outside any nested block or function, or
// len(tokens).
func cssSkip(tokens []cssToken, i int, stops ...cssKind) int {
	for ; i < len(tokens); i++ {
		kind := tokens[i].kind
		if slices.Contains(stops, kind) {
			return i
		}
		switch kind {
		case cssOpenCurly, cssOpenSquare, cssOpenParen, cssFunction:
			i = cssBlockEnd(tokens, i)
		}
	}
	return len(tokens)
}

// cssTrim drops whitespace tokens from both ends of tokens.
func cssTrim(tokens []cssToken) []cssToken {
	for len(tokens) > 0 && tokens[0].kind == cssWhitespace {
		tokens = tokens[1:]
	}
	for len(tokens) > 0 && tokens[len(tokens)-1].kind == cssWhitespace {
		tokens = tokens[:len(tokens)-1]
	}
	return tokens
}

// cssText returns the source text of tokens.
func cssText(tokens []cssToken) string {
	var b strings.Builder
	for _, tok := range tokens {
		b.WriteString(tok.raw)
	}
	return b.String()
}

// cssMaxNesting bounds how deeply the size check follows rules nested in at-rules and style blocks.
const cssMaxNesting = 32

// errCSSNesting rejects stylesheets nested deeper than cssMaxNesting.
var errCSSNesting = fmt.Errorf("SVG CSS nests rules more than %d levels deep.", cssMaxNesting)

// cssRules calls visit with the selector and block of every style rule in tokens, including rules inside @media, @supports, and every
// other at-rule whose block can hold style rules, nested at most cssMaxNesting deep.
func cssRules(tokens []cssToken, depth int, visit func(prelude, block []cssToken) error) error {
	if depth > cssMaxNesting {
		return errCSSNesting
	}
	for i := 0; i < len(tokens); {
		switch tokens[i].kind {
		case cssWhitespace, cssCDO, cssCDC:
			i++
		case cssAtKeyword:
			end := cssSkip(tokens, i+1, cssSemicolon, cssOpenCurly)
			if end < len(tokens) && tokens[end].kind == cssOpenCurly {
				last := cssBlockEnd(tokens, end)
				if cssGroupRule(tokens[i].value) {
					if err := cssRules(tokens[end+1:last], depth+1, visit); err != nil {
						return err
					}
				}
				i = last + 1
				continue
			}
			i = end + 1
		default:
			end := cssSkip(tokens, i, cssOpenCurly)
			if end >= len(tokens) {
				return nil
			}
			last := cssBlockEnd(tokens, end)
			if err := visit(tokens[i:end], tokens[end+1:last]); err != nil {
				return err
			}
			i = last + 1
		}
	}
	return nil
}

// cssGroupRule reports whether the block of the at-rule called name can hold style rules. Font, page, property, counter, and keyframe
// blocks never style an element.
func cssGroupRule(name string) bool {
	name = strings.ToLower(name)
	switch name {
	case "font-face", "page", "property", "counter-style", "font-feature-values", "font-palette-values", "view-transition", "position-try":
		return false
	}
	return !strings.HasSuffix(name, "keyframes")
}

// cssVisit receives one declaration: the property name, the value without its !important flag, whether the flag was set, and whether
// the declaration is nested, meaning it sits in a block nested inside the declarations or runs into one, where a renderer may drop it.
type cssVisit func(name string, value []cssToken, important, nested bool)

// cssDeclarations calls visit for each declaration in a style block, and in the rules nested inside it at most cssMaxNesting deep.
func cssDeclarations(block []cssToken, depth int, visit cssVisit) error {
	if depth > cssMaxNesting {
		return errCSSNesting
	}
	for i := 0; i < len(block); {
		end := cssSkip(block, i, cssSemicolon, cssOpenCurly)
		opens := end < len(block) && block[end].kind == cssOpenCurly
		cssDeclaration(block[i:end], depth > 0 || opens, visit)
		if opens {
			last := cssBlockEnd(block, end)
			if err := cssDeclarations(block[end+1:last], depth+1, visit); err != nil {
				return err
			}
			end = last
		}
		i = end + 1
	}
	return nil
}

// cssDeclaration calls visit when tokens hold a declaration.
func cssDeclaration(tokens []cssToken, nested bool, visit cssVisit) {
	tokens = cssTrim(tokens)
	if len(tokens) == 0 || tokens[0].kind != cssIdent {
		return
	}
	rest := cssTrim(tokens[1:])
	if len(rest) == 0 || rest[0].kind != cssColon {
		return
	}
	value, important := cssTrim(rest[1:]), false
	if n := len(value); n > 0 && value[n-1].kind == cssIdent && strings.EqualFold(value[n-1].value, "important") {
		if bang := cssTrim(value[:n-1]); len(bang) > 0 && bang[len(bang)-1].kind == cssDelim && bang[len(bang)-1].value == "!" {
			value, important = cssTrim(bang[:len(bang)-1]), true
		}
	}
	visit(tokens[0].value, value, important, nested)
}

// Kinds of svgLength.
const (
	sizeAuto = iota
	sizePixels
	sizePercent
	sizeUnknown
)

// svgLength is a root <svg> width or height: auto (no definite size), pixels at 96 DPI, a percentage, or unknown for a value only a
// renderer can resolve, such as a calc() expression, a viewport unit, or a length relative to a font size that cannot be resolved.
type svgLength struct {
	kind  int
	value float64
}

// svgDeclared is one declaration of a root <svg> size property in the root's style attribute.
type svgDeclared struct {
	value []cssToken
	// sets is true for a plain width or height declaration, as opposed to a minimum or logical size that can also widen the canvas or a
	// nested declaration a renderer may drop.
	sets bool
}

// svgSide gathers what can decide the root <svg> width or height, from the lowest cascade precedence to the highest: the presentation
// attribute, stylesheet rules that can select the root, the root's style attribute, !important stylesheet rules, and !important
// declarations in the root's style attribute.
type svgSide struct {
	name                    string
	attr                    string
	sheet, sheetImportant   [][]cssToken
	inline, inlineImportant []svgDeclared
}

// candidates returns every value the side can take. A stylesheet rule may not select the root, so its values join the lower ones; a
// valid width or height in the root's style attribute decides the side for a renderer that applies CSS sizes to the root, so the CSS
// values below it drop out. The presentation attribute, or auto without one, always remains, since a renderer may size the root from
// its attributes alone. A CSS value only a renderer can resolve is an unknown length, which decides nothing and leaves the canvas
// undeclared, and so does an attribute relative to a font size that cannot be resolved.
func (s svgSide) candidates(font svgFont) ([]svgLength, error) {
	var out []svgLength
	add := func(value []cssToken) (bool, error) {
		length, certain, err := cssLength(value, font)
		if err != nil {
			out = append(out, svgLength{kind: sizeUnknown})
			return false, nil
		}
		out = append(out, length)
		return certain, nil
	}
	decides := func(declared []svgDeclared) (bool, error) {
		decided := false
		for _, d := range declared {
			certain, err := add(d.value)
			if err != nil {
				return false, err
			}
			decided = decided || certain && d.sets
		}
		return decided, nil
	}
	cascade := func() error {
		if decided, err := decides(s.inlineImportant); err != nil || decided {
			return err
		}
		for _, value := range s.sheetImportant {
			if _, err := add(value); err != nil {
				return err
			}
		}
		if decided, err := decides(s.inline); err != nil || decided {
			return err
		}
		for _, value := range s.sheet {
			if _, err := add(value); err != nil {
				return err
			}
		}
		return nil
	}
	if err := cascade(); err != nil {
		return nil, err
	}
	if s.attr == "" {
		return append(out, svgLength{kind: sizeAuto}), nil
	}
	length, err := svgAttrLength(s.attr, font)
	switch {
	case errors.Is(err, errSVGFont):
		return append(out, svgLength{kind: sizeUnknown}), nil
	case err != nil:
		return nil, fmt.Errorf("invalid SVG %s %q: %w", s.name, s.attr, err)
	}
	return append(out, length), nil
}

// svgFont tracks the largest font size the root <svg> can have, which font-relative lengths on the root resolve against.
type svgFont struct {
	pixels float64
	// unknown holds a font size whose value cannot be resolved, if any.
	unknown string
}

// errSVGFont reports a length relative to a root font size that cannot be resolved.
var errSVGFont = errors.New("the root font size cannot be resolved")

// em returns the pixel size of one em on the root, failing with errSVGFont when a font size on the root cannot be resolved.
func (f svgFont) em() (float64, error) {
	if f.unknown != "" {
		return 0, fmt.Errorf("%w: %q", errSVGFont, f.unknown)
	}
	return f.pixels, nil
}

// svgDefaultFont is the initial font size, in pixels, that the root <svg> inherits.
const svgDefaultFont = 16.0

// svgFontKeywords maps CSS absolute and relative font size keywords to pixels on the root.
var svgFontKeywords = sync.OnceValue(func() map[string]float64 {
	return map[string]float64{"xx-small": 9, "x-small": 10, "small": 13, "medium": 16, "large": 18, "x-large": 24, "xx-large": 32,
		"xxx-large": 48, "larger": svgDefaultFont * 1.2, "smaller": svgDefaultFont / 1.2}
})

// grow raises f to the font size value can set on the root. A shorthand font value raises it to every size it lists. A value holding
// a function, or a font size that is neither one resolvable size nor a CSS-wide keyword, leaves the root font size unknown.
func (f *svgFont) grow(value []cssToken, shorthand bool) {
	resolved := false
	for _, tok := range value {
		size, ok := 0.0, false
		switch tok.kind {
		case cssFunction:
			f.unknown = cssText(value)
		case cssIdent:
			size, ok = svgFontKeywords()[strings.ToLower(tok.value)]
		case cssPercentage:
			size, ok = svgDefaultFont*tok.number/100, true
		case cssNumber:
			size, ok = tok.number, true
		case cssDimension:
			if pixels, err := svgPixels(tok.number, tok.unit, svgFont{pixels: svgDefaultFont}); err == nil {
				size, ok = pixels, true
			}
		}
		if ok && !math.IsNaN(size) && size >= 0 {
			f.pixels, resolved = max(f.pixels, size), true
		}
	}
	if shorthand {
		return
	}
	if !resolved || len(value) != 1 {
		if keyword := len(value) == 1 && value[0].kind == cssIdent; !keyword || !svgWideKeyword(value[0].value) {
			f.unknown = cssText(value)
		}
	}
}

// svgWideKeyword reports whether keyword is a CSS-wide keyword, which leaves the root at its initial value.
func svgWideKeyword(keyword string) bool {
	switch strings.ToLower(keyword) {
	case "initial", "inherit", "unset", "revert", "revert-layer":
		return true
	}
	return false
}

// cssLength reads a CSS width or height value for the root <svg>. certain is true when every renderer accepts the value, so it decides
// the property where it appears.
func cssLength(value []cssToken, font svgFont) (length svgLength, certain bool, err error) {
	if len(value) != 1 {
		return svgLength{}, false, errors.New("not a single length")
	}
	tok := value[0]
	switch tok.kind {
	case cssIdent:
		switch keyword := strings.ToLower(tok.value); {
		case keyword == "auto":
			return svgLength{kind: sizeAuto}, true, nil
		case svgWideKeyword(keyword), keyword == "min-content", keyword == "max-content", keyword == "fit-content":
			return svgLength{kind: sizeAuto}, false, nil
		}
		return svgLength{}, false, errors.New("unknown keyword")
	case cssPercentage:
		if math.IsNaN(tok.number) || math.IsInf(tok.number, 0) || tok.number < 0 {
			return svgLength{}, false, errors.New("not a non-negative length")
		}
		return svgLength{kind: sizePercent, value: tok.number}, true, nil
	case cssNumber, cssDimension:
		pixels, err := svgPixels(tok.number, tok.unit, font)
		if err != nil {
			return svgLength{}, false, err
		}
		return svgLength{kind: sizePixels, value: pixels}, tok.kind == cssDimension || tok.number == 0, nil
	}
	return svgLength{}, false, errors.New("not a length")
}

// svgAttrLength reads a width or height presentation attribute of the root <svg>.
func svgAttrLength(raw string, font svgFont) (svgLength, error) {
	s := strings.TrimSpace(raw)
	if strings.EqualFold(s, "auto") {
		return svgLength{kind: sizeAuto}, nil
	}
	i := len(s)
	for i > 0 {
		c := s[i-1]
		if c >= '0' && c <= '9' || c == '.' {
			break
		}
		i--
	}
	number, err := strconv.ParseFloat(strings.TrimSpace(s[:i]), 64)
	if err != nil {
		return svgLength{}, errors.New("not a non-negative length")
	}
	unit := strings.TrimSpace(s[i:])
	if unit == "%" {
		if math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
			return svgLength{}, errors.New("not a non-negative length")
		}
		return svgLength{kind: sizePercent, value: number}, nil
	}
	pixels, err := svgPixels(number, unit, font)
	if err != nil {
		return svgLength{}, err
	}
	return svgLength{kind: sizePixels, value: pixels}, nil
}

// svgPixels converts a non-negative length in unit to pixels at 96 DPI, resolving font-relative units against font.
func svgPixels(number float64, unit string, font svgFont) (float64, error) {
	if math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
		return 0, errors.New("not a non-negative length")
	}
	switch strings.ToLower(unit) {
	case "", "px":
		return number, nil
	case "in":
		return number * 96.0, nil
	case "cm":
		return number * (96.0 / 2.54), nil
	case "mm":
		return number * (96.0 / 25.4), nil
	case "q":
		return number * (96.0 / 101.6), nil
	case "pt":
		return number * (96.0 / 72.0), nil
	case "pc":
		return number * 16.0, nil
	case "em", "rem", "ch", "ic", "cap":
		em, err := font.em()
		return number * em, err
	case "ex":
		em, err := font.em()
		return number * em / 2, err
	}
	return 0, fmt.Errorf("unsupported unit %q", unit)
}

// svgRoot holds the root <svg> attributes that decide its canvas and which stylesheet rules can select it.
type svgRoot struct {
	width, height, viewBox, style, font, id, class string
}

// svgRootOf reads the root <svg> attributes.
func svgRootOf(attrs []xml.Attr) svgRoot {
	var root svgRoot
	for _, attr := range attrs {
		if attr.Name.Space != "" {
			continue
		}
		switch strings.ToLower(attr.Name.Local) {
		case "width":
			root.width = strings.TrimSpace(attr.Value)
		case "height":
			root.height = strings.TrimSpace(attr.Value)
		case "viewbox":
			root.viewBox = strings.TrimSpace(attr.Value)
		case "style":
			root.style = attr.Value
		case "font-size":
			root.font = strings.TrimSpace(attr.Value)
		case "id":
			root.id = strings.TrimSpace(attr.Value)
		case "class":
			root.class = attr.Value
		}
	}
	return root
}

// selects reports whether a selector list can match the root element. A combinator needs a parent or sibling, which the root lacks,
// and a pseudo-element, or a type, ID, or class the root does not carry, rules a selector out; anything else may match.
func (root svgRoot) selects(prelude []cssToken) bool {
	for i := 0; ; {
		end := cssSkip(prelude, i, cssComma)
		if root.matches(cssTrim(prelude[i:end])) {
			return true
		}
		if end >= len(prelude) {
			return false
		}
		i = end + 1
	}
}

// matches reports whether one complex selector can match the root element.
func (root svgRoot) matches(selector []cssToken) bool {
	if len(selector) == 0 {
		return false
	}
	delim := func(i int, value string) bool {
		return i < len(selector) && selector[i].kind == cssDelim && selector[i].value == value
	}
	for i := 0; i < len(selector); i++ {
		tok := selector[i]
		switch tok.kind {
		case cssWhitespace:
			return false
		case cssDelim:
			switch tok.value {
			case ">", "+", "~":
				return false
			case "|":
				if delim(i+1, "|") {
					return false
				}
				if i+1 < len(selector) && selector[i+1].kind == cssIdent {
					if !strings.EqualFold(selector[i+1].value, "svg") {
						return false
					}
					i++
				}
			case ".":
				if i+1 < len(selector) && selector[i+1].kind == cssIdent {
					if !root.hasClass(selector[i+1].value) {
						return false
					}
					i++
				}
			}
		case cssHash:
			if !strings.EqualFold(tok.value, root.id) {
				return false
			}
		case cssIdent:
			if delim(i+1, "|") && !delim(i+2, "|") {
				continue
			}
			if !strings.EqualFold(tok.value, "svg") {
				return false
			}
		case cssColon:
			if i+1 < len(selector) && selector[i+1].kind == cssColon {
				return false
			}
			if i+1 < len(selector) && selector[i+1].kind == cssIdent {
				switch strings.ToLower(selector[i+1].value) {
				case "before", "after", "first-line", "first-letter":
					return false
				}
				i++
			}
		case cssOpenSquare, cssOpenParen, cssOpenCurly, cssFunction:
			i = cssBlockEnd(selector, i)
		}
	}
	return true
}

// hasClass reports whether the root's class attribute lists name.
func (root svgRoot) hasClass(name string) bool {
	return slices.ContainsFunc(strings.Fields(root.class), func(class string) bool { return strings.EqualFold(class, name) })
}

// canvas checks the canvas a renderer can draw the SVG on against MaxSVGPixels and reports whether the SVG declares it.
func (root svgRoot) canvas(sheets []string) (bool, error) {
	var vbW, vbH float64
	usable := false
	if root.viewBox != "" {
		w, h, err := parseViewBox(root.viewBox)
		if err != nil {
			return false, err
		}
		vbW, vbH, usable = w, h, w > 0 && h > 0
	}
	width, height := svgSide{name: "width", attr: root.width}, svgSide{name: "height", attr: root.height}
	font := svgFont{pixels: svgDefaultFont}
	if root.font != "" {
		font.grow(cssTokens(root.font), false)
	}
	sides := func(name string) []*svgSide {
		switch strings.ToLower(name) {
		case "width", "min-width":
			return []*svgSide{&width}
		case "height", "min-height":
			return []*svgSide{&height}
		case "inline-size", "block-size", "min-inline-size", "min-block-size":
			return []*svgSide{&width, &height}
		}
		return nil
	}
	fonts := func(name string, value []cssToken) {
		switch strings.ToLower(name) {
		case "font-size":
			font.grow(value, false)
		case "font":
			font.grow(value, true)
		}
	}
	if root.style != "" {
		err := cssDeclarations(cssTokens(root.style), 0, func(name string, value []cssToken, important, nested bool) {
			fonts(name, value)
			for _, side := range sides(name) {
				declared := svgDeclared{value: value, sets: !nested && strings.EqualFold(name, side.name)}
				if important {
					side.inlineImportant = append(side.inlineImportant, declared)
				} else {
					side.inline = append(side.inline, declared)
				}
			}
		})
		if err != nil {
			return false, err
		}
	}
	for _, sheet := range sheets {
		err := cssRules(cssTokens(sheet), 0, func(prelude, block []cssToken) error {
			if !root.selects(prelude) {
				return nil
			}
			return cssDeclarations(block, 0, func(name string, value []cssToken, important, _ bool) {
				fonts(name, value)
				for _, side := range sides(name) {
					if important {
						side.sheetImportant = append(side.sheetImportant, value)
					} else {
						side.sheet = append(side.sheet, value)
					}
				}
			})
		})
		if err != nil {
			return false, err
		}
	}
	widths, err := width.candidates(font)
	if err != nil {
		return false, err
	}
	heights, err := height.candidates(font)
	if err != nil {
		return false, err
	}
	for _, side := range []struct {
		name    string
		lengths []svgLength
	}{{"width", widths}, {"height", heights}} {
		for _, length := range side.lengths {
			// Any drawn canvas is at least one pixel across, so a side alone can exceed the limit.
			if length.kind == sizePixels && !(math.Ceil(length.value) <= float64(MaxSVGPixels)) {
				return false, fmt.Errorf("SVG canvas %s (%.0f px) exceeds the maximum %d pixels.", side.name, length.value, MaxSVGPixels)
			}
		}
	}
	sized := true
	for _, w := range svgExtremes(widths) {
		for _, h := range svgExtremes(heights) {
			cw, ch, declared := svgCanvasFor(w, h, vbW, vbH, usable)
			if !declared {
				sized = false
				continue
			}
			if pixels := math.Ceil(cw) * math.Ceil(ch); !(pixels <= float64(MaxSVGPixels)) {
				return false, fmt.Errorf("SVG canvas size (%.0fx%.0f px) exceeds the maximum %d pixels.", cw, ch, MaxSVGPixels)
			}
		}
	}
	return sized, nil
}

// svgExtremes returns, for each kind among lengths, the largest length of that kind, which bounds the canvas the others can give.
func svgExtremes(lengths []svgLength) []svgLength {
	var out []svgLength
	for _, length := range lengths {
		at := slices.IndexFunc(out, func(seen svgLength) bool { return seen.kind == length.kind })
		switch {
		case at < 0:
			out = append(out, length)
		case length.value > out[at].value:
			out[at] = length
		}
	}
	return out
}

// svgCanvasFor returns an upper bound on the canvas a renderer draws for root width w and height h with the given viewBox size, and
// whether the SVG declares it. Absolute sides are used as given; with a usable viewBox a missing side follows its aspect ratio and a
// percentage side scales it. Without both absolute sides and without a usable viewBox the renderer sizes the canvas to the drawing, and
// a side only the renderer can resolve leaves the canvas undeclared whatever the other side is.
func svgCanvasFor(w, h svgLength, vbW, vbH float64, usable bool) (float64, float64, bool) {
	if w.kind == sizeUnknown || h.kind == sizeUnknown {
		return 0, 0, false
	}
	if w.kind == sizePixels && h.kind == sizePixels {
		return w.value, h.value, true
	}
	if !usable {
		return 0, 0, false
	}
	share := func(side svgLength) float64 {
		if side.kind == sizePercent {
			return max(1, side.value/100)
		}
		return 1
	}
	switch {
	case w.kind == sizePixels:
		return w.value, max(w.value*vbH/vbW, share(h)*vbH), true
	case h.kind == sizePixels:
		return max(h.value*vbW/vbH, share(w)*vbW), h.value, true
	}
	return share(w) * vbW, share(h) * vbH, true
}

func parseViewBox(raw string) (float64, float64, error) {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	})
	if len(fields) != 4 {
		return 0, 0, fmt.Errorf("invalid SVG viewBox %q.", raw)
	}
	vals := make([]float64, 4)
	for i, f := range fields {
		v, err := strconv.ParseFloat(f, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return 0, 0, fmt.Errorf("invalid SVG viewBox %q.", raw)
		}
		vals[i] = v
	}
	if vals[2] < 0 || vals[3] < 0 {
		return 0, 0, fmt.Errorf("SVG viewBox has negative dimensions %q.", raw)
	}
	return vals[2], vals[3], nil
}
