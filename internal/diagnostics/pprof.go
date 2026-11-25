package diagnostics

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protowire"
)

// Fields of the message of a whole profile in the format of pprof, profile.proto of github.com/google/pprof, by their numbers
const (
	profileSampleType    = 1
	profileSample        = 2
	profileMapping       = 3
	profileLocation      = 4
	profileFunction      = 5
	profileStrings       = 6
	profileDropFrames    = 7
	profileKeepFrames    = 8
	profileTime          = 9
	profileDuration      = 10
	profilePeriodType    = 11
	profilePeriod        = 12
	profileComment       = 13
	profileDefaultSample = 14
	profileDocURL        = 15
)

// A type of value of the format: the indexes of its type and unit in the strings
type valueType struct {
	kind, unit int64
}

// A label of a sample
type label struct {
	key, str, num, unit int64
}

// A sample: where it was taken, its values and its labels
type sample struct {
	locations []uint64
	values    []int64
	labels    []label
}

// A mapping of the memory of the program
type mapping struct {
	id, start, limit, offset uint64
	file, build              int64
	functions, files, lines  bool
	inlines                  bool
}

// A line of a location
type line struct {
	function   uint64
	line, from int64
}

// A place in the code
type location struct {
	id, mapping, address uint64
	lines                []line
	folded               bool
}

// A function
type function struct {
	id                         uint64
	name, system, file, starts int64
}

// One profile as read: its tables with the indexes and ids of its own
type profile struct {
	types                   []valueType
	samples                 []sample
	mappings                []mapping
	locations               []location
	functions               []function
	strings                 []string
	drop, keep, defaultType int64
	time, duration, period  int64
	periodType              valueType
	comments                []int64
	doc                     int64
}

// Profiles of pprof added up one after another into one: each string, function, mapping and location kept once, the values of samples
// taken at the same place with the same labels summed, the time of the first and the durations of all
type merger struct {
	into    profile
	started bool
	// Where each string, function, mapping, location and sample of the profile added up is, by what tells it from the others
	stringAt   map[string]int64
	functionAt map[function]uint64
	mappingAt  map[mapping]uint64
	locationAt map[string]int
	sampleAt   map[string]int
}

func newMerger() *merger {
	return &merger{into: profile{strings: []string{""}}, stringAt: map[string]int64{"": 0}, functionAt: map[function]uint64{},
		mappingAt: map[mapping]uint64{}, locationAt: map[string]int{}, sampleAt: map[string]int{}}
}

// Adds one profile as the runtime wrote it, gzipped or not
func (m *merger) add(data []byte) error {
	if len(data) >= 2 && data[0] == 0x1f && data[1] == 0x8b {
		reader, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return err
		}
		if data, err = io.ReadAll(reader); err != nil {
			return err
		}
	}
	var p profile
	if err := p.read(data); err != nil {
		return fmt.Errorf("a part of the CPU profile does not read: %w", err)
	}
	text := func(i int64) int64 {
		if i <= 0 || int(i) >= len(p.strings) {
			return 0
		}
		return m.text(p.strings[i])
	}
	kind := func(v valueType) valueType { return valueType{kind: text(v.kind), unit: text(v.unit)} }
	if !m.started {
		m.started = true
		for _, t := range p.types {
			m.into.types = append(m.into.types, kind(t))
		}
		m.into.periodType, m.into.period, m.into.time = kind(p.periodType), p.period, p.time
		m.into.drop, m.into.keep, m.into.defaultType, m.into.doc = text(p.drop), text(p.keep), text(p.defaultType), text(p.doc)
		for _, comment := range p.comments {
			m.into.comments = append(m.into.comments, text(comment))
		}
	}
	m.into.duration += p.duration
	functions := map[uint64]uint64{}
	for _, f := range p.functions {
		key := function{name: text(f.name), system: text(f.system), file: text(f.file), starts: f.starts}
		id, ok := m.functionAt[key]
		if !ok {
			id = uint64(len(m.into.functions) + 1)
			kept := key
			kept.id = id
			m.into.functions = append(m.into.functions, kept)
			m.functionAt[key] = id
		}
		functions[f.id] = id
	}
	mappings := map[uint64]uint64{}
	for _, mp := range p.mappings {
		key := mp
		key.id, key.file, key.build = 0, text(mp.file), text(mp.build)
		id, ok := m.mappingAt[key]
		if !ok {
			id = uint64(len(m.into.mappings) + 1)
			kept := key
			kept.id = id
			m.into.mappings = append(m.into.mappings, kept)
			m.mappingAt[key] = id
		}
		mappings[mp.id] = id
	}
	locations := map[uint64]uint64{}
	for _, l := range p.locations {
		kept := location{mapping: mappings[l.mapping], address: l.address, folded: l.folded}
		for _, ln := range l.lines {
			kept.lines = append(kept.lines, line{function: functions[ln.function], line: ln.line, from: ln.from})
		}
		key := locationKey(kept)
		at, ok := m.locationAt[key]
		if !ok {
			kept.id = uint64(len(m.into.locations) + 1)
			at = len(m.into.locations)
			m.into.locations = append(m.into.locations, kept)
			m.locationAt[key] = at
		}
		locations[l.id] = m.into.locations[at].id
	}
	for _, s := range p.samples {
		kept := sample{values: slices.Clone(s.values)}
		for _, id := range s.locations {
			kept.locations = append(kept.locations, locations[id])
		}
		for _, lb := range s.labels {
			kept.labels = append(kept.labels, label{key: text(lb.key), str: text(lb.str), num: lb.num, unit: text(lb.unit)})
		}
		key := sampleKey(kept)
		at, ok := m.sampleAt[key]
		if !ok {
			m.sampleAt[key] = len(m.into.samples)
			m.into.samples = append(m.into.samples, kept)
			continue
		}
		into := &m.into.samples[at]
		for i := range min(len(into.values), len(kept.values)) {
			into.values[i] += kept.values[i]
		}
	}
	return nil
}

// Index of a string in the profile added up, kept the first time it comes
func (m *merger) text(s string) int64 {
	if at, ok := m.stringAt[s]; ok {
		return at
	}
	at := int64(len(m.into.strings))
	m.into.strings = append(m.into.strings, s)
	m.stringAt[s] = at
	return at
}

// What tells a location from another: its mapping, address, lines and whether they are folded
func locationKey(l location) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d|%d|%t", l.mapping, l.address, l.folded)
	for _, ln := range l.lines {
		fmt.Fprintf(&b, "|%d:%d:%d", ln.function, ln.line, ln.from)
	}
	return b.String()
}

// What tells a sample from another: where it was taken and its labels
func sampleKey(s sample) string {
	var b strings.Builder
	for _, id := range s.locations {
		b.WriteString(strconv.FormatUint(id, 10))
		b.WriteByte(',')
	}
	for _, lb := range s.labels {
		fmt.Fprintf(&b, "|%d=%d/%d/%d", lb.key, lb.str, lb.num, lb.unit)
	}
	return b.String()
}

// The profile added up, gzipped, as pprof reads it
func (m *merger) encode() ([]byte, error) {
	var out bytes.Buffer
	writer := gzip.NewWriter(&out)
	if _, err := writer.Write(m.into.write()); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Each field of a message: the value of a number in v, that of a message, a string or packed numbers in data
func fields(b []byte, each func(num protowire.Number, typ protowire.Type, v uint64, data []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		var v uint64
		var data []byte
		switch typ {
		case protowire.VarintType:
			v, n = protowire.ConsumeVarint(b)
		case protowire.BytesType:
			data, n = protowire.ConsumeBytes(b)
		case protowire.Fixed64Type:
			v, n = protowire.ConsumeFixed64(b)
		case protowire.Fixed32Type:
			var v32 uint32
			v32, n = protowire.ConsumeFixed32(b)
			v = uint64(v32)
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
		}
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if err := each(num, typ, v, data); err != nil {
			return err
		}
	}
	return nil
}

// The numbers of a repeated field, one written alone or several packed
func numbers(typ protowire.Type, v uint64, data []byte) ([]uint64, error) {
	if typ != protowire.BytesType {
		return []uint64{v}, nil
	}
	var out []uint64
	for len(data) > 0 {
		n, size := protowire.ConsumeVarint(data)
		if size < 0 {
			return nil, protowire.ParseError(size)
		}
		out = append(out, n)
		data = data[size:]
	}
	return out, nil
}

// The numbers of the fields of a message of numbers alone, by the field, such as a value type, a label, a line or a function
func scalars(data []byte) (map[protowire.Number]uint64, error) {
	out := map[protowire.Number]uint64{}
	err := fields(data, func(num protowire.Number, _ protowire.Type, v uint64, _ []byte) error {
		out[num] = v
		return nil
	})
	return out, err
}

// Reads a profile of the format
func (p *profile) read(b []byte) error {
	return fields(b, func(num protowire.Number, typ protowire.Type, v uint64, data []byte) error {
		switch num {
		case profileSampleType, profilePeriodType:
			got, err := scalars(data)
			t := valueType{kind: int64(got[1]), unit: int64(got[2])}
			if num == profileSampleType {
				p.types = append(p.types, t)
			} else {
				p.periodType = t
			}
			return err
		case profileSample:
			var s sample
			err := fields(data, func(num protowire.Number, typ protowire.Type, v uint64, data []byte) error {
				switch num {
				case 1:
					ids, err := numbers(typ, v, data)
					s.locations = append(s.locations, ids...)
					return err
				case 2:
					values, err := numbers(typ, v, data)
					for _, value := range values {
						s.values = append(s.values, int64(value))
					}
					return err
				case 3:
					got, err := scalars(data)
					s.labels = append(s.labels, label{key: int64(got[1]), str: int64(got[2]), num: int64(got[3]), unit: int64(got[4])})
					return err
				}
				return nil
			})
			p.samples = append(p.samples, s)
			return err
		case profileMapping:
			got, err := scalars(data)
			p.mappings = append(p.mappings, mapping{id: got[1], start: got[2], limit: got[3], offset: got[4], file: int64(got[5]),
				build: int64(got[6]), functions: got[7] != 0, files: got[8] != 0, lines: got[9] != 0, inlines: got[10] != 0})
			return err
		case profileLocation:
			var l location
			err := fields(data, func(num protowire.Number, _ protowire.Type, v uint64, data []byte) error {
				switch num {
				case 1:
					l.id = v
				case 2:
					l.mapping = v
				case 3:
					l.address = v
				case 4:
					got, err := scalars(data)
					l.lines = append(l.lines, line{function: got[1], line: int64(got[2]), from: int64(got[3])})
					return err
				case 5:
					l.folded = v != 0
				}
				return nil
			})
			p.locations = append(p.locations, l)
			return err
		case profileFunction:
			got, err := scalars(data)
			p.functions = append(p.functions, function{id: got[1], name: int64(got[2]), system: int64(got[3]), file: int64(got[4]),
				starts: int64(got[5])})
			return err
		case profileStrings:
			p.strings = append(p.strings, string(data))
		case profileDropFrames:
			p.drop = int64(v)
		case profileKeepFrames:
			p.keep = int64(v)
		case profileTime:
			p.time = int64(v)
		case profileDuration:
			p.duration = int64(v)
		case profilePeriod:
			p.period = int64(v)
		case profileComment:
			comments, err := numbers(typ, v, data)
			for _, comment := range comments {
				p.comments = append(p.comments, int64(comment))
			}
			return err
		case profileDefaultSample:
			p.defaultType = int64(v)
		case profileDocURL:
			p.doc = int64(v)
		}
		return nil
	})
}

// Appends a number to a message, nothing for zero as the format leaves it out
func appendNumber(b []byte, num protowire.Number, v uint64) []byte {
	if v == 0 {
		return b
	}
	return protowire.AppendVarint(protowire.AppendTag(b, num, protowire.VarintType), v)
}

// Appends a message, a string or packed numbers to a message
func appendMessage(b []byte, num protowire.Number, body []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, num, protowire.BytesType), body)
}

// Appends repeated numbers packed, nothing for none
func appendPacked(b []byte, num protowire.Number, values []uint64) []byte {
	if len(values) == 0 {
		return b
	}
	var body []byte
	for _, v := range values {
		body = protowire.AppendVarint(body, v)
	}
	return appendMessage(b, num, body)
}

// One for true, as the format writes a flag
func bit(on bool) uint64 {
	if on {
		return 1
	}
	return 0
}

// A value type as the format writes it
func (t valueType) write() []byte {
	return appendNumber(appendNumber(nil, 1, uint64(t.kind)), 2, uint64(t.unit))
}

// The profile in the format, every number of a repeated field packed as pprof writes it
func (p *profile) write() []byte {
	var b []byte
	for _, t := range p.types {
		b = appendMessage(b, profileSampleType, t.write())
	}
	for _, s := range p.samples {
		values := make([]uint64, len(s.values))
		for i, value := range s.values {
			values[i] = uint64(value)
		}
		body := appendPacked(appendPacked(nil, 1, s.locations), 2, values)
		for _, lb := range s.labels {
			body = appendMessage(body, 3, appendNumber(appendNumber(appendNumber(appendNumber(nil, 1, uint64(lb.key)), 2, uint64(lb.str)), 3,
				uint64(lb.num)), 4, uint64(lb.unit)))
		}
		b = appendMessage(b, profileSample, body)
	}
	for _, mp := range p.mappings {
		body := appendNumber(appendNumber(appendNumber(appendNumber(nil, 1, mp.id), 2, mp.start), 3, mp.limit), 4, mp.offset)
		body = appendNumber(appendNumber(body, 5, uint64(mp.file)), 6, uint64(mp.build))
		body = appendNumber(appendNumber(body, 7, bit(mp.functions)), 8, bit(mp.files))
		body = appendNumber(appendNumber(body, 9, bit(mp.lines)), 10, bit(mp.inlines))
		b = appendMessage(b, profileMapping, body)
	}
	for _, l := range p.locations {
		body := appendNumber(appendNumber(appendNumber(nil, 1, l.id), 2, l.mapping), 3, l.address)
		for _, ln := range l.lines {
			body = appendMessage(body, 4, appendNumber(appendNumber(appendNumber(nil, 1, ln.function), 2, uint64(ln.line)), 3, uint64(ln.from)))
		}
		b = appendMessage(b, profileLocation, appendNumber(body, 5, bit(l.folded)))
	}
	for _, f := range p.functions {
		body := appendNumber(appendNumber(appendNumber(nil, 1, f.id), 2, uint64(f.name)), 3, uint64(f.system))
		b = appendMessage(b, profileFunction, appendNumber(appendNumber(body, 4, uint64(f.file)), 5, uint64(f.starts)))
	}
	for _, s := range p.strings {
		b = protowire.AppendString(protowire.AppendTag(b, profileStrings, protowire.BytesType), s)
	}
	b = appendNumber(appendNumber(b, profileDropFrames, uint64(p.drop)), profileKeepFrames, uint64(p.keep))
	b = appendNumber(appendNumber(b, profileTime, uint64(p.time)), profileDuration, uint64(p.duration))
	b = appendMessage(b, profilePeriodType, p.periodType.write())
	b = appendNumber(b, profilePeriod, uint64(p.period))
	comments := make([]uint64, len(p.comments))
	for i, comment := range p.comments {
		comments[i] = uint64(comment)
	}
	b = appendPacked(b, profileComment, comments)
	return appendNumber(appendNumber(b, profileDefaultSample, uint64(p.defaultType)), profileDocURL, uint64(p.doc))
}
