package heic

import (
	"encoding/binary"
	"math"
)

// maxSeqSamples caps sample and chunk table sizes parsed from ISO-BMFF sequence headers, and the frames DecodeAll decodes.
const maxSeqSamples = 65536

// maxSequenceBytes bounds the NRGBA frames DecodeAll returns from an image sequence with libheif.
const maxSequenceBytes = 4 << 30

type seqSample struct {
	offset int64
	size   int64
}

// seqInfo holds the dimensions, configuration status, and sample locations for the first visual track.
type seqInfo struct {
	width, height int
	configured    bool
	samples       []seqSample
}

// parseSequence extracts the first visual (pict) track's sample table from the moov box.
// Only the first visual track is read (matching libheif), so crafted files cannot force parsing of many tracks.
func parseSequence(data []byte) (*seqInfo, bool) {
	var info *seqInfo

	eachBox(data, func(typ string, moov []byte) bool {
		if typ != "moov" {
			return true
		}
		eachBox(moov, func(typ string, trak []byte) bool {
			if typ != "trak" {
				return true
			}
			ti, pict := parseTrak(trak, data)
			if !pict {
				return true
			}
			info = ti
			return false
		})
		return false
	})

	if info == nil || len(info.samples) == 0 || !info.configured {
		return nil, false
	}

	return info, true
}

// parseTrak reads a track's sample table and reports whether the track is visual (pict).
// It returns a nil seqInfo if a visual track lacks usable sample sizes or chunk offsets, reading only the first box per type.
func parseTrak(trak, data []byte) (*seqInfo, bool) {
	info := &seqInfo{}
	isPict := false

	var stbl []byte

	eachBox(trak, func(typ string, mdia []byte) bool {
		if typ != "mdia" {
			return true
		}
		eachBox(mdia, func(typ string, p []byte) bool {
			switch typ {
			case "hdlr":
				if len(p) >= 12 && string(p[8:12]) == "pict" {
					isPict = true
				}
			case "minf":
				eachBox(p, func(typ string, q []byte) bool {
					if typ == "stbl" {
						stbl = q
						return false
					}
					return true
				})
			}
			return true
		})
		return false
	})

	if !isPict {
		return nil, false
	}
	if stbl == nil {
		return nil, true
	}

	var sizes []int64
	var chunks []int64
	var stsc []int

	read := map[string]bool{}
	eachBox(stbl, func(typ string, p []byte) bool {
		kind := typ
		if typ == "co64" {
			kind = "stco"
		}
		if read[kind] {
			return true
		}
		read[kind] = true

		switch typ {
		case "stsd":
			parseStsd(p, info)
		case "stsz":
			sizes = parseStsz(p)
		case "stco":
			chunks = parseOffsets(p, 4)
		case "co64":
			chunks = parseOffsets(p, 8)
		case "stsc":
			stsc = parseStsc(p)
		}
		return true
	})

	if len(sizes) == 0 || len(chunks) == 0 {
		return nil, true
	}

	info.samples = sampleOffsets(chunks, stsc, sizes)

	return info, true
}

// parseStsd reads the visual sample entry's dimensions and its hvcC decoder configuration.
func parseStsd(p []byte, info *seqInfo) {
	if len(p) < 16 {
		return
	}

	entry := p[8:]
	if len(entry) < 8 {
		return
	}
	entry = entry[8:] // skip sample entry box size + type

	if len(entry) >= 28 {
		info.width = int(binary.BigEndian.Uint16(entry[24:26]))
		info.height = int(binary.BigEndian.Uint16(entry[26:28]))
	}
	if len(entry) < 78 {
		return
	}

	eachBox(entry[78:], func(typ string, b []byte) bool {
		if typ == "hvcC" {
			info.configured = parseHvcC(b)
			return false
		}
		return true
	})
}

// parseHvcC reports whether an hvcC box contains at least one non-empty parameter set NAL unit within its bounds.
// Array and NAL counts are validated against the remaining box length before iteration.
func parseHvcC(b []byte) bool {
	if len(b) < 23 {
		return false
	}

	numArrays := int(b[22])
	off := 23
	if numArrays > (len(b)-off)/3 {
		return false
	}

	found := false
	for a := 0; a < numArrays; a++ {
		if off > len(b)-3 {
			return false
		}
		numNalus := int(binary.BigEndian.Uint16(b[off+1 : off+3]))
		off += 3
		if numNalus > (len(b)-off)/2 {
			return false
		}

		for n := 0; n < numNalus; n++ {
			if off > len(b)-2 {
				return false
			}
			l := int(binary.BigEndian.Uint16(b[off : off+2]))
			off += 2
			if l > len(b)-off {
				return false
			}
			found = found || l > 0
			off += l
		}
	}

	return found
}

// parseStsz returns each sample's size from an stsz box, capping uniform expansion at maxSeqSamples
// and reading table entries only up to the end of the box.
func parseStsz(p []byte) []int64 {
	if len(p) < 12 {
		return nil
	}

	uniform := binary.BigEndian.Uint32(p[4:8])
	rawN := uint64(binary.BigEndian.Uint32(p[8:12]))
	if uniform != 0 {
		if rawN > maxSeqSamples {
			return nil
		}
		out := make([]int64, int(rawN))
		for i := range out {
			out[i] = int64(uniform)
		}
		return out
	}

	maxEntries := uint64(len(p)-12) / 4
	n := int(min(rawN, maxEntries, maxSeqSamples))
	out := make([]int64, n)
	off := 12
	for i := 0; i < n; i++ {
		out[i] = int64(binary.BigEndian.Uint32(p[off : off+4]))
		off += 4
	}

	return out
}

// parseOffsets returns the chunk offsets from an stco (sz=4) or co64 (sz=8) box within the box bounds.
func parseOffsets(p []byte, sz int) []int64 {
	if len(p) < 8 || sz <= 0 {
		return nil
	}

	rawN := uint64(binary.BigEndian.Uint32(p[4:8]))
	maxEntries := uint64(len(p)-8) / uint64(sz)
	n := int(min(rawN, maxEntries, maxSeqSamples))
	out := make([]int64, 0, n)
	off := 8
	for i := 0; i < n; i++ {
		if sz == 8 {
			v := binary.BigEndian.Uint64(p[off : off+8])
			if v > math.MaxInt64 {
				return nil
			}
			out = append(out, int64(v))
		} else {
			out = append(out, int64(binary.BigEndian.Uint32(p[off:off+4])))
		}
		off += sz
	}

	return out
}

// parseStsc returns the sample-to-chunk table as flat [first_chunk, samples_per_chunk] pairs.
// It stops at the first entry where first_chunk does not strictly increase so runs never overlap.
func parseStsc(p []byte) []int {
	if len(p) < 8 {
		return nil
	}

	rawN := uint64(binary.BigEndian.Uint32(p[4:8]))
	maxEntries := uint64(len(p)-8) / 12
	n := int(min(rawN, maxEntries, maxSeqSamples))
	out := make([]int, 0, n*2)
	off := 8
	var prevFirst uint64
	for i := 0; i < n; i++ {
		rawFirst := uint64(binary.BigEndian.Uint32(p[off : off+4]))
		rawSPC := uint64(binary.BigEndian.Uint32(p[off+4 : off+8]))
		if rawFirst <= prevFirst || rawFirst > maxSeqSamples || rawSPC > maxSeqSamples {
			break
		}
		prevFirst = rawFirst
		out = append(out, int(rawFirst), int(rawSPC))
		off += 12
	}

	return out
}

// sampleOffsets computes each sample's absolute offset and size from the stsc/stco/stsz tables.
func sampleOffsets(chunks []int64, stsc []int, sizes []int64) []seqSample {
	nChunks := len(chunks)
	perChunk := make([]int, nChunks)

	for i := 0; i+1 < len(stsc); i += 2 {
		first := stsc[i] - 1
		spc := stsc[i+1]
		last := nChunks
		if i+2 < len(stsc) {
			last = stsc[i+2] - 1
		}
		for c := first; c < last && c >= 0 && c < nChunks; c++ {
			perChunk[c] = spc
		}
	}

	samples := make([]seqSample, 0, len(sizes))
	si := 0
	for c := 0; c < nChunks; c++ {
		off := chunks[c]
		for k := 0; k < perChunk[c] && si < len(sizes); k++ {
			if off < 0 || sizes[si] < 0 || off > math.MaxInt64-sizes[si] {
				return samples
			}
			samples = append(samples, seqSample{offset: off, size: sizes[si]})
			off += sizes[si]
			si++
		}
	}

	return samples
}
