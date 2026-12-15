package heic

import (
	"encoding/binary"
	"io"
	"math"
)

// maxMetaBoxSize caps buffered ISO-BMFF meta and Exif payload reads to prevent untrusted box sizes from exhausting memory.
const maxMetaBoxSize = 64 << 20

// exifPayload streams the top-level boxes, keeping only meta, then reaches the Exif item via its iloc extent.
func exifPayload(r io.Reader) []byte {
	var pos int64
	var hdr [8]byte

	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return nil
		}
		pos += 8

		size := int64(binary.BigEndian.Uint32(hdr[0:4]))
		typ := string(hdr[4:8])

		body := size - 8
		if size == 1 {
			var big [8]byte
			if _, err := io.ReadFull(r, big[:]); err != nil {
				return nil
			}
			pos += 8
			rawBig := binary.BigEndian.Uint64(big[:])
			if rawBig < 16 || rawBig > math.MaxInt64 {
				return nil
			}
			body = int64(rawBig) - 16
		} else if size == 0 {
			body = -1
		} else if size < 8 {
			return nil
		}

		if typ == "meta" {
			meta := readBody(r, body)
			if len(meta) < 4 {
				return nil
			}
			pos += int64(len(meta))

			return exifFromMeta(r, meta[4:], pos)
		}

		if body < 0 {
			return nil
		}
		if _, err := io.CopyN(io.Discard, r, body); err != nil {
			return nil
		}
		pos += body
	}
}

// exifFromMeta resolves the Exif item from the meta children and reads its TIFF payload from r at absolute pos.
func exifFromMeta(r io.Reader, meta []byte, pos int64) []byte {
	id := exifItemID(meta)
	if id < 0 {
		return nil
	}

	off, length, method, ok := ilocExtent(meta, id)
	if !ok || length < 4 {
		return nil
	}

	var raw []byte
	switch method {
	case 0:
		if off > math.MaxInt64 || length > maxMetaBoxSize || int64(off) < pos {
			return nil // Exif precedes the meta box or exceeds safe bounds.
		}
		if _, err := io.CopyN(io.Discard, r, int64(off)-pos); err != nil {
			return nil
		}
		raw = readBody(r, int64(length))
	case 1:
		idat := idatPayload(meta)
		if idat == nil || off > uint64(len(idat)) || length > uint64(len(idat))-off {
			return nil
		}
		raw = idat[int(off):int(off+length)]
	default:
		return nil
	}

	if len(raw) < 4 {
		return nil
	}

	skip := uint64(binary.BigEndian.Uint32(raw[0:4]))
	if 4+skip >= uint64(len(raw)) {
		return nil
	}

	return raw[4+int(skip):]
}

// readBody reads n bytes incrementally up to maxMetaBoxSize, or all remaining bytes up to maxMetaBoxSize when n is negative.
func readBody(r io.Reader, n int64) []byte {
	if n > maxMetaBoxSize {
		return nil
	}
	if n < 0 {
		b, err := io.ReadAll(io.LimitReader(r, maxMetaBoxSize+1))
		if err != nil || len(b) > maxMetaBoxSize {
			return nil
		}
		return b
	}
	b, err := io.ReadAll(io.LimitReader(r, n))
	if err != nil || int64(len(b)) != n {
		return nil
	}
	return b
}

// eachBox iterates the child boxes within b, invoking fn(type, payload) until fn returns false.
func eachBox(b []byte, fn func(typ string, payload []byte) bool) {
	off := 0
	for off <= len(b)-8 {
		rawSize := uint64(binary.BigEndian.Uint32(b[off : off+4]))
		typ := string(b[off+4 : off+8])
		hdr := 8

		if rawSize == 1 {
			if off > len(b)-16 {
				return
			}
			rawSize = binary.BigEndian.Uint64(b[off+8 : off+16])
			hdr = 16
		} else if rawSize == 0 {
			rawSize = uint64(len(b) - off)
		}

		if rawSize < uint64(hdr) || rawSize > uint64(len(b)-off) {
			return
		}
		size := int(rawSize)

		if !fn(typ, b[off+hdr:off+size]) {
			return
		}

		off += size
	}
}

// exifItemID returns the Exif item ID from the iinf box, or -1 when absent.
func exifItemID(meta []byte) int {
	id := -1

	eachBox(meta, func(typ string, payload []byte) bool {
		if typ != "iinf" {
			return true
		}

		if len(payload) < 6 {
			return false
		}
		start := 6
		if payload[0] != 0 {
			start = 8
		}
		if start > len(payload) {
			return false
		}

		eachBox(payload[start:], func(t string, p []byte) bool {
			if t != "infe" || len(p) < 1 {
				return true
			}

			var itemID uint64
			var itemType string
			if p[0] == 2 && len(p) >= 12 {
				itemID = uint64(binary.BigEndian.Uint16(p[4:6]))
				itemType = string(p[8:12])
			} else if p[0] >= 3 && len(p) >= 14 {
				itemID = uint64(binary.BigEndian.Uint32(p[4:8]))
				itemType = string(p[10:14])
			} else {
				return true
			}

			if itemType == "Exif" && itemID <= math.MaxInt32 {
				id = int(itemID)
				return false
			}

			return true
		})

		return false
	})

	return id
}

// ilocExtent returns the first extent's absolute offset, length and construction method for item.
func ilocExtent(meta []byte, item int) (offset, length uint64, method int, ok bool) {
	eachBox(meta, func(typ string, p []byte) bool {
		if typ != "iloc" || len(p) < 8 {
			return true
		}

		version := p[0]
		offsetSize := int(p[4] >> 4)
		lengthSize := int(p[4] & 0xf)
		baseOffsetSize := int(p[5] >> 4)
		indexSize := int(p[5] & 0xf)

		off := 8
		var itemCount uint64
		minItemBytes := uint64(6)
		if version < 2 {
			itemCount = uint64(binary.BigEndian.Uint16(p[6:8]))
		} else {
			if len(p) < 10 {
				return false
			}
			itemCount = uint64(binary.BigEndian.Uint32(p[6:10]))
			off = 10
			minItemBytes = 10
		}
		if itemCount > uint64(len(p)-off)/minItemBytes {
			return false
		}

		for i := uint64(0); i < itemCount; i++ {
			var id uint64
			if version < 2 {
				if off > len(p)-2 {
					return false
				}
				id = uint64(binary.BigEndian.Uint16(p[off : off+2]))
				off += 2
			} else {
				if off > len(p)-4 {
					return false
				}
				id = uint64(binary.BigEndian.Uint32(p[off : off+4]))
				off += 4
			}

			m := 0
			if version == 1 || version == 2 {
				if off > len(p)-2 {
					return false
				}
				m = int(binary.BigEndian.Uint16(p[off:off+2]) & 0xf)
				off += 2
			}

			if off > len(p)-2 {
				return false
			}
			off += 2 // data_reference_index

			base, good := readUint(p, &off, baseOffsetSize)
			if !good {
				return false
			}

			if off > len(p)-2 {
				return false
			}
			extents := int(binary.BigEndian.Uint16(p[off : off+2]))
			off += 2

			// Skip walking zero-byte extents since they have no fields to parse and read as zero.
			per := offsetSize + lengthSize
			if (version == 1 || version == 2) && indexSize > 0 {
				per += indexSize
			}
			if per > 0 && extents > (len(p)-off)/per {
				return false
			}

			var eo, el uint64
			for e := 0; per > 0 && e < extents; e++ {
				if (version == 1 || version == 2) && indexSize > 0 {
					if _, good = readUint(p, &off, indexSize); !good {
						return false
					}
				}

				o, ok1 := readUint(p, &off, offsetSize)
				l, ok2 := readUint(p, &off, lengthSize)
				if !ok1 || !ok2 {
					return false
				}
				if e == 0 {
					eo, el = o, l
				}
			}

			if item >= 0 && id == uint64(item) {
				if base > math.MaxUint64-eo {
					return false
				}
				offset, length, method, ok = base+eo, el, m, true
				return false
			}
		}

		return false
	})

	return offset, length, method, ok
}

// idatPayload returns the idat box content of the meta box, or nil when absent.
func idatPayload(meta []byte) []byte {
	var out []byte

	eachBox(meta, func(typ string, p []byte) bool {
		if typ == "idat" {
			out = p
			return false
		}
		return true
	})

	return out
}

// readUint reads a big-endian integer of size bytes at off and advances off.
func readUint(b []byte, off *int, size int) (uint64, bool) {
	if size == 0 {
		return 0, true
	}
	if size < 0 || size > 8 || *off < 0 || *off > len(b)-size {
		return 0, false
	}

	var v uint64
	for i := 0; i < size; i++ {
		v = v<<8 | uint64(b[*off+i])
	}
	*off += size

	return v, true
}
