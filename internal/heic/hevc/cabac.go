package hevc

import (
	"math/bits"
	"sync"
)

const nContexts = 179

const (
	cabacBits = 16
	cabacMask = 1<<cabacBits - 1
)

// tables are the lookup tables slice data decoding reads, derived from the specification's tables.
type tables struct {
	// lpsRange is rangeTabLPS by the two range bits and then by the state, which is pStateIdx times two plus valMps.
	lpsRange [4][128]uint8
	// transState is the state after a bin, at 128 plus the state for the most probable symbol and at 127 minus it for the least
	// probable one.
	transState [256]uint8
	// scanOrder is ScanOrder[log2BlockSize][scanIdx] of 6.5.
	scanOrder [maxScanLog2 + 1][nScanOrders][]scanPos
	// sigCtxByCsbf is the position part of 9.3.4.2.5 by the two neighbouring sub-block flags.
	sigCtxByCsbf [4][numSbCoeff]uint8
}

// decodingTables builds the tables on first use and returns the same tables on every call. Each arithmetic decoder holds them from
// init, so the reads per bin and per coefficient are plain loads.
var decodingTables = sync.OnceValue(func() *tables {
	t := &tables{scanOrder: scanOrders(), sigCtxByCsbf: sigCtxByCsbf()}

	for g := range t.lpsRange {
		for st := range 64 {
			t.lpsRange[g][2*st] = rangeTabLPS[st][g]
			t.lpsRange[g][2*st+1] = rangeTabLPS[st][g]
		}
	}

	for st := range 64 {
		mps := st + 1
		if st >= 62 {
			mps = st
		}

		lps := int(transIdxLPS[st])

		for v := range 2 {
			s := 2*st + v

			t.transState[128+s] = uint8(2*mps + v)

			flipped := v
			if st == 0 {
				flipped = 1 - v
			}

			t.transState[127-s] = uint8(2*lps + flipped)
		}
	}

	return t
})

func normShift(r uint32) uint {
	return uint(9 - bits.Len32(r))
}

type cabac struct {
	low   uint32
	rng   uint32
	data  []byte
	pos   int
	state [nContexts]uint8
	tab   *tables
}

func (c *cabac) init(data []byte, off int) error {
	if off < 0 || off+2 > len(data) {
		return ErrInvalid
	}

	c.tab = decodingTables()
	c.data = data
	c.low = uint32(data[off])<<18 + uint32(data[off+1])<<10 + 1<<9
	c.rng = 0x1fe
	c.pos = off + 2

	return nil
}

func (c *cabac) initContexts(qp int32, t sliceType, cabacInit bool) {
	row := &initValues[initType(t, cabacInit)]

	for i := range c.state {
		c.state[i] = initState(row[i], qp)
	}
}

func initType(t sliceType, cabacInit bool) int {
	n := 2 - int(t)
	if cabacInit && t != sliceI {
		n ^= 3
	}

	return n
}

func initState(v uint8, qp int32) uint8 {
	m := int32(v>>4)*5 - 45
	n := int32(v&0x0f)<<3 - 16

	if qp < 0 {
		qp = 0
	} else if qp > 51 {
		qp = 51
	}

	s := 2*((m*qp>>4)+n) - 127
	s ^= s >> 31

	if s > 124 {
		s = 124 + s&1
	}

	return uint8(s)
}

func (c *cabac) byteAt(i int) uint32 {
	if i < len(c.data) {
		return uint32(c.data[i])
	}

	return 0
}

func (c *cabac) refill() {
	c.low += c.byteAt(c.pos)<<9 + c.byteAt(c.pos+1)<<1 - cabacMask
	c.pos += 2
}

func (c *cabac) refillShifted() {
	i := uint(bits.TrailingZeros32(c.low) - cabacBits)
	x := c.byteAt(c.pos)<<9 + c.byteAt(c.pos+1)<<1 - cabacMask
	c.low += x << i
	c.pos += 2
}

func (c *cabac) decodeBin(ctx int) uint32 {
	s := c.state[ctx]
	lps := uint32(c.tab.lpsRange[c.rng>>6&3][s])

	c.rng -= lps

	mask := uint32(int32(c.rng<<(cabacBits+1)-c.low) >> 31)

	c.low -= c.rng << (cabacBits + 1) & mask
	c.rng += (lps - c.rng) & mask

	signed := int32(s) ^ int32(mask)
	c.state[ctx] = c.tab.transState[128+signed]

	shift := normShift(c.rng)
	c.rng <<= shift
	c.low <<= shift

	if c.low&cabacMask == 0 {
		c.refillShifted()
	}

	return uint32(signed & 1)
}

func (c *cabac) decodeBypass() uint32 {
	c.low += c.low
	if c.low&cabacMask == 0 {
		c.refill()
	}

	r := c.rng << (cabacBits + 1)
	if c.low < r {
		return 0
	}

	c.low -= r

	return 1
}

func (c *cabac) decodeBypassBits(n int) uint32 {
	var v uint32

	for range n {
		v = v<<1 | c.decodeBypass()
	}

	return v
}

func (c *cabac) decodeTerminate() uint32 {
	c.rng -= 2

	if c.low >= c.rng<<(cabacBits+1) {
		return 1
	}

	if c.rng < 256 {
		c.rng <<= 1
		c.low <<= 1

		if c.low&cabacMask == 0 {
			c.refill()
		}
	}

	return 0
}

func (c *cabac) pcmOffset() int {
	n := c.pos

	if c.low&0x1 != 0 {
		n--
	}

	if c.low&0x1ff != 0 {
		n--
	}

	return n
}
