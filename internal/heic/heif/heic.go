/*
Package heif decodes HEIF images that carry HEVC-coded item data, the format commonly called HEIC, together with HEIF image
sequences. It reads the container, hands the coded pictures to the HEVC decoder in internal/heic/hevc and converts them to RGB.

It copies the decoding half of github.com/gen2brain/h265/heic v0.3.2, which is MIT licensed (see LICENSE). The encoder, the Exif
reader and the image.RegisterFormat registration are not copied, so importing the package installs no decoder for image.Decode.
The box parsers refuse a count that the bytes after it cannot hold, a file with more items, properties, associations or tracks
than a real image carries, and a sample table whose runs do not increase. Every box, item and sample is read out of a file under
one allowance of twice its size and a megabyte, so overlapping extents or samples, or tiles that repeat an item, cannot make a
decode read the same bytes over and over. An item decodes as exactly one IRAP picture and a sample as at most one, a grid's canvas
must fit its ispe and its tiles must fit the canvas, an alpha image may not be larger than the image it belongs to, and a coded
picture larger than the size its ispe or sample entry declares is refused before it is allocated. A grid reports the color model
of its tiles. Every decoder a call starts is stopped before the call returns, and a panic on a tile worker fails the decode.

With [Options.AutoRotate] the clap, irot and imir properties apply in the order the item lists them, as libheif applies them,
and [DecodeConfig] reports the size they produce.

# Color

[Decode] returns RGB, converted with the matrix and range the file declares in its nclx color description. [Options.ToYCbCr]
skips that and hands back the planes the bitstream carries: *[image.YCbCr], *[image.NYCbCrA] with alpha, or *[image.Gray] for
monochrome. Above 8 bits there is no such image type, so *[image.NRGBA64] is returned anyway.

[image.YCbCr] reads its planes as full-range BT.601 whatever the file signals, which is rarely what a HEIC file means.
[DecodeColor] reports what they actually are, so ToYCbCr is for reaching the samples rather than for display:

	img, ci, err := heif.DecodeColor(r, heif.Options{ToYCbCr: true})

[ColorInfo] carries the CICP code points and the range flag, plus the ICC profile when the file has one. Matrix and FullRange
are what the conversion to RGB uses. Primaries and Transfer are reported but not applied, so RGB output stays in the file's own
color space.

# Grids

A grid item is decoded tile by tile and reassembled. Its tiles must all declare the same size and cover the canvas the way
ISO/IEC 23008-12 and MIAF describe, without reaching more than one tile past it.

# Thumbnails

[DecodeThumbnail] decodes the item a file links to its primary image with a thmb reference, and [DecodeThumbnailConfig] reports
its size.
*/
package heif

import (
	"errors"
	"image"
	"image/color"
	"io"
	"math"
	"runtime"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/heic/hevc"
)

// ErrUnsupported is returned for a file this package cannot render but which
// is otherwise well formed: an essential property it does not implement, or a
// sample format it has no conversion for. A caller that has another decoder to
// fall back on should test for this one rather than [ErrInvalid].
var ErrUnsupported = errors.New("heic: unsupported image")

// ErrNoThumbnail is returned when no item is linked to the primary image as
// its thumbnail.
var ErrNoThumbnail = errors.New("heic: no thumbnail")

// DefaultFrameSizeLimit bounds the pixel area a header may ask to allocate.
const DefaultFrameSizeLimit = min(16384*16384, math.MaxInt>>6)

// DefaultMaxFrames bounds the frames DecodeAll decodes from a sequence.
const DefaultMaxFrames = 1024

// ColorInfo describes the color space an image was decoded from.
type ColorInfo struct {
	Primaries uint16
	Transfer  uint16
	Matrix    uint16
	FullRange bool
	// ICCP is the embedded ICC profile, for files that carry one in place of
	// an nclx description. It aliases the input, so it is not a copy.
	ICCP []byte
}

// Options controls decoding.
type Options struct {
	// AutoRotate applies the clap/irot/imir transforms, forcing NRGBA output
	// when it transforms.
	AutoRotate bool
	// FrameSizeLimit bounds a frame's coded area in pixels. Zero means
	// DefaultFrameSizeLimit; a negative value removes the limit.
	FrameSizeLimit int
	// MaxFrames bounds the frames DecodeAll decodes from a sequence. Zero
	// means DefaultMaxFrames; a negative value removes the limit.
	MaxFrames int
	// ToYCbCr forces the image's native color space instead of NRGBA:
	// *image.YCbCr, *image.NYCbCrA when there is alpha, or *image.Gray when
	// the image is monochrome. Above 8 bits NRGBA64 is returned anyway.
	// image.YCbCr reads the planes as full-range BT.601 whatever the file
	// signals, so this is for reaching the samples, not for display.
	// DecodeColor reports what the samples actually are.
	ToYCbCr bool
	// Threads bounds the goroutines a decode may use, over the tiles of a grid
	// and the wavefront rows within each. Zero means GOMAXPROCS; one decodes
	// serially.
	Threads int
	// AutoCorrect keeps the bitstream's full range over a colr box that says
	// limited, as libheif's --auto-correct does; ColorInfo.FullRange reports it.
	AutoCorrect bool
}

func options(opts []Options) Options {
	if len(opts) == 0 {
		return Options{}
	}

	return opts[0]
}

type file struct {
	src            *source
	meta           *metaBox
	movie          *movie
	frameSizeLimit int
	maxFrames      int
	threads        int
	autoCorrect    bool
}

// workers is how many goroutines a grid may use, never more than it has tiles.
func (f *file) workers(n int) int {
	w := f.threads
	if w == 0 {
		w = runtime.GOMAXPROCS(0)
	}

	if n <= 0 {
		return max(w, 1)
	}

	return max(min(w, n), 1)
}

// HEIC holds the images of a file, which may be an image sequence.
type HEIC struct {
	// Image holds the decoded frames, *image.NRGBA or *image.NRGBA64.
	Image []image.Image
	// Delay holds each frame's duration in seconds.
	Delay []float64
	// LoopCount controls how many times the animation restarts, following
	// image/gif: zero loops forever, -1 shows each frame once, and any other
	// value plays the animation LoopCount+1 times.
	LoopCount int
	// Color describes the color space the frames were decoded from.
	Color ColorInfo
}

func parse(src *source) (*file, error) {
	f := &file{src: src}

	seen := false

	err := src.eachBox(func(typ string, off, n uint64) error {
		// Only these carry anything parse needs, so the media data is never
		// read here: the items that reference it are read on demand.
		switch typ {
		case "ftyp", "meta", "moov":
		case "mini":
			// The MinimizedImageBox of the low overhead profile carries the
			// whole description in place of meta, so a file built on it is one
			// we can read nothing from rather than a malformed one.
			return ErrUnsupported
		default:
			return nil
		}

		b, err := src.at(off, n)
		if err != nil {
			return err
		}

		switch typ {
		case "ftyp":
			seen = true
		case "meta":
			if f.meta != nil {
				return nil
			}

			m, err := parseMeta(b)
			if err != nil {
				return err
			}

			f.meta = m

		case "moov":
			if f.movie != nil {
				return nil
			}

			mv, err := parseMoov(b)
			if err != nil {
				return err
			}

			f.movie = mv
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	if !seen || (f.meta == nil && f.movie == nil) {
		return nil, ErrInvalid
	}

	return f, nil
}

// srcFor addresses the file by range when the reader allows it, so only the
// items a decode reaches are read. Anything else is buffered whole, which is
// what image.Decode leaves us with: it hands the decoder a bufio.Reader.
func srcFor(r io.Reader) (*source, error) {
	ra, raOK := r.(io.ReaderAt)
	sk, skOK := r.(io.Seeker)

	if raOK && skOK {
		cur, err1 := sk.Seek(0, io.SeekCurrent)
		end, err2 := sk.Seek(0, io.SeekEnd)

		if err1 == nil && err2 == nil && end > cur {
			n := end - cur

			return &source{r: io.NewSectionReader(ra, cur, n), size: uint64(n), left: allowance(uint64(n))}, nil
		}
	}

	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}

	return memSource(data), nil
}

// parseHeader reads only the boxes a configuration needs and stops as soon as
// one can be derived, so a stream that cannot be addressed by range still
// costs no more than its header.
func parseHeader(r io.Reader) (*file, error) {
	f := &file{}

	seen := false

	err := eachBoxReader(r, func(typ string, n int64, body io.Reader) error {
		switch typ {
		case "ftyp":
			seen = true

		case "meta":
			if f.meta != nil {
				return nil
			}

			b, err := boxBytes(body, n)
			if err != nil {
				return err
			}

			m, err := parseMeta(b)
			if err != nil {
				return err
			}

			f.meta = m

		case "moov":
			if f.movie != nil {
				return nil
			}

			b, err := boxBytes(body, n)
			if err != nil {
				return err
			}

			mv, err := parseMoov(b)
			if err != nil {
				return err
			}

			f.movie = mv

			return nil

		default:
			return nil
		}

		// Only a configuration from the primary item ends the walk. A picture
		// track is the fallback for a file that has no usable image item, and
		// a meta box after moov would still outrank it.
		if seen {
			if _, err := f.config(Options{}); err == nil {
				return errStop
			}
		}

		return nil
	})
	if err != nil && !errors.Is(err, errStop) {
		return nil, err
	}

	if !seen || (f.meta == nil && f.movie == nil) {
		return nil, ErrInvalid
	}

	return f, nil
}

// config describes the image Decode returns under o: the primary item, or the picture track when a file carries no image item.
func (f *file) config(o Options) (image.Config, error) {
	it, err := f.primary()
	if err != nil {
		if f.movie == nil {
			return image.Config{}, err
		}

		return f.sequenceConfig()
	}

	return f.itemConfig(it, o)
}

// itemConfig describes the image decodeItemImage returns for an item under o.
func (f *file) itemConfig(it *item, o Options) (image.Config, error) {
	w, h, err := f.shown(it, o)
	if err != nil {
		return image.Config{}, err
	}

	return image.Config{Width: w, Height: h, ColorModel: colorModelFor(f, it)}, nil
}

func (f *file) limit() int {
	switch {
	case f.frameSizeLimit < 0:
		return 0
	case f.frameSizeLimit == 0:
		return DefaultFrameSizeLimit
	}

	return f.frameSizeLimit
}

func (f *file) frames() int {
	switch {
	case f.maxFrames < 0:
		return 0
	case f.maxFrames == 0:
		return DefaultMaxFrames
	}

	return f.maxFrames
}

// primary is the item a file describes itself with.
func (f *file) primary() (*item, error) {
	if f.meta == nil {
		return nil, ErrInvalid
	}

	it := f.meta.items[f.meta.primary]
	if it == nil {
		return nil, ErrInvalid
	}

	if it.unsupported {
		return nil, ErrUnsupported
	}

	return it, nil
}

// thumbnail is the item linked to the primary image by a thmb reference.
func (f *file) thumbnail() (*item, error) {
	primary, err := f.primary()
	if err != nil {
		return nil, err
	}

	for _, r := range f.meta.refs {
		if r.typ != "thmb" || !slices.Contains(r.to, primary.id) {
			continue
		}

		it := f.meta.items[r.from]
		if it == nil {
			continue
		}

		if it.unsupported {
			return nil, ErrUnsupported
		}

		return it, nil
	}

	return nil, ErrNoThumbnail
}

// alphaOf finds the auxiliary item that carries this item's alpha channel, which parseMeta resolved.
func (f *file) alphaOf(id uint32) *item {
	return f.meta.alphas[id]
}

// alphaFits refuses, before it is decoded, an alpha item whose ispe is larger than that of the item it belongs to. A caller
// bounded the image by the item's size, and the alpha would otherwise decode under the larger one it declares itself, to be
// trimmed to the image only afterwards. The ispe properties are compared rather than the sizes after a clean aperture, which
// belongs to the image and is applied to its alpha.
func (f *file) alphaFits(a, it *item) error {
	ap, p := f.meta.prop(a, "ispe"), f.meta.prop(it, "ispe")
	if ap == nil || p == nil || ap.w > p.w || ap.h > p.h {
		return ErrInvalid
	}

	return nil
}

func isAlphaURN(s string) bool {
	return s == "urn:mpeg:mpegB:cicp:systems:auxiliary:alpha" ||
		s == "urn:mpeg:hevc:2015:auxid:1"
}

// itemDecoder carries the decoder across the tiles of a grid, which keeps the
// per-picture buffers allocated once, together with the configuration already
// fed to it so the tiles after the first skip the parameter sets they share.
type itemDecoder struct {
	d   hevc.Decoder
	cfg *hevc.Config
}

// use sets how many goroutines this decoder's wavefront may take.
func (dec *itemDecoder) use(threads int) *itemDecoder {
	dec.d.Threads(threads)
	dec.d.FrameThreads(1)

	return dec
}

func (f *file) decodeItem(dec *itemDecoder, it *item) (pic *hevc.Picture, err error) {
	if it.typ == "grid" {
		return nil, ErrUnsupported
	}

	if it.typ != "hvc1" && it.typ != "hvc2" {
		return nil, ErrUnsupported
	}

	cfg := f.meta.prop(it, "hvcC")
	if cfg == nil || cfg.hvcC == nil {
		return nil, ErrInvalid
	}

	p := f.meta.prop(it, "ispe")
	if p == nil {
		return nil, ErrInvalid
	}

	limit, err := f.codedLimit(int64(p.w), int64(p.h))
	if err != nil {
		return nil, err
	}

	data, err := f.meta.data(it, f.src)
	if err != nil {
		return nil, err
	}

	dec.d.FrameSizeLimit(limit)

	// A decode that fails part way leaves a picture in progress, whose loop filter may still be running. Reset waits for it, so no
	// goroutine outlives the call, and drops the parameter sets, which the next item then feeds again.
	defer func() {
		if err != nil {
			dec.d.Reset()
			dec.cfg = nil
		}
	}()

	if dec.cfg != cfg.hvcC {
		if err := feedConfig(&dec.d, cfg.hvcC); err != nil {
			return nil, err
		}

		dec.cfg = cfg.hvcC
	}

	var out []*hevc.Picture

	// An image item is one coded picture, and an IRAP one, since nothing else in the item could supply its references. Decoding
	// stops where a second picture would start, so a file cannot fill the decoded picture buffer from one item.
	started := false

	err = eachNAL(data, cfg.hvcC.LengthSize, func(u hevc.NALUnit) (bool, error) {
		if u.Type.IsVCL() {
			first := len(u.RBSP) > 0 && u.RBSP[0]&0x80 != 0
			if started && first {
				return false, nil
			}

			if !started && (!first || !u.Type.IsIRAP()) {
				return false, ErrInvalid
			}

			started = true
		}

		pics, err := dec.d.DecodeNAL(u)
		if err != nil {
			return false, wrap(err)
		}

		out = append(out, pics...)

		return true, nil
	})
	if err != nil {
		return nil, err
	}

	flushed, err := dec.d.Flush()
	out = append(out, flushed...)

	if err != nil || len(out) == 0 {
		for _, p := range out {
			p.Release()
		}

		if err != nil {
			return nil, wrap(err)
		}

		return nil, ErrInvalid
	}

	for _, p := range out[1:] {
		p.Release()
	}

	return out[0], nil
}

// eachNAL calls fn with the NAL units of length-prefixed data in turn, the units hevc.SplitHVCC lists, until fn reports it has
// read enough or fails. Parsing one unit at a time keeps the units of a large item or sample from all existing at once, and a
// length that does not fit an int is the end of the data rather than a slice past it.
func eachNAL(data []byte, lengthSize int, fn func(hevc.NALUnit) (bool, error)) error {
	if lengthSize < 1 || lengthSize > 4 {
		return nil
	}

	for i := 0; i+lengthSize <= len(data); {
		n := 0
		for j := range lengthSize {
			n = n<<8 | int(data[i+j])
		}

		i += lengthSize
		if n <= 0 || n > len(data)-i {
			return nil
		}

		if u, ok := hevc.ParseNAL(data[i : i+n]); ok {
			if more, err := fn(u); err != nil || !more {
				return err
			}
		}

		i += n
	}

	return nil
}

// feedConfig decodes the parameter sets of a decoder configuration record. The record may carry parameter sets and SEI only, so a
// coded slice in it is refused rather than decoded as a picture.
func feedConfig(d *hevc.Decoder, c *hevc.Config) error {
	for _, nal := range c.NALUnits {
		u, ok := hevc.ParseNAL(nal)
		if !ok || u.Type.IsVCL() {
			return ErrInvalid
		}

		if _, err := d.DecodeNAL(u); err != nil {
			return wrap(err)
		}
	}

	return nil
}

// maxDeclared is the largest width or height an ispe property or sample entry may declare.
const maxDeclared = 1 << 20

// codedLimit is the most samples a coded picture of a w by h image may hold: the declared area rounded up to whole 64-sample coding
// tree blocks, and never more than the file's limit. A declared size of zero, or one larger than any image, is refused, and so is
// a declared area over the file's limit.
func (f *file) codedLimit(w, h int64) (int, error) {
	if w <= 0 || h <= 0 || w > maxDeclared || h > maxDeclared {
		return 0, ErrInvalid
	}

	limit := int64(f.limit())
	if limit > 0 && w*h > limit {
		return 0, ErrUnsupported
	}

	coded := ((w + 63) &^ 63) * ((h + 63) &^ 63)
	if limit == 0 || coded < limit {
		limit = coded
	}

	return int(min(limit, math.MaxInt)), nil
}

func wrap(err error) error {
	if errors.Is(err, hevc.ErrUnsupported) {
		return ErrUnsupported
	}

	return ErrInvalid
}

// decodeStill decodes the primary item, or the picture track of a file that
// has no usable one.
func (f *file) decodeStill(o Options) (image.Image, ColorInfo, error) {
	it, err := f.primary()
	if err != nil {
		if f.movie == nil {
			return nil, ColorInfo{}, err
		}

		seq, serr := f.decodeSequence(o, 1)
		if serr != nil {
			return nil, ColorInfo{}, serr
		}

		if seq == nil {
			return nil, ColorInfo{}, err
		}

		return seq.Image[0], seq.Color, nil
	}

	return f.decodeItemImage(it, o)
}

// decodeItemImage decodes one image item, its alpha, and any grid it derives
// from, and converts the result.
func (f *file) decodeItemImage(it *item, o Options) (image.Image, ColorInfo, error) {
	pic, err := f.decodeImage(it)
	if err != nil {
		return nil, ColorInfo{}, err
	}

	clapped := f.clip(it, pic)

	var alpha *hevc.Picture

	// A grid's alpha is an auxiliary image of the grid itself, itself often a
	// grid, as Apple writes it, or else the auxiliary images of its tiles.
	if a := f.alphaOf(it.id); a != nil {
		if err := f.alphaFits(a, it); err != nil {
			return nil, ColorInfo{}, err
		}

		alpha, err = f.decodeImage(a)
	} else if it.typ == "grid" {
		alpha, err = f.gridAlpha(it)
	}

	if err != nil {
		return nil, ColorInfo{}, err
	}

	if alpha != nil {
		f.clip(it, alpha)
	}

	ci := f.colorInfo(it, pic)

	img, err := toImage(pic, alpha, ci, o.ToYCbCr)
	if err != nil {
		return nil, ci, err
	}

	if o.AutoRotate {
		img, err = f.transform(it, img, clapped)
		if err != nil {
			return nil, ci, err
		}
	}

	return img, ci, nil
}

// Decode reads a HEIC image as *image.NRGBA, or *image.NRGBA64 above 8 bits,
// and the first frame of a sequence.
func Decode(r io.Reader, opts ...Options) (image.Image, error) {
	img, _, err := decode(r, opts...)

	return img, err
}

// DecodeColor is Decode, and also reports the color space the image was
// decoded from.
func DecodeColor(r io.Reader, opts ...Options) (image.Image, ColorInfo, error) {
	return decode(r, opts...)
}

func decode(r io.Reader, opts ...Options) (image.Image, ColorInfo, error) {
	src, err := srcFor(r)
	if err != nil {
		return nil, ColorInfo{}, err
	}

	f, err := parse(src)
	if err != nil {
		return nil, ColorInfo{}, err
	}

	o := options(opts)
	f.frameSizeLimit = o.FrameSizeLimit
	f.threads = o.Threads
	f.autoCorrect = o.AutoCorrect

	return f.decodeStill(o)
}

// DecodeThumbnail reads the thumbnail of a HEIC image as *image.NRGBA, or
// *image.NRGBA64 above 8 bits. It returns ErrNoThumbnail when the file
// carries none.
func DecodeThumbnail(r io.Reader, opts ...Options) (image.Image, error) {
	src, err := srcFor(r)
	if err != nil {
		return nil, err
	}

	f, err := parse(src)
	if err != nil {
		return nil, err
	}

	it, err := f.thumbnail()
	if err != nil {
		return nil, err
	}

	o := options(opts)
	f.frameSizeLimit = o.FrameSizeLimit
	f.threads = o.Threads
	f.autoCorrect = o.AutoCorrect

	img, _, err := f.decodeItemImage(it, o)

	return img, err
}

// DecodeThumbnailConfig returns the dimensions and color model of the
// thumbnail without decoding it: the size DecodeThumbnail returns under the
// same options.
func DecodeThumbnailConfig(r io.Reader, opts ...Options) (image.Config, error) {
	f, err := parseHeader(r)
	if err != nil {
		return image.Config{}, err
	}

	it, err := f.thumbnail()
	if err != nil {
		return image.Config{}, err
	}

	return f.itemConfig(it, options(opts))
}

// DecodeAll returns every frame of an image sequence with its duration, and
// how many times the animation repeats. A still image gives one frame.
func DecodeAll(r io.Reader, opts ...Options) (*HEIC, error) {
	src, err := srcFor(r)
	if err != nil {
		return nil, err
	}

	f, err := parse(src)
	if err != nil {
		return nil, err
	}

	o := options(opts)
	f.frameSizeLimit = o.FrameSizeLimit
	f.maxFrames = o.MaxFrames
	f.threads = o.Threads
	f.autoCorrect = o.AutoCorrect

	if f.movie != nil {
		seq, err := f.decodeSequence(o, 0)
		if err != nil {
			return nil, err
		}

		if seq != nil {
			return seq, nil
		}
	}

	img, ci, err := f.decodeStill(o)
	if err != nil {
		return nil, err
	}

	return &HEIC{Image: []image.Image{img}, Delay: []float64{0}, Color: ci}, nil
}

// DecodeConfig returns the dimensions and color model without decoding the
// image data. They are those of the image Decode returns under the same
// options, so with AutoRotate a quarter turn swaps the sides and an aperture
// crops them.
func DecodeConfig(r io.Reader, opts ...Options) (image.Config, error) {
	f, err := parseHeader(r)
	if err != nil {
		return image.Config{}, err
	}

	return f.config(options(opts))
}

// sequenceConfig reads the dimensions from the sample entry of the picture
// track, for a file that carries no image item.
func (f *file) sequenceConfig() (image.Config, error) {
	t := f.movie.pictTrack()
	if t == nil || t.hvcC == nil || t.width == 0 || t.height == 0 {
		return image.Config{}, ErrInvalid
	}

	model := color.NRGBAModel
	if t.hvcC.BitDepthLuma > 8 {
		model = color.NRGBA64Model
	}

	return image.Config{Width: t.width, Height: t.height, ColorModel: model}, nil
}

// clip trims a decoded picture to the size the item declares and applies its
// leading clean aperture when that falls on the chroma grid, reporting whether
// it did.
func (f *file) clip(it *item, pic *hevc.Picture) bool {
	if p := f.meta.prop(it, "ispe"); p != nil {
		pic.CropW = min(pic.CropW, int(p.w))
		pic.CropH = min(pic.CropH, int(p.h))
	}

	sw, sh := subsampling(pic.ChromaFormat)

	x, y, w, h, ok := f.aperture(it, pic.CropW, pic.CropH, sw, sh)
	if !ok {
		return false
	}

	pic.CropX += x
	pic.CropY += y
	pic.CropW, pic.CropH = w, h

	return true
}

// aperture is the item's leading clean aperture within a picture of the given
// size, when it has one that falls on the chroma grid. An aperture listed after
// a rotation or mirror applies to the turned image, so only transform can.
func (f *file) aperture(it *item, w, h, sw, sh int) (int, int, int, int, bool) {
	clap := f.leading(it)
	if clap == nil {
		return 0, 0, 0, 0, false
	}

	x, y, cw, ch, ok := cropRect(&clap.clap, w, h)
	if !ok || x%sw != 0 || y%sh != 0 {
		return 0, 0, 0, 0, false
	}

	return x, y, cw, ch, true
}

// chromaOf is the chroma subsampling an item's decoder configuration declares,
// taken from the first tile of a grid.
func (f *file) chromaOf(it *item) (int, int) {
	cfg := f.meta.prop(it, "hvcC")

	if cfg == nil && it.typ == "grid" {
		if tiles := f.meta.refsTo("dimg", it.id); len(tiles) > 0 {
			cfg = f.meta.prop(f.meta.items[tiles[0]], "hvcC")
		}
	}

	if cfg == nil || cfg.hvcC == nil {
		return 2, 2
	}

	return subsampling(cfg.hvcC.ChromaFormat)
}

// size is the size Decode returns for an item unless AutoRotate transforms
// it: the stored size, inside any clean aperture clip applies.
func (f *file) size(it *item) (int, int, error) {
	w, h, _, err := f.stored(it)

	return w, h, err
}

// stored is the size of an item's decoded picture after clip: its ispe, inside the leading clean aperture when that falls on the
// chroma grid, which clapped reports.
func (f *file) stored(it *item) (w, h int, clapped bool, err error) {
	p := f.meta.prop(it, "ispe")
	if p == nil {
		return 0, 0, false, ErrInvalid
	}

	if p.w == 0 || p.h == 0 || p.w > maxDeclared || p.h > maxDeclared {
		return 0, 0, false, ErrInvalid
	}

	sw, sh := f.chromaOf(it)

	if _, _, w, h, ok := f.aperture(it, int(p.w), int(p.h), sw, sh); ok {
		return w, h, true, nil
	}

	return int(p.w), int(p.h), false, nil
}

// shown is the size decodeItemImage returns for an item under o: the stored size, turned and cropped by the item's other
// transforms when o.AutoRotate applies them.
func (f *file) shown(it *item, o Options) (int, int, error) {
	w, h, clapped, err := f.stored(it)
	if err != nil || !o.AutoRotate {
		return w, h, err
	}

	return f.transformed(it, w, h, clapped)
}
