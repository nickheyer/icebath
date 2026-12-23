package heif

import (
	"sync"
	"sync/atomic"

	"github.com/lotekrelay/icebath/v2/internal/heic/hevc"
)

type gridInfo struct {
	rows, cols int
	w, h       int
}

func parseGrid(b []byte) (gridInfo, error) {
	r := &reader{b: b}
	r.u8()

	flags := r.u8()

	var g gridInfo

	g.rows = int(r.u8()) + 1
	g.cols = int(r.u8()) + 1

	if flags&1 != 0 {
		g.w, g.h = int(r.u32()), int(r.u32())
	} else {
		g.w, g.h = int(r.u16()), int(r.u16())
	}

	if r.err || g.w <= 0 || g.h <= 0 || g.w > maxDeclared || g.h > maxDeclared {
		return g, ErrInvalid
	}

	return g, nil
}

// tilesFit checks, before any tile is decoded, that every tile declares the same size and that the tiles cover the canvas the way
// ISO/IEC 23008-12 6.6.2.3.1 and MIAF 7.3.11.4.2 lay them out: the last row and column may overhang it, by less than a tile and by
// no more than the canvas again. Each tile decodes under the size it declares, so a grid cannot decode much more than its canvas.
func (f *file) tilesFit(g gridInfo, tiles []uint32) error {
	var tw, th uint32

	for i, id := range tiles {
		t := f.meta.items[id]
		if t == nil {
			return ErrInvalid
		}

		p := f.meta.prop(t, "ispe")
		if p == nil || (i > 0 && (p.w != tw || p.h != th)) {
			return ErrInvalid
		}

		tw, th = p.w, p.h
	}

	fits := func(tile uint32, n, canvas int) bool {
		span := int64(tile) * int64(n)
		return span >= int64(canvas) && span-int64(tile) < int64(canvas) && span <= 2*int64(canvas)+64
	}

	if !fits(tw, g.cols, g.w) || !fits(th, g.rows, g.h) {
		return ErrInvalid
	}

	return nil
}

func (f *file) gridOf(it *item) (gridInfo, []uint32, error) {
	data, err := f.meta.data(it, f.src)
	if err != nil {
		return gridInfo{}, nil, err
	}

	g, err := parseGrid(data)
	if err != nil {
		return gridInfo{}, nil, err
	}

	tiles := f.meta.refsTo("dimg", it.id)
	if len(tiles) != g.rows*g.cols {
		return gridInfo{}, nil, ErrInvalid
	}

	return g, tiles, nil
}

// decodeImage decodes an item, stitching the tiles first when it is a grid.
func (f *file) decodeImage(it *item) (*hevc.Picture, error) {
	if it.unsupported {
		return nil, ErrUnsupported
	}

	if it.typ != "grid" {
		var dec itemDecoder

		return f.decodeItem(dec.use(f.workers(0)), it)
	}

	g, tiles, err := f.gridOf(it)
	if err != nil {
		return nil, err
	}

	if n := f.limit(); n > 0 && int64(g.w)*int64(g.h) > int64(n) {
		return nil, ErrUnsupported
	}

	// ISO/IEC 23008-12 6.6.2.3 has the grid's ispe give the size of the image it reconstructs, which is the canvas. A caller bounded
	// the image by that ispe, so a canvas larger than it is refused before it is allocated, rather than trimmed to it afterwards.
	if p := f.meta.prop(it, "ispe"); p == nil || uint64(g.w) > uint64(p.w) || uint64(g.h) > uint64(p.h) {
		return nil, ErrInvalid
	}

	if err := f.tilesFit(g, tiles); err != nil {
		return nil, err
	}

	return f.decodeTiles(g, tiles)
}

// decodeTiles decodes the tiles and copies each into its place in the output.
func (f *file) decodeTiles(g gridInfo, tiles []uint32) (*hevc.Picture, error) {
	if len(tiles) == 0 {
		return nil, ErrInvalid
	}

	var (
		out    *hevc.Picture
		tw, th int
		ready  = make(chan struct{})
		next   atomic.Int64
		fail   atomic.Pointer[error]
		wg     sync.WaitGroup
	)

	setErr := func(err error) { fail.CompareAndSwap(nil, &err) }

	next.Store(1)

	// The tiles already spread across the budget, so each one's wavefront
	// takes only what is left over rather than multiplying it.
	tileWorkers := f.workers(len(tiles))
	perTile := max(f.workers(0)/tileWorkers, 1)

	for range tileWorkers - 1 {
		wg.Add(1)

		go func() {
			defer wg.Done()

			// A panic here, in this package or in a tile's decoder, would end the process. It fails the grid instead, which
			// decodeTiles returns on its own goroutine once every worker has stopped.
			defer func() {
				if recover() != nil {
					setErr(ErrInvalid)
				}
			}()

			var dec itemDecoder

			dec.use(perTile)

			for {
				i := int(next.Add(1)) - 1
				if i >= len(tiles) || fail.Load() != nil {
					return
				}

				p, err := f.decodeTile(&dec, tiles[i])
				if err != nil {
					setErr(err)

					return
				}

				<-ready

				if fail.Load() != nil {
					p.Release()

					return
				}

				if p.CropW != tw || p.CropH != th ||
					p.ChromaFormat != out.ChromaFormat || p.BitDepth != out.BitDepth {
					p.Release()
					setErr(ErrInvalid)

					return
				}

				blit(out, p, g, i, tw, th)
				p.Release()
			}
		}()
	}

	var dec itemDecoder

	dec.use(perTile)

	func() {
		defer close(ready)

		// The workers wait on ready, so a panic decoding the first tile fails the grid and still lets them stop.
		defer func() {
			if recover() != nil {
				setErr(ErrInvalid)
			}
		}()

		p, err := f.decodeTile(&dec, tiles[0])
		if err != nil {
			setErr(err)

			return
		}

		defer p.Release()

		// 23008-12 6.6.2.3.1 has the tiles cover the canvas, and MIAF
		// 7.3.11.4.2 has the last row and column overlap it.
		tw, th = p.CropW, p.CropH
		if tw*g.cols < g.w || th*g.rows < g.h || (g.cols-1)*tw >= g.w || (g.rows-1)*th >= g.h {
			setErr(ErrInvalid)

			return
		}

		out = newGrid(p, g)

		blit(out, p, g, 0, tw, th)
	}()

	// A panic on this goroutine fails the grid too, so the workers stop at their next tile and are waited for below rather than
	// left decoding after the call returns.
	func() {
		defer func() {
			if recover() != nil {
				setErr(ErrInvalid)
			}
		}()

		for fail.Load() == nil {
			i := int(next.Add(1)) - 1
			if i >= len(tiles) {
				break
			}

			p, err := f.decodeTile(&dec, tiles[i])
			if err != nil {
				setErr(err)

				break
			}

			if p.CropW != tw || p.CropH != th ||
				p.ChromaFormat != out.ChromaFormat || p.BitDepth != out.BitDepth {
				p.Release()
				setErr(ErrInvalid)

				break
			}

			blit(out, p, g, i, tw, th)
			p.Release()
		}
	}()

	wg.Wait()

	if err := fail.Load(); err != nil {
		return nil, *err
	}

	return out, nil
}

func (f *file) decodeTile(dec *itemDecoder, id uint32) (*hevc.Picture, error) {
	t := f.meta.items[id]
	if t == nil {
		return nil, ErrInvalid
	}

	return f.decodeItem(dec, t)
}

// newGrid allocates the stitched picture, which may be smaller than the tiles
// cover.
func newGrid(first *hevc.Picture, g gridInfo) *hevc.Picture {
	sw, sh := subsampling(first.ChromaFormat)

	out := &hevc.Picture{
		Width:        g.w,
		Height:       g.h,
		CropW:        g.w,
		CropH:        g.h,
		ChromaFormat: first.ChromaFormat,
		BitDepth:     first.BitDepth,
		StrideY:      g.w,

		// The tiles' color description, which is the grid's unless a colr
		// box replaces it.
		ColorPrimaries: first.ColorPrimaries,
		ColorTransfer:  first.ColorTransfer,
		ColorMatrix:    first.ColorMatrix,
		FullRange:      first.FullRange,
	}

	if first.ChromaFormat != 0 {
		out.WidthC = (g.w + sw - 1) / sw
		out.HeightC = (g.h + sh - 1) / sh
		out.StrideC = out.WidthC
	}

	if first.BitDepth > 8 {
		out.Y16 = make([]uint16, out.StrideY*g.h)
		out.Cb16 = make([]uint16, out.StrideC*out.HeightC)
		out.Cr16 = make([]uint16, out.StrideC*out.HeightC)

		return out
	}

	out.Y = make([]uint8, out.StrideY*g.h)
	out.Cb = make([]uint8, out.StrideC*out.HeightC)
	out.Cr = make([]uint8, out.StrideC*out.HeightC)

	return out
}

func subsampling(chromaFormat int) (int, int) {
	switch chromaFormat {
	case 1:
		return 2, 2
	case 2:
		return 2, 1
	}

	return 1, 1
}

// blit copies tile i of the grid into its place in out.
func blit(out, p *hevc.Picture, g gridInfo, i, tw, th int) {
	sw, sh := subsampling(out.ChromaFormat)
	row, col := i/g.cols, i%g.cols

	for pl := range 3 {
		sx, sy := col*tw, row*th
		cw, ch := tw, th
		ow, oh := g.w, g.h
		ss, ds := p.StrideY, out.StrideY
		sox, soy := p.CropX, p.CropY

		if pl != 0 {
			if out.ChromaFormat == 0 {
				return
			}

			sx, sy = sx/sw, sy/sh
			cw, ch = cw/sw, ch/sh
			ow, oh = out.WidthC, out.HeightC
			ss, ds = p.StrideC, out.StrideC
			sox, soy = sox/sw, soy/sh
		}

		cw = min(cw, ow-sx)
		ch = min(ch, oh-sy)

		if cw <= 0 || ch <= 0 {
			continue
		}

		if out.BitDepth > 8 {
			src, dst := planes16(p, out, pl)
			for y := range ch {
				copy(dst[(sy+y)*ds+sx:][:cw], src[(soy+y)*ss+sox:][:cw])
			}

			continue
		}

		src, dst := planes8(p, out, pl)
		for y := range ch {
			copy(dst[(sy+y)*ds+sx:][:cw], src[(soy+y)*ss+sox:][:cw])
		}
	}
}

func planes8(src, dst *hevc.Picture, pl int) ([]uint8, []uint8) {
	switch pl {
	case 0:
		return src.Y, dst.Y
	case 1:
		return src.Cb, dst.Cb
	default:
		return src.Cr, dst.Cr
	}
}

func planes16(src, dst *hevc.Picture, pl int) ([]uint16, []uint16) {
	switch pl {
	case 0:
		return src.Y16, dst.Y16
	case 1:
		return src.Cb16, dst.Cb16
	default:
		return src.Cr16, dst.Cr16
	}
}

// gridAlpha assembles a grid's alpha from the auxiliary items on its tiles.
func (f *file) gridAlpha(it *item) (*hevc.Picture, error) {
	g, tiles, err := f.gridOf(it)
	if err != nil {
		return nil, err
	}

	alpha := make([]uint32, len(tiles))

	for i, id := range tiles {
		a := f.alphaOf(id)
		if a == nil {
			return nil, nil
		}

		alpha[i] = a.id
	}

	if err := f.tilesFit(g, alpha); err != nil {
		return nil, err
	}

	// tilesFit gives the alpha tiles one size, and the color tiles one size, so comparing the first of each bounds every alpha tile
	// by the tiles the canvas was bounded with.
	if err := f.alphaFits(f.meta.items[alpha[0]], f.meta.items[tiles[0]]); err != nil {
		return nil, err
	}

	return f.decodeTiles(g, alpha)
}
