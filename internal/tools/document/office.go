package document

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/net/html/charset"
)

const (
	nsW      = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
	nsS      = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
	nsRel    = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
	nsPkgRel = "http://schemas.openxmlformats.org/package/2006/relationships"
	// Per-sheet row and column extraction caps.
	maxSheetRows = 5000
	maxSheetCols = 256
)

// docx extracts paragraph text from a DOCX archive, preserving tabs and line breaks and omitting ruby phonetic text.
func docx(data []byte) (string, error) {
	pkg, err := openPackage(data, "DOCX")
	if err != nil {
		return "", err
	}
	root, err := pkg.part("word/document.xml", false)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, p := range root.all(nsW, "p") {
		var b strings.Builder
		p.walk(func(e *element) bool {
			if e.name.Space != nsW {
				return true
			}
			switch e.name.Local {
			case "rt":
				return false
			case "t":
				b.WriteString(e.text)
			case "tab":
				b.WriteByte('\t')
			case "br", "cr":
				b.WriteByte('\n')
			}
			return true
		})
		lines = append(lines, strings.Split(b.String(), "\n")...)
	}
	if pkg.capped {
		lines = append(lines, officeTruncated)
	}
	return joined(lines, "DOCX has no extractable text")
}

// xlsx extracts visible worksheets from an XLSX archive as tab-separated rows.
func xlsx(data []byte) (string, error) {
	pkg, err := openPackage(data, "XLSX")
	if err != nil {
		return "", err
	}
	table, err := pkg.part("xl/sharedStrings.xml", true)
	if err != nil {
		return "", err
	}
	var shared []string
	for _, item := range table.all(nsS, "si") {
		shared = append(shared, richText(item))
	}
	relations, err := pkg.part("xl/_rels/workbook.xml.rels", true)
	if err != nil {
		return "", err
	}
	targets := map[string]string{}
	for _, rel := range relations.all(nsPkgRel, "Relationship") {
		if id := rel.attr("", "Id", ""); id != "" {
			targets[id] = rel.attr("", "Target", "")
		}
	}
	workbook, err := pkg.part("xl/workbook.xml", false)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, sheet := range workbook.all(nsS, "sheet") {
		if pkg.capped {
			break
		}
		target := strings.TrimLeft(targets[sheet.attr(nsRel, "id", "")], "/")
		if !strings.HasPrefix(target, "xl/") {
			target = "xl/" + target
		}
		part := path.Clean(target)
		state := sheet.attr("", "state", "visible")
		if _, ok := pkg.files[part]; state == "hidden" || state == "veryHidden" || !ok {
			continue
		}
		var rows [][]string
		if err := pkg.decode(part, func(decoder *xml.Decoder) (err error) {
			rows, err = sheetRows(decoder, shared)
			return err
		}); err != nil {
			var damaged *Error
			if errors.As(err, &damaged) {
				return "", err
			}
			continue
		}
		if len(rows) == 0 && pkg.capped {
			break
		}
		lines = append(lines, "# ── Sheet: "+sheet.attr("", "name", "Sheet")+" ──")
		if len(rows) == 0 {
			lines = append(lines, "(empty)")
		}
		for _, row := range rows {
			lines = append(lines, strings.Join(row, "\t"))
		}
		lines = append(lines, "")
	}
	if pkg.capped {
		lines = append(lines, officeTruncated)
	}
	return joined(lines, "XLSX has no visible sheets with content")
}

// sheetRows decodes up to maxSheetRows from a worksheet XML stream and trims trailing blank rows.
func sheetRows(decoder *xml.Decoder, shared []string) ([][]string, error) {
	var rows [][]string
	var tree treeBuilder
	var capped error
	for len(rows) < maxSheetRows {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if errors.Is(err, errCapped) {
			capped = err
			break
		}
		if err != nil {
			return nil, err
		}
		if !tree.building() {
			if start, ok := token.(xml.StartElement); !ok || start.Name.Space != nsS || start.Name.Local != "row" {
				continue
			}
		}
		if row := tree.take(token); row != nil {
			for _, r := range row.all(nsS, "row") {
				if len(rows) < maxSheetRows {
					rows = append(rows, rowValues(r, shared))
				}
			}
		}
	}
	for len(rows) > 0 && strings.TrimSpace(strings.Join(rows[len(rows)-1], "")) == "" {
		rows = rows[:len(rows)-1]
	}
	return rows, capped
}

// rowValues extracts cell values from a row element indexed by column.
func rowValues(row *element, shared []string) []string {
	cells := map[int]string{}
	last := -1
	for _, cell := range row.all(nsS, "c") {
		col := last + 1
		if ref := cell.attr("", "r", ""); ref != "" {
			col = column(ref)
		}
		if col < maxSheetCols {
			cells[col] = cellValue(cell, shared)
			last = max(last, col)
		}
	}
	values := make([]string, last+1)
	for c := range values {
		values[c] = cells[c]
	}
	return values
}

// column converts an Excel cell reference (e.g. "AB12") to a 0-based column index.
func column(ref string) int {
	n := 0
	for _, r := range ref {
		if !unicode.IsLetter(r) {
			break
		}
		n = min(n*26+int(unicode.ToUpper(r))-'A'+1, maxSheetCols+1)
	}
	return max(n-1, 0)
}

// cellValue resolves a cell's display value from shared strings, inline strings, booleans, errors, or raw values.
func cellValue(cell *element, shared []string) string {
	value := cell.child(nsS, "v").textOf()
	switch cell.attr("", "t", "") {
	case "s":
		i, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || i < 0 || i >= len(shared) {
			return ""
		}
		return shared[i]
	case "inlineStr":
		inline := cell.child(nsS, "is")
		if inline == nil {
			return ""
		}
		return richText(inline)
	case "b":
		switch strings.TrimSpace(value) {
		case "1", "true", "TRUE":
			return "TRUE"
		}
		return "FALSE"
	case "e":
		if value == "" {
			return "#ERROR"
		}
	}
	return value
}

// richText concatenates text runs from a shared or inline string element, omitting phonetic guides.
func richText(item *element) string {
	var b strings.Builder
	for _, child := range item.children {
		if child.name.Space != nsS {
			continue
		}
		switch child.name.Local {
		case "t":
			b.WriteString(child.text)
		case "r":
			b.WriteString(child.child(nsS, "t").textOf())
		}
	}
	return b.String()
}

// Maximum cumulative decompressed XML bytes read across an Office zip archive.
const officeMaxBytes = 64 << 20

const officeTruncated = "(Text truncated: this document's XML expands past 64 MiB, so the rest was not read.)"

// errCapped signals that cumulative decompressed XML reached officeMaxBytes.
var errCapped = errors.New("decompressed XML limit reached")

// officePackage indexes zip entries by name for a DOCX or XLSX archive.
type officePackage struct {
	files map[string]*zip.File
	// Archive format label used in error messages ("DOCX" or "XLSX").
	kind string
	// Cumulative decompressed XML bytes read so far across archive parts.
	read int64
	// True once cumulative decompressed XML exceeds officeMaxBytes.
	capped bool
}

func openPackage(data []byte, kind string) (*officePackage, error) {
	reader, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	// Entries are read in memory by name, so path-traversal extraction errors can be ignored.
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return nil, packageFailure(kind, err)
	}
	pkg := &officePackage{files: map[string]*zip.File{}, kind: kind}
	for _, f := range reader.File {
		pkg.files[f.Name] = f
	}
	return pkg, nil
}

func packageFailure(kind string, err error) error {
	switch {
	case errors.Is(err, zip.ErrFormat):
		return fail("Not a valid %s: File is not a zip file", kind)
	case errors.Is(err, zip.ErrChecksum):
		return fail("Not a valid %s: Bad CRC-32", kind)
	}
	return fail("Not a valid %s: %s", kind, err.Error())
}

// decode opens archive entry name and runs read with an encoding-aware XML decoder.
func (p *officePackage) decode(name string, read func(*xml.Decoder) error) error {
	if p.capped {
		return nil
	}
	rc, err := p.files[name].Open()
	if err != nil {
		return packageFailure(p.kind, err)
	}
	defer rc.Close()
	remaining := officeMaxBytes - p.read
	if remaining < 0 {
		remaining = 0
	}
	entry := &entryReader{reader: io.LimitReader(rc, remaining+1), pkg: p}
	err = read(xmlDecoder(entry))
	if entry.err != nil {
		return packageFailure(p.kind, entry.err)
	}
	if errors.Is(err, errCapped) {
		return nil
	}
	return err
}

// entryReader wraps an archive entry reader to capture underlying I/O or decompression errors and count decompressed bytes.
type entryReader struct {
	reader io.Reader
	pkg    *officePackage
	err    error
}

func (r *entryReader) Read(p []byte) (int, error) {
	if r.pkg != nil && r.pkg.capped {
		return 0, errCapped
	}
	n, err := r.reader.Read(p)
	if n > 0 && r.pkg != nil {
		left := officeMaxBytes - r.pkg.read
		if int64(n) > left {
			r.pkg.read = officeMaxBytes
			r.pkg.capped = true
			if left < 0 {
				left = 0
			}
			return int(left), errCapped
		}
		r.pkg.read += int64(n)
	}
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

// part parses XML archive entry name into an element tree, returning nil if optional and missing or malformed.
func (p *officePackage) part(name string, optional bool) (*element, error) {
	if _, ok := p.files[name]; !ok {
		if optional {
			return nil, nil
		}
		return nil, fail("Missing %s", name)
	}
	var root *element
	err := p.decode(name, func(decoder *xml.Decoder) (err error) {
		root, err = parseXML(decoder)
		return err
	})
	var damaged *Error
	switch {
	case errors.As(err, &damaged):
		return nil, err
	case err != nil && optional:
		return nil, nil
	case err != nil:
		return nil, fail("Malformed XML in %s: %s", name, err.Error())
	}
	return root, nil
}

// xmlDecoder creates an XML decoder handling UTF-8/16/32 BOMs, zero-byte detection, and declared charsets.
func xmlDecoder(r io.Reader) *xml.Decoder {
	buffered := bufio.NewReader(r)
	head, _ := buffered.Peek(4)
	enc, mark := detect(head)
	buffered.Discard(mark)
	var source io.Reader = buffered
	if enc != nil {
		source = enc.NewDecoder().Reader(buffered)
	}
	decoder := xml.NewDecoder(source)
	decoder.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		if enc != nil {
			return input, nil
		}
		return charset.NewReaderLabel(label, input)
	}
	return decoder
}

// element represents a parsed XML node.
type element struct {
	name     xml.Name
	attrs    []xml.Attr
	text     string
	children []*element
}

// treeBuilder constructs an element tree from streaming XML tokens.
type treeBuilder struct {
	open []*element
}

// building reports whether an element is currently open.
func (b *treeBuilder) building() bool {
	return len(b.open) > 0
}

// take consumes token and returns the completed root element when its closing tag is reached.
func (b *treeBuilder) take(token xml.Token) *element {
	switch t := token.(type) {
	case xml.StartElement:
		e := &element{name: t.Name, attrs: t.Copy().Attr}
		if n := len(b.open); n > 0 {
			b.open[n-1].children = append(b.open[n-1].children, e)
		}
		b.open = append(b.open, e)
	case xml.EndElement:
		outermost := b.open[0]
		if b.open = b.open[:len(b.open)-1]; len(b.open) == 0 {
			return outermost
		}
	case xml.CharData:
		if n := len(b.open); n > 0 && len(b.open[n-1].children) == 0 {
			b.open[n-1].text += string(t)
		}
	}
	return nil
}

// partial returns the root element built so far when parsing stopped early, or nil if no element opened.
func (b *treeBuilder) partial() *element {
	if len(b.open) > 0 {
		return b.open[0]
	}
	return nil
}

// parseXML parses an XML document from decoder, returning the partial tree built so far if reading hits errCapped.
func parseXML(decoder *xml.Decoder) (*element, error) {
	var tree treeBuilder
	var root *element
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			break
		}
		if errors.Is(err, errCapped) {
			if root == nil {
				root = tree.partial()
			}
			return root, err
		}
		if err != nil {
			return nil, err
		}
		if !tree.building() {
			switch t := token.(type) {
			case xml.StartElement:
				if root != nil {
					return nil, xmlError(decoder, "junk after document element")
				}
			case xml.CharData:
				if len(bytes.TrimSpace(t)) > 0 {
					return nil, xmlError(decoder, "text outside the document element")
				}
			}
		}
		if e := tree.take(token); e != nil {
			root = e
		}
	}
	if root == nil {
		return nil, xmlError(decoder, "no element found")
	}
	return root, nil
}

func xmlError(decoder *xml.Decoder, msg string) error {
	line, _ := decoder.InputPos()
	return &xml.SyntaxError{Msg: msg, Line: line}
}

// walk traverses e and its descendants in document order, skipping subtrees where visit returns false.
func (e *element) walk(visit func(*element) bool) {
	if e == nil || !visit(e) {
		return
	}
	for _, child := range e.children {
		child.walk(visit)
	}
}

// all returns e and all descendants matching (space, local) in document order.
func (e *element) all(space, local string) []*element {
	var found []*element
	e.walk(func(x *element) bool {
		if x.name.Space == space && x.name.Local == local {
			found = append(found, x)
		}
		return true
	})
	return found
}

// child returns the first direct child matching (space, local), or nil.
func (e *element) child(space, local string) *element {
	if e == nil {
		return nil
	}
	for _, c := range e.children {
		if c.name.Space == space && c.name.Local == local {
			return c
		}
	}
	return nil
}

// textOf returns e.text, or empty if e is nil.
func (e *element) textOf() string {
	if e == nil {
		return ""
	}
	return e.text
}

// attr returns the matching attribute value, or fallback if absent.
func (e *element) attr(space, local, fallback string) string {
	for _, a := range e.attrs {
		if a.Name.Space == space && a.Name.Local == local {
			return a.Value
		}
	}
	return fallback
}
