package heif

// AVIFStream describes one AV1 coded image item or sequence track extracted from an AVIF container.
type AVIFStream struct {
	// Width and Height are the container's declared coded dimensions (from ispe for items or stsd for tracks).
	Width, Height int
	// Config is the raw av1C configuration box payload, if present.
	Config []byte
	// Samples stores the AV1 OBU byte slices: one entry for an image item, or one per sample for a sequence track.
	Samples [][]byte
	// Sequence reports whether Samples came from a moov track rather than a meta item.
	Sequence bool
}

// AVIFInfo describes the AV1 coded payloads in an AVIF container after validating container-level size bounds.
type AVIFInfo struct {
	// PrimaryWidth and PrimaryHeight are the primary item's ispe dimensions when a meta primary item is present.
	PrimaryWidth, PrimaryHeight int
	// TrackWidth and TrackHeight are the visual track's stsd dimensions when an av01 sequence track is present.
	TrackWidth, TrackHeight int
	// Streams lists every distinct AV1 item and sequence track that an AVIF decoder may read.
	Streams []AVIFStream
}

// InspectAVIF parses the ISOBMFF container in data and extracts every AV1 item (primary item, grid tiles,
// overlay layers, and alpha auxiliary items) and AV1 sequence track (visual and alpha tracks), verifying
// container-level size invariants such as grid canvas, tile coverage, and alpha bounds.
func InspectAVIF(data []byte) (*AVIFInfo, error) {
	f, err := parse(memSource(data))
	if err != nil {
		return nil, err
	}

	info := &AVIFInfo{}
	seen := map[uint32]bool{}

	var inspectItem func(it *item, depth int) error
	inspectItem = func(it *item, depth int) error {
		if depth > 8 {
			return ErrInvalid
		}
		if seen[it.id] {
			return nil
		}
		seen[it.id] = true

		p := f.meta.prop(it, "ispe")
		if p == nil || p.w == 0 || p.h == 0 || p.w > maxDeclared || p.h > maxDeclared {
			return ErrInvalid
		}

		switch it.typ {
		case "av01":
			var cfg []byte
			if cp := f.meta.prop(it, "av1C"); cp != nil {
				cfg = cp.av1C
			}
			raw, err := f.meta.data(it, f.src)
			if err != nil {
				return err
			}
			info.Streams = append(info.Streams, AVIFStream{
				Width:   int(p.w),
				Height:  int(p.h),
				Config:  cfg,
				Samples: [][]byte{raw},
			})

		case "grid":
			g, tiles, err := f.gridOf(it)
			if err != nil {
				return err
			}
			if uint64(g.w) != uint64(p.w) || uint64(g.h) != uint64(p.h) {
				return ErrInvalid
			}
			if err := f.tilesFit(g, tiles); err != nil {
				return err
			}
			for _, tid := range tiles {
				tile := f.meta.items[tid]
				if tile == nil {
					return ErrInvalid
				}
				if err := inspectItem(tile, depth+1); err != nil {
					return err
				}
			}

		case "iden":
			refs := f.meta.refsTo("dimg", it.id)
			if len(refs) != 1 {
				return ErrInvalid
			}
			child := f.meta.items[refs[0]]
			if child == nil {
				return ErrInvalid
			}
			cp := f.meta.prop(child, "ispe")
			if cp == nil || cp.w == 0 || cp.h == 0 || cp.w > maxDeclared || cp.h > maxDeclared {
				return ErrInvalid
			}
			cw, ch, err := f.transformed(child, int(cp.w), int(cp.h), false)
			if err != nil || uint64(cw) != uint64(p.w) || uint64(ch) != uint64(p.h) {
				return ErrInvalid
			}
			if err := inspectItem(child, depth+1); err != nil {
				return err
			}

		case "iovl":
			raw, err := f.meta.data(it, f.src)
			if err != nil {
				return err
			}
			ow, oh, err := parseOverlay(raw)
			if err != nil || uint64(ow) != uint64(p.w) || uint64(oh) != uint64(p.h) {
				return ErrInvalid
			}
			refs := f.meta.refsTo("dimg", it.id)
			if len(refs) == 0 {
				return ErrInvalid
			}
			limit := max(int64(p.w)*int64(p.h)*16, 16<<20)
			var total int64
			for _, refID := range refs {
				child := f.meta.items[refID]
				if child == nil {
					return ErrInvalid
				}
				cp := f.meta.prop(child, "ispe")
				if cp == nil || cp.w == 0 || cp.h == 0 || cp.w > maxDeclared || cp.h > maxDeclared {
					return ErrInvalid
				}
				total += int64(cp.w) * int64(cp.h)
				if total > limit {
					return ErrInvalid
				}
				if err := inspectItem(child, depth+1); err != nil {
					return err
				}
			}

		default:
			return ErrUnsupported
		}

		for _, a := range f.avifAlphas(it.id) {
			if err := f.alphaFits(a, it); err != nil {
				return err
			}
			if err := inspectItem(a, depth+1); err != nil {
				return err
			}
		}

		return nil
	}

	if f.meta != nil {
		if it := f.meta.items[f.meta.primary]; it != nil {
			switch it.typ {
			case "av01", "grid", "iden", "iovl":
				p := f.meta.prop(it, "ispe")
				if p == nil || p.w == 0 || p.h == 0 || p.w > maxDeclared || p.h > maxDeclared {
					return nil, ErrInvalid
				}
				info.PrimaryWidth, info.PrimaryHeight = int(p.w), int(p.h)
				if err := inspectItem(it, 0); err != nil {
					return nil, err
				}
			default:
				if f.movie == nil {
					return nil, ErrUnsupported
				}
			}
		}
	}

	if f.movie != nil {
		addTrack := func(t *track) error {
			if t.width <= 0 || t.height <= 0 || t.width > maxDeclared || t.height > maxDeclared {
				return ErrInvalid
			}
			if err := t.layout(f.src.size); err != nil {
				return err
			}
			if len(t.samples) == 0 {
				return ErrInvalid
			}
			samples := make([][]byte, 0, len(t.samples))
			for _, s := range t.samples {
				if s.len == 0 {
					return ErrInvalid
				}
				b, err := f.src.at(s.off, s.len)
				if err != nil {
					return err
				}
				samples = append(samples, b)
			}
			info.Streams = append(info.Streams, AVIFStream{
				Width:    t.width,
				Height:   t.height,
				Config:   t.av1C,
				Samples:  samples,
				Sequence: true,
			})
			return nil
		}

		if t := f.movie.avifTrack(); t != nil {
			if err := addTrack(t); err != nil {
				return nil, err
			}
			info.TrackWidth, info.TrackHeight = t.width, t.height
			if at := f.movie.alphaTrack(t.id); at != nil {
				if at.codec != "av01" || at.width <= 0 || at.height <= 0 || at.width > t.width || at.height > t.height {
					return nil, ErrInvalid
				}
				if err := addTrack(at); err != nil {
					return nil, err
				}
			}
		}
	}

	if len(info.Streams) == 0 {
		return nil, ErrInvalid
	}

	return info, nil
}

// avifAlphas returns all auxiliary alpha items referencing id. Unlike metaBox.alphas, this does not skip
// items marked unsupported by the HEVC reader (all AV1 items carry an essential av1C property).
func (f *file) avifAlphas(id uint32) []*item {
	var out []*item
	for _, r := range f.meta.refs {
		if r.typ != "auxl" || len(r.to) == 0 || r.to[0] != id {
			continue
		}
		it := f.meta.items[r.from]
		if it == nil {
			continue
		}
		if p := f.meta.prop(it, "auxC"); p != nil && isAlphaURN(p.auxC) {
			out = append(out, it)
		}
	}
	return out
}

// avifTrack returns the primary AV1 visual track from the movie box, preferring pict over vide handlers.
func (m *movie) avifTrack() *track {
	var video *track
	for i := range m.tracks {
		t := &m.tracks[i]
		if t.codec != "av01" || t.count == 0 {
			continue
		}
		if t.handler == "pict" {
			return t
		}
		if t.handler == "vide" && video == nil {
			video = t
		}
	}
	return video
}

// parseOverlay parses the output width and height from an ISO/IEC 23008-12 ImageOverlay box.
func parseOverlay(b []byte) (int, int, error) {
	r := &reader{b: b}
	if r.u8() != 0 {
		return 0, 0, ErrInvalid
	}
	flags := r.u8()
	r.skip(8)
	var w, h uint64
	if flags&1 != 0 {
		w, h = uint64(r.u32()), uint64(r.u32())
	} else {
		w, h = uint64(r.u16()), uint64(r.u16())
	}
	if r.err || w == 0 || h == 0 || w > maxDeclared || h > maxDeclared {
		return 0, 0, ErrInvalid
	}
	return int(w), int(h), nil
}
