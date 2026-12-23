package heif

import (
	"math"

	"github.com/lotekrelay/icebath/v2/internal/heic/hevc"
)

type track struct {
	id        uint32
	handler   string
	timescale uint32
	samples   []extent
	timing    []sttsRun
	sizes     []uint32
	uniform   uint32
	count     int
	offsets   []uint64
	runs      []chunkRun
	auxl      []uint32
	auxType   string
	codec     string
	hvcC      *hevc.Config
	av1C      []byte
	width     int
	height    int

	duration   uint64
	hasEdits   bool
	repeating  bool
	segmentDur uint64
}

const indefiniteDuration = ^uint64(0)

// loopCount is zero for forever, -1 to show each frame once, otherwise the
// number of extra plays. ISO/IEC 23008-12 section 9.6.1.
func (t *track) loopCount() int {
	if !t.hasEdits {
		return 0
	}
	if !t.repeating {
		return -1
	}
	if t.duration == indefiniteDuration || t.duration == 0 || t.segmentDur == 0 {
		return 0
	}

	n := t.duration / t.segmentDur
	if t.duration%t.segmentDur != 0 {
		n++
	}
	if n <= 1 {
		return -1
	}
	if n-1 > math.MaxInt32 {
		return 0
	}

	return int(n - 1)
}

type movie struct {
	tracks []track
}

// maxTracks bounds the tracks of a movie. An image sequence has a picture track, perhaps an alpha track and a few auxiliary ones.
const maxTracks = 64

// maxSamples bounds the samples of a track, so the sample layout stays small whatever count stsz declares.
const maxSamples = 1 << 16

// maxSequenceBytes bounds the decoded frames DecodeAll returns from a sequence, counted at the size its sample entry declares.
const maxSequenceBytes = 4 << 30

func parseMoov(b []byte) (*movie, error) {
	m := &movie{}

	err := eachBox(b, func(typ string, b []byte) error {
		if typ != "trak" {
			return nil
		}
		if len(m.tracks) >= maxTracks {
			return ErrInvalid
		}
		t, err := parseTrak(b)
		if err != nil {
			return err
		}
		m.tracks = append(m.tracks, t)

		return nil
	})
	if err != nil {
		return nil, err
	}

	return m, nil
}

func parseTrak(b []byte) (track, error) {
	var t track

	err := eachBox(b, func(typ string, b []byte) error {
		switch typ {
		case "tkhd":
			r := &reader{b: b}
			v, _ := r.fullBox()
			if v == 1 {
				r.skip(16)
			} else {
				r.skip(8)
			}
			t.id = r.u32()
			r.skip(4)
			if v == 1 {
				t.duration = r.u64()
			} else {
				t.duration = uint64(r.u32())
				if t.duration == 1<<32-1 {
					t.duration = indefiniteDuration
				}
			}
			if r.err {
				return ErrInvalid
			}

		case "edts":
			t.hasEdits = true

			return eachBox(b, func(typ string, b []byte) error {
				if typ != "elst" {
					return nil
				}
				r := &reader{b: b}
				v, flags := r.fullBox()
				if flags&1 == 0 {
					return nil
				}
				t.repeating = true
				if r.u32() != 1 {
					return nil
				}
				if v == 1 {
					t.segmentDur = r.u64()
				} else {
					t.segmentDur = uint64(r.u32())
				}
				if r.err {
					return ErrInvalid
				}

				return nil
			})

		case "tref":
			return eachBox(b, func(typ string, b []byte) error {
				if typ != "auxl" {
					return nil
				}
				r := &reader{b: b}
				for r.remaining() >= 4 {
					t.auxl = append(t.auxl, r.u32())
				}

				return nil
			})

		case "mdia":
			return eachBox(b, func(typ string, b []byte) error {
				switch typ {
				case "mdhd":
					r := &reader{b: b}
					v, _ := r.fullBox()
					if v == 1 {
						r.skip(16)
					} else {
						r.skip(8)
					}
					t.timescale = r.u32()
					if r.err {
						return ErrInvalid
					}

				case "hdlr":
					r := &reader{b: b}
					r.fullBox()
					r.u32()
					t.handler = r.str4()

				case "minf":
					return eachBox(b, func(typ string, b []byte) error {
						if typ != "stbl" {
							return nil
						}

						return t.parseStbl(b)
					})
				}

				return nil
			})
		}

		return nil
	})

	return t, err
}

type chunkRun struct {
	firstChunk, perChunk uint32
}

type sttsRun struct {
	count, delta uint32
}

// deltas returns the durations of the first n samples, walking the stts runs once, with zero for a sample no run covers.
func (t *track) deltas(n int) []uint32 {
	out := make([]uint32, 0, n)

	for _, run := range t.timing {
		for range min(int64(run.count), int64(n-len(out))) {
			out = append(out, run.delta)
		}

		if len(out) == n {
			return out
		}
	}

	return append(out, make([]uint32, n-len(out))...)
}

func (t *track) parseStbl(b []byte) error {
	return eachBox(b, func(typ string, b []byte) error {
		r := &reader{b: b}

		switch typ {
		case "stts":
			r.fullBox()
			n := int(r.u32())
			for range n {
				count, delta := r.u32(), r.u32()
				if r.err {
					return ErrInvalid
				}
				t.timing = append(t.timing, sttsRun{count, delta})
			}

		case "stsz":
			r.fullBox()
			t.uniform = r.u32()
			count := r.u32()
			if r.err || count > maxSamples {
				return ErrInvalid
			}
			n := int(count)
			t.count = n
			if t.uniform == 0 {
				if r.remaining()/4 < n {
					return ErrInvalid
				}
				t.sizes = make([]uint32, n)
				for i := range n {
					t.sizes[i] = r.u32()
				}
			}

		case "stsd":
			r.fullBox()
			r.u32()

			return eachBox(b[r.i:], func(typ string, b []byte) error {
				if len(b) < 78 {
					return nil
				}

				rr := &reader{b: b}
				rr.skip(24)
				t.width = int(rr.u16())
				t.height = int(rr.u16())
				t.codec = typ

				return eachBox(b[78:], func(typ string, b []byte) error {
					switch typ {
					case "auxi":
						rr := &reader{b: b}
						rr.fullBox()
						t.auxType = rr.cstr()

					case "hvcC":
						c, err := hevc.ParseConfig(b)
						if err != nil {
							return ErrInvalid
						}
						t.hvcC = c

					case "av1C":
						t.av1C = b
					}

					return nil
				})
			})

		case "stsc":
			r.fullBox()
			n := int(r.u32())
			for range n {
				first := r.u32()
				per := r.u32()
				r.u32()
				if r.err {
					return ErrInvalid
				}
				t.runs = append(t.runs, chunkRun{first, per})
			}

		case "stco", "co64":
			r.fullBox()
			n := int(r.u32())
			w := 4
			if typ == "co64" {
				w = 8
			}
			if r.err || n < 0 || r.remaining()/w < n {
				return ErrInvalid
			}
			t.offsets = make([]uint64, n)
			for i := range n {
				if typ == "stco" {
					t.offsets[i] = uint64(r.u32())
				} else {
					t.offsets[i] = r.u64()
				}
			}
		}

		if r.err {
			return ErrInvalid
		}

		return nil
	})
}

// layout gives every sample a file offset, once the tables fit a file this size.
func (t *track) layout(size uint64) error {
	if t.samples != nil {
		return nil
	}

	if t.count == 0 || len(t.offsets) == 0 || len(t.runs) == 0 || uint64(t.count) > size ||
		uint64(t.count)*uint64(t.uniform) > size {
		return ErrInvalid
	}

	// The runs start at chunk 1 and their first chunks increase, so each chunk finds its run by moving forward, never by rescanning
	// every run.
	if t.runs[0].firstChunk != 1 {
		return ErrInvalid
	}

	for i := 1; i < len(t.runs); i++ {
		if t.runs[i].firstChunk <= t.runs[i-1].firstChunk {
			return ErrInvalid
		}
	}

	out := make([]extent, 0, t.count)
	s, run := 0, 0

	for c := range t.offsets {
		for run+1 < len(t.runs) && uint64(c+1) >= uint64(t.runs[run+1].firstChunk) {
			run++
		}

		per := t.runs[run].perChunk
		off := t.offsets[c]
		for range int(per) {
			if s >= t.count {
				t.samples = out

				return nil
			}
			n := t.uniform
			if n == 0 {
				n = t.sizes[s]
			}
			out = append(out, extent{off: off, len: uint64(n)})
			off += uint64(n)
			s++
		}
	}

	t.samples = out

	return nil
}

func (m *movie) pictTrack() *track {
	for i := range m.tracks {
		if m.tracks[i].handler == "pict" && m.tracks[i].count > 0 {
			return &m.tracks[i]
		}
	}

	return nil
}

func (m *movie) alphaTrack(id uint32) *track {
	for i := range m.tracks {
		t := &m.tracks[i]
		if t.handler != "auxv" || t.count == 0 || !isAlphaURN(t.auxType) {
			continue
		}
		for _, to := range t.auxl {
			if to == id {
				return t
			}
		}
	}

	return nil
}

// decodeSequence decodes an image sequence track, the first want frames or
// all of them when want is zero.
func (f *file) decodeSequence(o Options, want int) (*HEIC, error) {
	t := f.movie.pictTrack()
	if t == nil || t.timescale == 0 {
		return nil, nil
	}

	at := f.movie.alphaTrack(t.id)

	// A caller bounded the sequence by the picture track's sample entry, and the alpha track decodes under its own, so one that
	// declares a larger picture is refused before it is decoded.
	if at != nil && (at.width > t.width || at.height > t.height) {
		return nil, ErrInvalid
	}

	if n := f.frames(); want == 0 && n > 0 && (t.count > n || at != nil && at.count > n) {
		return nil, ErrUnsupported
	}

	if want == 0 && t.hvcC != nil {
		size := uint64(4)
		if t.hvcC.BitDepthLuma > 8 {
			size = 8
		}

		if uint64(t.count)*uint64(t.width)*uint64(t.height)*size > maxSequenceBytes {
			return nil, ErrUnsupported
		}
	}

	colors, err := f.decodeTrack(t, want)
	if err != nil {
		return nil, err
	}

	var alphas []*hevc.Picture

	if at != nil {
		if alphas, err = f.decodeTrack(at, want); err != nil {
			return nil, err
		}
	}

	var first *hevc.Picture
	if len(colors) > 0 {
		first = colors[0]
	}

	out := &HEIC{LoopCount: t.loopCount(), Color: f.sequenceColor(first)}
	deltas := t.deltas(len(colors))

	for i, pic := range colors {
		var alpha *hevc.Picture
		if i < len(alphas) {
			alpha = alphas[i]
		}

		img, err := toImage(pic, alpha, out.Color, o.ToYCbCr)
		if err != nil {
			return nil, err
		}

		colors[i] = nil
		if alpha != nil {
			alphas[i] = nil
		}

		if o.AutoRotate && f.meta != nil {
			if it, err := f.primary(); err == nil {
				if img, err = f.transform(it, img, false); err != nil {
					return nil, err
				}
			}
		}

		out.Image = append(out.Image, img)

		out.Delay = append(out.Delay, float64(deltas[i])/float64(t.timescale))
	}

	if len(out.Image) == 0 {
		return nil, nil
	}

	return out, nil
}

// sequenceColor takes the color description from the primary item when the
// file carries one, and otherwise from what the sequence itself declares.
func (f *file) sequenceColor(pic *hevc.Picture) ColorInfo {
	var it *item

	if f.meta != nil {
		it, _ = f.primary()
	}

	return f.colorInfo(it, pic)
}

// decodeTrack decodes the samples of a track until want pictures have come out, or all of them when want is zero. A sample is one
// access unit (ISO/IEC 14496-15 8.3.2), so one that starts a second base-layer picture is refused: pictures never outnumber
// samples, which is what MaxFrames and maxSequenceBytes count.
func (f *file) decodeTrack(t *track, want int) (_ []*hevc.Picture, err error) {
	if t.hvcC == nil {
		return nil, ErrInvalid
	}

	if err := t.layout(f.src.size); err != nil {
		return nil, err
	}

	if len(t.samples) == 0 {
		return nil, ErrInvalid
	}

	limit, err := f.codedLimit(int64(t.width), int64(t.height))
	if err != nil {
		return nil, err
	}

	var d hevc.Decoder

	d.FrameSizeLimit(limit)

	// Decoding pictures side by side cannot speed up a decode that wants a few, and would leave the next one decoding on a worker
	// when the loop stops early.
	if want > 0 {
		d.FrameThreads(1)
	}

	// Reset waits for every goroutine the decoder started, however the loop ends, so none outlives the call. The pictures handed
	// out keep their own references, and are released here only when the call fails.
	defer d.Reset()

	var got []*hevc.Picture

	defer func() {
		if err != nil {
			for _, p := range got {
				p.Release()
			}
		}
	}()

	if err := feedConfig(&d, t.hvcC); err != nil {
		return nil, err
	}

	// The first sample is a sync sample, so the first coded picture is an IRAP one, which keeps the decoder from making up the
	// references a stream that starts elsewhere would lack.
	started := false

	for _, s := range t.samples {
		if s.len == 0 {
			return nil, ErrInvalid
		}

		b, err := f.src.at(s.off, s.len)
		if err != nil {
			return nil, err
		}

		pictures := 0

		err = eachNAL(b, t.hvcC.LengthSize, func(u hevc.NALUnit) (bool, error) {
			first := u.Type.IsVCL() && len(u.RBSP) > 0 && u.RBSP[0]&0x80 != 0

			if first && u.LayerID == 0 {
				if pictures == 1 {
					return false, ErrInvalid
				}

				pictures++
			}

			if !started && u.Type.IsVCL() {
				if !u.Type.IsIRAP() || !first {
					return false, ErrInvalid
				}

				started = true
			}

			pics, err := d.DecodeNAL(u)
			got = append(got, pics...)

			if err != nil {
				return false, wrap(err)
			}

			return true, nil
		})
		if err != nil {
			return nil, err
		}

		if want > 0 && len(got) >= want {
			break
		}
	}

	if want == 0 || len(got) < want {
		flushed, err := d.Flush()
		got = append(got, flushed...)

		if err != nil {
			return nil, wrap(err)
		}
	}

	if want > 0 && len(got) > want {
		for _, p := range got[want:] {
			p.Release()
		}

		got = got[:want]
	}

	// The sample entry declares the largest picture of the track, which is the size a caller bounded before decoding it.
	for _, p := range got {
		if p.CropW > t.width || p.CropH > t.height {
			return nil, ErrInvalid
		}
	}

	return got, nil
}
