package apps

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

// plistMost bounds the Info.plist a bundle's version is read from.
const plistMost = 4 << 20

// errNoVersion reports a version source that names no version.
var errNoVersion = errors.New("The application's version source names no version.")

// versionKeys are the Info.plist keys a bundle's version is read from, in order.
var versionKeys = []string{"CFBundleShortVersionString", "CFBundleVersion"}

// plistVersion returns the version a macOS application bundle's Contents/Info.plist names, in its XML or binary form.
func plistVersion(bundle string) (string, error) {
	file, err := os.Open(filepath.Join(bundle, "Contents", "Info.plist"))
	if err != nil {
		return "", err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, plistMost+1))
	if err != nil {
		return "", err
	}
	if len(data) > plistMost {
		return "", errNoVersion
	}
	values := xmlStrings
	if bytes.HasPrefix(data, []byte("bplist00")) {
		values = binaryStrings
	}
	found := values(data)
	for _, key := range versionKeys {
		if value := strings.TrimSpace(found[key]); value != "" {
			return value, nil
		}
	}
	return "", errNoVersion
}

// xmlStrings returns the string values of the top dictionary of an XML property list, by key. Nested values are skipped.
func xmlStrings(data []byte) map[string]string {
	out := map[string]string{}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	for {
		token, err := decoder.Token()
		if err != nil {
			return out
		}
		if start, ok := token.(xml.StartElement); ok && start.Name.Local == "dict" {
			break
		}
	}
	key := ""
	for {
		token, err := decoder.Token()
		if err != nil {
			return out
		}
		switch element := token.(type) {
		case xml.EndElement:
			if element.Name.Local == "dict" {
				return out
			}
		case xml.StartElement:
			switch element.Name.Local {
			case "key":
				key = ""
				if decoder.DecodeElement(&key, &element) != nil {
					return out
				}
				continue
			case "string":
				var value string
				if decoder.DecodeElement(&value, &element) != nil {
					return out
				}
				if key != "" {
					out[key] = value
				}
			default:
				if decoder.Skip() != nil {
					return out
				}
			}
			key = ""
		}
	}
}

// binaryStrings returns the string values of the top dictionary of a binary property list (bplist00), by key. Every offset and length
// is checked against the data, since the file is the vendor's and untrusted.
func binaryStrings(data []byte) map[string]string {
	out := map[string]string{}
	size := uint64(len(data))
	if size < 8+32 {
		return out
	}
	trailer := data[size-32:]
	offsetSize, refSize := int(trailer[6]), int(trailer[7])
	count := binary.BigEndian.Uint64(trailer[8:16])
	top := binary.BigEndian.Uint64(trailer[16:24])
	table := binary.BigEndian.Uint64(trailer[24:32])
	if offsetSize < 1 || offsetSize > 8 || refSize < 1 || refSize > 8 || count == 0 || count > size || top >= count || table >= size ||
		table+count*uint64(offsetSize) > size-32 {
		return out
	}
	number := func(at uint64, width int) (uint64, bool) {
		if at > size || uint64(width) > size-at {
			return 0, false
		}
		var n uint64
		for _, b := range data[at : at+uint64(width)] {
			n = n<<8 | uint64(b)
		}
		return n, true
	}
	offset := func(ref uint64) (uint64, bool) {
		if ref >= count {
			return 0, false
		}
		at, ok := number(table+ref*uint64(offsetSize), offsetSize)
		return at, ok && at < size-32
	}
	// length returns the count an object's marker holds, read from the integer object after it when the marker's low half is 15, and
	// where the object's content starts.
	length := func(at uint64) (uint64, uint64, bool) {
		if low := uint64(data[at] & 0x0f); low != 0x0f {
			return low, at + 1, true
		}
		if at+1 >= size || data[at+1]>>4 != 0x1 || data[at+1]&0x0f > 3 {
			return 0, 0, false
		}
		width := 1 << (data[at+1] & 0x0f)
		n, ok := number(at+2, width)
		return n, at + 2 + uint64(width), ok && n <= size
	}
	text := func(ref uint64) (string, bool) {
		at, ok := offset(ref)
		if !ok {
			return "", false
		}
		n, start, ok := length(at)
		if !ok {
			return "", false
		}
		switch data[at] >> 4 {
		case 0x5:
			if start > size || n > size-start {
				return "", false
			}
			return string(data[start : start+n]), true
		case 0x6:
			if start > size || n > (size-start)/2 {
				return "", false
			}
			units := make([]uint16, n)
			for i := range units {
				units[i] = binary.BigEndian.Uint16(data[start+2*uint64(i):])
			}
			return string(utf16.Decode(units)), true
		}
		return "", false
	}
	at, ok := offset(top)
	if !ok || data[at]>>4 != 0xD {
		return out
	}
	n, start, ok := length(at)
	if !ok || start > size || n > (size-start)/(2*uint64(refSize)) {
		return out
	}
	for i := range n {
		keyRef, ok1 := number(start+i*uint64(refSize), refSize)
		valueRef, ok2 := number(start+(n+i)*uint64(refSize), refSize)
		if !ok1 || !ok2 {
			return out
		}
		key, ok := text(keyRef)
		if !ok {
			continue
		}
		if value, ok := text(valueRef); ok {
			out[key] = value
		}
	}
	return out
}
