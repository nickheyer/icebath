package document

import (
	"bytes"
	"compress/lzw"
	"compress/zlib"
	"encoding/ascii85"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	tifflzw "golang.org/x/image/tiff/lzw"
)

// Objects of a PDF as the splitter reads them, besides nil for null, bool, int64 and float64
type (
	pdfName   string
	pdfString []byte
	pdfArray  []any
	pdfDict   map[pdfName]any
	pdfRef    struct{ num, gen int }
	// A stream: its dictionary and its bytes as the file holds them, still encoded by its filters
	pdfStream struct {
		dict pdfDict
		raw  []byte
	}
)

// Deepest nesting of arrays and dictionaries, and of the page tree, the splitter reads
const pdfNesting = 256

// Where the file keeps an object: free, at an offset, or the index-th of an object stream
type xrefEntry struct {
	kind   int
	offset int
	index  int
}

// A PDF read as its objects: the newest entry of each object through every update of the file, the newest trailer, and what was read of
// it so far
type pdfFile struct {
	data    []byte
	entries map[int]xrefEntry
	trailer pdfDict
	cache   map[int]any
	// Objects being read, so an object that leads back to itself reads as null
	reading map[int]bool
	// The objects each object stream holds, read once
	streams map[int]map[int]any
	// Where a scan of the file found each object, made the first time an entry leads nowhere
	found map[int]int
}

// The pages of a PDF, each to be written as a file of its own that holds that page alone, for a reader that reads a whole document
type pdfSplit struct {
	file  *pdfFile
	pages []pdfDict
}

// The pages of the PDF in the bytes, read through its cross-reference tables or streams, every update of it followed back from the last;
// refused in words, as the end of a sentence, for a file locked with a password and one whose structure can't be read
func splitPDF(data []byte) (*pdfSplit, error) {
	f := &pdfFile{data: data, entries: map[int]xrefEntry{}, cache: map[int]any{}, reading: map[int]bool{}, streams: map[int]map[int]any{}}
	if err := f.load(); err != nil {
		return nil, err
	}
	if f.trailer["Encrypt"] != nil {
		return nil, errors.New("it is locked with a password")
	}
	pages, err := f.pageList()
	if err != nil {
		return nil, err
	}
	if len(pages) == 0 {
		return nil, errors.New("its page tree has no pages")
	}
	return &pdfSplit{file: f, pages: pages}, nil
}

// Pages of the PDF
func (s *pdfSplit) count() int { return len(s.pages) }

// A PDF that holds the page of the number, counted from 1, alone
func (s *pdfSplit) page(n int) []byte {
	return s.file.single(s.pages[n-1])
}

// Whether the byte is white space in a PDF
func pdfSpace(b byte) bool {
	return b == 0 || b == '\t' || b == '\n' || b == '\f' || b == '\r' || b == ' '
}

// Whether the byte ends a name or a keyword in a PDF
func pdfDelimiter(b byte) bool {
	return strings.IndexByte("()<>[]{}/%", b) >= 0
}

// Position past the white space and the comments from the position
func pdfSkip(data []byte, at int) int {
	for at < len(data) {
		switch c := data[at]; {
		case pdfSpace(c):
			at++
		case c == '%':
			for at < len(data) && data[at] != '\n' && data[at] != '\r' {
				at++
			}
		default:
			return at
		}
	}
	return at
}

// The keyword or number at the position, and the position past it
func pdfWord(data []byte, at int) (string, int) {
	start := at
	for at < len(data) && !pdfSpace(data[at]) && !pdfDelimiter(data[at]) {
		at++
	}
	return string(data[start:at]), at
}

// One object from the position, a reference where two whole numbers and R follow, and the position past it
func pdfParse(data []byte, at, depth int) (any, int, error) {
	if depth > pdfNesting {
		return nil, at, errors.New("its objects nest too deep")
	}
	at = pdfSkip(data, at)
	if at >= len(data) {
		return nil, at, errors.New("an object ends with the file")
	}
	switch c := data[at]; {
	case c == '/':
		return pdfReadName(data, at+1)
	case c == '(':
		return pdfReadLiteral(data, at+1)
	case c == '<' && at+1 < len(data) && data[at+1] == '<':
		dict := pdfDict{}
		at += 2
		for {
			at = pdfSkip(data, at)
			if at+1 < len(data) && data[at] == '>' && data[at+1] == '>' {
				return dict, at + 2, nil
			}
			key, next, err := pdfParse(data, at, depth+1)
			if err != nil {
				return nil, next, err
			}
			name, ok := key.(pdfName)
			if !ok {
				return nil, next, fmt.Errorf("a dictionary has a key that is not a name at byte %d", at)
			}
			value, after, err := pdfParse(data, next, depth+1)
			if err != nil {
				return nil, after, err
			}
			dict[name] = value
			at = after
		}
	case c == '<':
		end := bytes.IndexByte(data[at:], '>')
		if end < 0 {
			return nil, at, errors.New("a hex string has no end")
		}
		return pdfString(pdfHex(data[at+1 : at+end])), at + end + 1, nil
	case c == '[':
		array := pdfArray{}
		at++
		for {
			at = pdfSkip(data, at)
			if at < len(data) && data[at] == ']' {
				return array, at + 1, nil
			}
			value, next, err := pdfParse(data, at, depth+1)
			if err != nil {
				return nil, next, err
			}
			array = append(array, value)
			at = next
		}
	}
	w, next := pdfWord(data, at)
	switch w {
	case "":
		return nil, at, fmt.Errorf("byte %d is %q, which does not start an object", at, data[at])
	case "true", "false":
		return w == "true", next, nil
	case "null":
		return nil, next, nil
	}
	if n, err := strconv.ParseInt(w, 10, 64); err == nil {
		if n >= 0 {
			g, after := pdfWord(data, pdfSkip(data, next))
			if gen, err := strconv.Atoi(g); err == nil && gen >= 0 {
				if r, end := pdfWord(data, pdfSkip(data, after)); r == "R" {
					return pdfRef{num: int(n), gen: gen}, end, nil
				}
			}
		}
		return n, next, nil
	}
	if v, err := strconv.ParseFloat(w, 64); err == nil {
		return v, next, nil
	}
	return nil, at, fmt.Errorf("byte %d holds the keyword %q where an object should be", at, w)
}

// A name after its slash, each #xx its byte
func pdfReadName(data []byte, at int) (any, int, error) {
	var name []byte
	for at < len(data) && !pdfSpace(data[at]) && !pdfDelimiter(data[at]) {
		if data[at] == '#' && at+2 < len(data) {
			if b, err := hex.DecodeString(string(data[at+1 : at+3])); err == nil {
				name = append(name, b[0])
				at += 3
				continue
			}
		}
		name = append(name, data[at])
		at++
	}
	return pdfName(name), at, nil
}

// A literal string after its opening parenthesis: balanced parentheses kept, escapes read, a line end after a backslash dropped
func pdfReadLiteral(data []byte, at int) (any, int, error) {
	var out []byte
	open := 1
	for at < len(data) {
		c := data[at]
		at++
		switch c {
		case '(':
			open++
		case ')':
			if open--; open == 0 {
				return pdfString(out), at, nil
			}
		case '\\':
			if at >= len(data) {
				continue
			}
			e := data[at]
			at++
			switch e {
			case 'n':
				c = '\n'
			case 'r':
				c = '\r'
			case 't':
				c = '\t'
			case 'b':
				c = '\b'
			case 'f':
				c = '\f'
			case '\r':
				if at < len(data) && data[at] == '\n' {
					at++
				}
				continue
			case '\n':
				continue
			default:
				if e >= '0' && e <= '7' {
					v := int(e - '0')
					for k := 0; k < 2 && at < len(data) && data[at] >= '0' && data[at] <= '7'; k++ {
						v = v*8 + int(data[at]-'0')
						at++
					}
					c = byte(v)
				} else {
					c = e
				}
			}
		}
		out = append(out, c)
	}
	return nil, at, errors.New("a string has no end")
}

// Bytes of hex digits, white space left out, an odd last digit taken as followed by 0
func pdfHex(digits []byte) []byte {
	var clean []byte
	for _, d := range digits {
		if !pdfSpace(d) {
			clean = append(clean, d)
		}
	}
	if len(clean)%2 == 1 {
		clean = append(clean, '0')
	}
	out, _ := hex.DecodeString(string(clean))
	return out
}

// The object defined at the offset, "num gen obj" first, with its number. A stream with the bytes its length takes, resolved through the
// file where it is a reference, otherwise those up to endstream
func (f *pdfFile) objectAt(at int) (int, any, error) {
	data := f.data
	if at < 0 || at >= len(data) {
		return 0, nil, errors.New("an object lies past the end of the file")
	}
	w, next := pdfWord(data, pdfSkip(data, at))
	num, err := strconv.Atoi(w)
	if err != nil {
		return 0, nil, fmt.Errorf("no object starts at byte %d", at)
	}
	_, next = pdfWord(data, pdfSkip(data, next))
	if w, next = pdfWord(data, pdfSkip(data, next)); w != "obj" {
		return 0, nil, fmt.Errorf("no object starts at byte %d", at)
	}
	value, next, err := pdfParse(data, next, 0)
	if err != nil {
		return 0, nil, err
	}
	dict, ok := value.(pdfDict)
	w, after := pdfWord(data, pdfSkip(data, next))
	if !ok || w != "stream" {
		return num, value, nil
	}
	next = after
	switch {
	case next+1 < len(data) && data[next] == '\r' && data[next+1] == '\n':
		next += 2
	case next < len(data) && (data[next] == '\n' || data[next] == '\r'):
		next++
	}
	if length, ok := f.resolve(dict["Length"]).(int64); ok && length >= 0 && next+int(length) <= len(data) {
		if w, _ := pdfWord(data, pdfSkip(data, next+int(length))); w == "endstream" {
			return num, &pdfStream{dict: dict, raw: data[next : next+int(length)]}, nil
		}
	}
	end := bytes.Index(data[next:], []byte("endstream"))
	if end < 0 {
		return 0, nil, fmt.Errorf("the stream of object %d has no end", num)
	}
	raw := data[next : next+end]
	raw = bytes.TrimSuffix(raw, []byte("\n"))
	raw = bytes.TrimSuffix(raw, []byte("\r"))
	return num, &pdfStream{dict: dict, raw: raw}, nil
}

// The value itself, or the object a reference names, null for one the file does not hold
func (f *pdfFile) resolve(value any) any {
	if ref, ok := value.(pdfRef); ok {
		return f.object(ref.num)
	}
	return value
}

// The object of the number as the newest entry of the file places it, read once. One whose entry leads nowhere is looked for where a scan
// of the file finds it
func (f *pdfFile) object(num int) any {
	if value, ok := f.cache[num]; ok {
		return value
	}
	if f.reading[num] {
		return nil
	}
	f.reading[num] = true
	defer delete(f.reading, num)
	var value any
	switch entry := f.entries[num]; entry.kind {
	case 1:
		got, read, err := f.objectAt(entry.offset)
		if err != nil || got != num {
			if at, ok := f.scanned()[num]; ok {
				if got, read, err = f.objectAt(at); err != nil || got != num {
					read = nil
				}
			} else {
				read = nil
			}
		}
		value = read
	case 2:
		value = f.inStream(entry.offset, num)
	}
	f.cache[num] = value
	return value
}

// The object of the number in the object stream of the number given, null where it holds none
func (f *pdfFile) inStream(stream, num int) any {
	objects, read := f.streams[stream]
	if !read {
		objects = map[int]any{}
		f.streams[stream] = objects
		s, ok := f.object(stream).(*pdfStream)
		if !ok {
			return nil
		}
		data, err := f.decode(s)
		if err != nil {
			return nil
		}
		count, _ := f.resolve(s.dict["N"]).(int64)
		first, _ := f.resolve(s.dict["First"]).(int64)
		at := 0
		for range count {
			n, next := pdfWord(data, pdfSkip(data, at))
			o, after := pdfWord(data, pdfSkip(data, next))
			at = after
			number, err1 := strconv.Atoi(n)
			offset, err2 := strconv.Atoi(o)
			if err1 != nil || err2 != nil {
				break
			}
			if value, _, err := pdfParse(data, int(first)+offset, 0); err == nil {
				objects[number] = value
			}
		}
	}
	return objects[num]
}

// Where a scan of the whole file finds each object, the last definition of a number standing
func (f *pdfFile) scanned() map[int]int {
	if f.found != nil {
		return f.found
	}
	f.found = map[int]int{}
	for _, m := range objectHead.FindAllSubmatchIndex(f.data, -1) {
		if num, err := strconv.Atoi(string(f.data[m[2]:m[3]])); err == nil {
			f.found[num] = m[0]
		}
	}
	return f.found
}

// The start of an object's definition: its number and generation and obj, at the start of a line, lines ending in either kind of break
var objectHead = regexp.MustCompile(`(?m)(?:^|\r)[ \t]*(\d+)[ \t\r\n]+\d+[ \t\r\n]+obj\b`)

// Reads every cross-reference section from the one startxref names back through each /Prev, the newest entry of each object standing,
// and the trailer of the newest. A file whose sections can't be read has its objects found by a scan of it instead
func (f *pdfFile) load() error {
	at := bytes.LastIndex(f.data, []byte("startxref"))
	if at < 0 {
		return f.rebuild()
	}
	w, _ := pdfWord(f.data, pdfSkip(f.data, at+len("startxref")))
	offset, err := strconv.Atoi(w)
	if err != nil {
		return f.rebuild()
	}
	seen := map[int]bool{}
	for !seen[offset] {
		seen[offset] = true
		trailer, err := f.section(offset)
		if err != nil {
			return f.rebuild()
		}
		if f.trailer == nil {
			f.trailer = trailer
		}
		// A file of both kinds keeps the entries its update made in a stream beside the table
		if stream, ok := f.resolve(trailer["XRefStm"]).(int64); ok && !seen[int(stream)] {
			seen[int(stream)] = true
			if _, err := f.section(int(stream)); err != nil {
				return f.rebuild()
			}
		}
		prev, ok := f.resolve(trailer["Prev"]).(int64)
		if !ok {
			break
		}
		offset = int(prev)
	}
	if f.trailer["Root"] == nil {
		return f.rebuild()
	}
	return nil
}

// One cross-reference section: a table and its trailer, or a cross-reference stream, whose dictionary is its trailer. Entries the file's
// newer sections set already stand
func (f *pdfFile) section(offset int) (pdfDict, error) {
	data := f.data
	if offset < 0 || offset >= len(data) {
		return nil, errors.New("a cross-reference section lies past the end of the file")
	}
	at := pdfSkip(data, offset)
	if !bytes.HasPrefix(data[at:], []byte("xref")) {
		_, value, err := f.objectAt(at)
		if err != nil {
			return nil, err
		}
		s, ok := value.(*pdfStream)
		if !ok || s.dict["Type"] != pdfName("XRef") {
			return nil, fmt.Errorf("byte %d has no cross-reference section", offset)
		}
		return s.dict, f.xrefStream(s)
	}
	at += len("xref")
	for {
		w, next := pdfWord(data, pdfSkip(data, at))
		if w == "trailer" {
			value, _, err := pdfParse(data, next, 0)
			if err != nil {
				return nil, err
			}
			trailer, ok := value.(pdfDict)
			if !ok {
				return nil, errors.New("its trailer is not a dictionary")
			}
			return trailer, nil
		}
		start, err := strconv.Atoi(w)
		c, after := pdfWord(data, pdfSkip(data, next))
		count, err2 := strconv.Atoi(c)
		if err != nil || err2 != nil || start < 0 || count < 0 {
			return nil, fmt.Errorf("its cross-reference table is broken at byte %d", at)
		}
		at = after
		for i := range count {
			o, n1 := pdfWord(data, pdfSkip(data, at))
			g, n2 := pdfWord(data, pdfSkip(data, n1))
			k, n3 := pdfWord(data, pdfSkip(data, n2))
			at = n3
			off, err1 := strconv.Atoi(o)
			_, err2 := strconv.Atoi(g)
			if err1 != nil || err2 != nil || (k != "n" && k != "f") {
				return nil, fmt.Errorf("its cross-reference table is broken at byte %d", n1)
			}
			if _, known := f.entries[start+i]; known {
				continue
			}
			if k == "n" {
				f.entries[start+i] = xrefEntry{kind: 1, offset: off}
			} else {
				f.entries[start+i] = xrefEntry{}
			}
		}
	}
}

// The entries of a cross-reference stream, by its field widths and the ranges of objects its index names
func (f *pdfFile) xrefStream(s *pdfStream) error {
	data, err := f.decode(s)
	if err != nil {
		return err
	}
	widths, _ := f.resolve(s.dict["W"]).(pdfArray)
	if len(widths) != 3 {
		return errors.New("its cross-reference stream has no field widths")
	}
	w := make([]int, 3)
	for i, v := range widths {
		n, ok := f.resolve(v).(int64)
		if !ok || n < 0 || n > 8 {
			return errors.New("its cross-reference stream has invalid field widths")
		}
		w[i] = int(n)
	}
	size, _ := f.resolve(s.dict["Size"]).(int64)
	index := pdfArray{int64(0), size}
	if given, ok := f.resolve(s.dict["Index"]).(pdfArray); ok {
		index = given
	}
	field := func(at, width int) int {
		v := 0
		for _, b := range data[at : at+width] {
			v = v<<8 | int(b)
		}
		return v
	}
	row, at := w[0]+w[1]+w[2], 0
	for i := 0; i+1 < len(index); i += 2 {
		start, _ := f.resolve(index[i]).(int64)
		count, _ := f.resolve(index[i+1]).(int64)
		for k := range int(count) {
			if row == 0 || at+row > len(data) {
				return nil
			}
			kind := 1
			if w[0] > 0 {
				kind = field(at, w[0])
			}
			second, third := field(at+w[0], w[1]), field(at+w[0]+w[1], w[2])
			at += row
			num := int(start) + k
			if _, known := f.entries[num]; known {
				continue
			}
			switch kind {
			case 0:
				f.entries[num] = xrefEntry{}
			case 1:
				f.entries[num] = xrefEntry{kind: 1, offset: second}
			case 2:
				f.entries[num] = xrefEntry{kind: 2, offset: second, index: third}
			}
		}
	}
	return nil
}

// The objects of a file whose cross-reference sections can't be read, found by a scan of it: each definition, the last of a number
// standing, the objects of each object stream found, and the trailer: the last one written, otherwise the dictionary of the last
// cross-reference stream, otherwise one naming the catalog found
func (f *pdfFile) rebuild() error {
	f.entries, f.cache, f.streams, f.found, f.trailer = map[int]xrefEntry{}, map[int]any{}, map[int]map[int]any{}, nil, nil
	for num, at := range f.scanned() {
		f.entries[num] = xrefEntry{kind: 1, offset: at}
	}
	if len(f.entries) == 0 {
		return errors.New("its objects can't be found")
	}
	nums := make([]int, 0, len(f.entries))
	for num := range f.entries {
		nums = append(nums, num)
	}
	slices.Sort(nums)
	var xref pdfDict
	for _, num := range nums {
		if value, ok := f.object(num).(*pdfStream); ok {
			switch value.dict["Type"] {
			case pdfName("ObjStm"):
				data, err := f.decode(value)
				count, _ := f.resolve(value.dict["N"]).(int64)
				at := 0
				for range count {
					if err != nil {
						break
					}
					n, next := pdfWord(data, pdfSkip(data, at))
					o, after := pdfWord(data, pdfSkip(data, next))
					at = after
					inner, err1 := strconv.Atoi(n)
					_, err2 := strconv.Atoi(o)
					if err1 != nil || err2 != nil {
						break
					}
					if _, known := f.entries[inner]; !known {
						f.entries[inner] = xrefEntry{kind: 2, offset: num}
					}
				}
			case pdfName("XRef"):
				xref = value.dict
			}
		}
	}
	if at := bytes.LastIndex(f.data, []byte("trailer")); at >= 0 {
		if value, _, err := pdfParse(f.data, at+len("trailer"), 0); err == nil {
			if trailer, ok := value.(pdfDict); ok && trailer["Root"] != nil {
				f.trailer = trailer
			}
		}
	}
	if f.trailer == nil && xref != nil && xref["Root"] != nil {
		f.trailer = xref
	}
	if f.trailer == nil {
		for _, num := range nums {
			if d, ok := f.object(num).(pdfDict); ok && d["Type"] == pdfName("Catalog") {
				f.trailer = pdfDict{"Root": pdfRef{num: num}}
				break
			}
		}
	}
	if f.trailer == nil {
		return errors.New("it has no catalog")
	}
	return nil
}

// The bytes of a stream, its filters undone in order: Flate and LZW with their predictors, ASCIIHex and ASCII85; refused for a filter
// the splitter does not read
func (f *pdfFile) decode(s *pdfStream) ([]byte, error) {
	var filters []pdfName
	switch v := f.resolve(s.dict["Filter"]).(type) {
	case pdfName:
		filters = []pdfName{v}
	case pdfArray:
		for _, item := range v {
			if name, ok := f.resolve(item).(pdfName); ok {
				filters = append(filters, name)
			}
		}
	}
	var parms []pdfDict
	switch v := f.resolve(s.dict["DecodeParms"]).(type) {
	case pdfDict:
		parms = []pdfDict{v}
	case pdfArray:
		for _, item := range v {
			d, _ := f.resolve(item).(pdfDict)
			parms = append(parms, d)
		}
	}
	data := s.raw
	for i, filter := range filters {
		var parm pdfDict
		if i < len(parms) {
			parm = parms[i]
		}
		var err error
		switch filter {
		case "FlateDecode", "Fl":
			if data, err = pdfInflate(data); err == nil {
				data, err = f.predicted(data, parm)
			}
		case "LZWDecode", "LZW":
			early, ok := f.resolve(parm["EarlyChange"]).(int64)
			var reader io.ReadCloser
			if ok && early == 0 {
				reader = lzw.NewReader(bytes.NewReader(data), lzw.MSB, 8)
			} else {
				reader = tifflzw.NewReader(bytes.NewReader(data), tifflzw.MSB, 8)
			}
			data, err = io.ReadAll(reader)
			reader.Close()
			if err == nil {
				data, err = f.predicted(data, parm)
			}
		case "ASCIIHexDecode", "AHx":
			if end := bytes.IndexByte(data, '>'); end >= 0 {
				data = data[:end]
			}
			data = pdfHex(data)
		case "ASCII85Decode", "A85":
			data, err = pdfASCII85(data)
		default:
			return nil, fmt.Errorf("its structure is stored in streams with the %s filter, which icebath does not support", filter)
		}
		if err != nil {
			return nil, fmt.Errorf("a structure stream could not be read: %w", err)
		}
	}
	return data, nil
}

// The bytes a zlib stream holds, what came of a stream cut short kept
func pdfInflate(data []byte) ([]byte, error) {
	reader, err := zlib.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	out, err := io.ReadAll(reader)
	if err != nil && len(out) > 0 && (errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, zlib.ErrChecksum)) {
		return out, nil
	}
	return out, err
}

// The bytes of ASCII85 text, its white space and the ~> that ends it left out, z standing for four zero bytes
func pdfASCII85(data []byte) ([]byte, error) {
	var clean []byte
	for _, b := range data {
		if !pdfSpace(b) {
			clean = append(clean, b)
		}
	}
	clean = bytes.TrimPrefix(clean, []byte("<~"))
	if end := bytes.Index(clean, []byte("~>")); end >= 0 {
		clean = clean[:end]
	}
	// Five characters make four bytes and a z alone makes four, and the decoder stops without a word once it has no room for four more
	zeros := bytes.Count(clean, []byte("z"))
	out := make([]byte, (len(clean)-zeros)*4/5+zeros*4+8)
	n, _, err := ascii85.Decode(out, clean, true)
	return out[:n], err
}

// The rows of decoded bytes with the predictor of the parameters undone: TIFF's 2 for bytes of eight bits, PNG's 10 to 15 by the filter
// byte that leads each row
func (f *pdfFile) predicted(data []byte, parm pdfDict) ([]byte, error) {
	predictor, _ := f.resolve(parm["Predictor"]).(int64)
	if predictor <= 1 {
		return data, nil
	}
	number := func(key pdfName, otherwise int64) int {
		if v, ok := f.resolve(parm[key]).(int64); ok && v > 0 {
			return int(v)
		}
		return int(otherwise)
	}
	colors, bits, columns := number("Colors", 1), number("BitsPerComponent", 8), number("Columns", 1)
	pixel := max(1, colors*bits/8)
	row := (colors*bits*columns + 7) / 8
	if predictor == 2 {
		if bits != 8 {
			return nil, errors.New("its TIFF predictor uses components that are not bytes")
		}
		out := slices.Clone(data)
		for start := 0; start+row <= len(out); start += row {
			for i := start + pixel; i < start+row; i++ {
				out[i] += out[i-pixel]
			}
		}
		return out, nil
	}
	var out []byte
	prior := make([]byte, row)
	for at := 0; at+1 <= len(data); at += row + 1 {
		kind := data[at]
		line := make([]byte, row)
		copy(line, data[at+1:min(at+1+row, len(data))])
		for i := range line {
			var left, up, upLeft byte
			if i >= pixel {
				left, upLeft = line[i-pixel], prior[i-pixel]
			}
			up = prior[i]
			switch kind {
			case 1:
				line[i] += left
			case 2:
				line[i] += up
			case 3:
				line[i] += byte((int(left) + int(up)) / 2)
			case 4:
				line[i] += paeth(left, up, upLeft)
			}
		}
		out = append(out, line...)
		prior = line
	}
	return out, nil
}

// The neighbour PNG's Paeth filter predicts a byte from
func paeth(a, b, c byte) byte {
	p := int(a) + int(b) - int(c)
	pa, pb, pc := distance(p, a), distance(p, b), distance(p, c)
	switch {
	case pa <= pb && pa <= pc:
		return a
	case pb <= pc:
		return b
	}
	return c
}

// How far the prediction lies from a neighbour
func distance(p int, neighbour byte) int {
	if d := p - int(neighbour); d >= 0 {
		return d
	}
	return int(neighbour) - p
}

// Keys of a page that a node of the page tree above it gives the page when the page gives none of its own
var pageInherits = []pdfName{"Resources", "MediaBox", "CropBox", "Rotate"}

// The pages of the file in order, each with what it inherits from the nodes above it, by a walk of the page tree from the catalog that
// takes each node once
func (f *pdfFile) pageList() ([]pdfDict, error) {
	root, ok := f.resolve(f.trailer["Root"]).(pdfDict)
	if !ok {
		return nil, errors.New("it has no catalog")
	}
	tree, ok := f.resolve(root["Pages"]).(pdfDict)
	if !ok {
		return nil, errors.New("it has no page tree")
	}
	var pages []pdfDict
	seen := map[int]bool{}
	var walk func(node, given pdfDict, depth int)
	walk = func(node, given pdfDict, depth int) {
		if depth > pdfNesting {
			return
		}
		passed := pdfDict{}
		for _, key := range pageInherits {
			if value, ok := node[key]; ok && value != nil {
				passed[key] = value
			} else if value, ok := given[key]; ok {
				passed[key] = value
			}
		}
		kids, isTree := f.resolve(node["Kids"]).(pdfArray)
		if node["Type"] == pdfName("Page") || node["Type"] != pdfName("Pages") && !isTree {
			page := pdfDict{}
			for key, value := range node {
				page[key] = value
			}
			for key, value := range passed {
				page[key] = value
			}
			pages = append(pages, page)
			return
		}
		for _, kid := range kids {
			if ref, ok := kid.(pdfRef); ok {
				if seen[ref.num] {
					continue
				}
				seen[ref.num] = true
			}
			if child, ok := f.resolve(kid).(pdfDict); ok {
				walk(child, passed, depth+1)
			}
		}
	}
	walk(tree, pdfDict{}, 0)
	return pages, nil
}

// Keys of a page written into its file of its own: what a reader of its text needs, never its links to other pages
var pageKeeps = []pdfName{"Resources", "MediaBox", "CropBox", "Rotate", "UserUnit", "Contents"}

// Copies objects of the file into a file of one page, each under a number of its own
type pdfCopy struct {
	file    *pdfFile
	numbers map[int]int
	objects map[int]any
	next    int
}

// A PDF of the page alone: its catalog, its page tree of one, the page with what it reaches through its contents and resources, a page or
// a page tree any of them points to left out, and a fresh cross-reference table
func (f *pdfFile) single(page pdfDict) []byte {
	c := &pdfCopy{file: f, numbers: map[int]int{}, objects: map[int]any{}, next: 4}
	out := pdfDict{"Type": pdfName("Page"), "Parent": pdfRef{num: 2}}
	for _, key := range pageKeeps {
		if value, ok := page[key]; ok && value != nil {
			out[key] = c.copy(value)
		}
	}
	if out["MediaBox"] == nil {
		out["MediaBox"] = pdfArray{int64(0), int64(0), int64(612), int64(792)}
	}
	if out["Resources"] == nil {
		out["Resources"] = pdfDict{}
	}
	c.objects[1] = pdfDict{"Type": pdfName("Catalog"), "Pages": pdfRef{num: 2}}
	c.objects[2] = pdfDict{"Type": pdfName("Pages"), "Kids": pdfArray{pdfRef{num: 3}}, "Count": int64(1)}
	c.objects[3] = out
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	// A comment of bytes past ASCII, which tells a reader the file holds binary data
	b.Write([]byte{'%', 0xE2, 0xE3, 0xCF, 0xD3, '\n'})
	offsets := make([]int, c.next)
	for n := 1; n < c.next; n++ {
		offsets[n] = b.Len()
		b.WriteString(strconv.Itoa(n) + " 0 obj\n")
		pdfWrite(&b, c.objects[n])
		b.WriteString("\nendobj\n")
	}
	table := b.Len()
	b.WriteString("xref\n0 " + strconv.Itoa(c.next) + "\n0000000000 65535 f \n")
	for n := 1; n < c.next; n++ {
		fmt.Fprintf(&b, "%010d 00000 n \n", offsets[n])
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", c.next, table)
	return b.Bytes()
}

// The value as the file of one page holds it: each object it reaches copied once under a number of its own, a page or a page tree left
// out as null, a stream with the length of its bytes
func (c *pdfCopy) copy(value any) any {
	switch v := value.(type) {
	case pdfRef:
		if n, ok := c.numbers[v.num]; ok {
			return pdfRef{num: n}
		}
		target := c.file.object(v.num)
		if d, ok := target.(pdfDict); ok && (d["Type"] == pdfName("Page") || d["Type"] == pdfName("Pages")) {
			return nil
		}
		n := c.next
		c.next++
		c.numbers[v.num] = n
		c.objects[n] = c.copy(target)
		return pdfRef{num: n}
	case pdfDict:
		out := pdfDict{}
		for key, item := range v {
			out[key] = c.copy(item)
		}
		return out
	case pdfArray:
		out := make(pdfArray, len(v))
		for i, item := range v {
			out[i] = c.copy(item)
		}
		return out
	case *pdfStream:
		dict, _ := c.copy(v.dict).(pdfDict)
		dict["Length"] = int64(len(v.raw))
		return &pdfStream{dict: dict, raw: v.raw}
	}
	return value
}

// Writes the value as a PDF writes it: a string in hex, a name with each byte that is no regular character as #xx, a dictionary's keys in
// order
func pdfWrite(b *bytes.Buffer, value any) {
	switch v := value.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		b.WriteString(strconv.FormatBool(v))
	case int64:
		b.WriteString(strconv.FormatInt(v, 10))
	case float64:
		b.WriteString(strconv.FormatFloat(v, 'f', -1, 64))
	case pdfName:
		b.WriteByte('/')
		for i := 0; i < len(v); i++ {
			if c := v[i]; c <= ' ' || c > '~' || c == '#' || pdfDelimiter(c) {
				fmt.Fprintf(b, "#%02X", c)
			} else {
				b.WriteByte(c)
			}
		}
	case pdfString:
		b.WriteString("<" + hex.EncodeToString(v) + ">")
	case pdfArray:
		b.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				b.WriteByte(' ')
			}
			pdfWrite(b, item)
		}
		b.WriteByte(']')
	case pdfDict:
		keys := make([]pdfName, 0, len(v))
		for key := range v {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		b.WriteString("<<")
		for _, key := range keys {
			b.WriteByte(' ')
			pdfWrite(b, key)
			b.WriteByte(' ')
			pdfWrite(b, v[key])
		}
		b.WriteString(" >>")
	case pdfRef:
		b.WriteString(strconv.Itoa(v.num) + " " + strconv.Itoa(v.gen) + " R")
	case *pdfStream:
		pdfWrite(b, v.dict)
		b.WriteString("\nstream\n")
		b.Write(v.raw)
		b.WriteString("\nendstream")
	}
}
