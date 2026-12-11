package cardsig

import (
	"crypto/sha3"
	"errors"
	"math/big"
	"slices"
)

// Ed448 sizes from RFC 8032 section 5.2: encoded points and scalars take 57 bytes, signatures 114.
const (
	ed448Size      = 57
	ed448Signature = 2 * ed448Size
)

// ed448 holds the edwards448 parameters: x^2 + y^2 = 1 + d*x^2*y^2 over the prime field p, base point (bx, by) of prime order l. The
// standard library has no Ed448, and verification only handles public values, so plain big.Int arithmetic is enough.
type ed448 struct {
	p, d, l, bx, by *big.Int
}

// ed448Params returns fresh edwards448 parameters.
func ed448Params() ed448 {
	decimal := func(s string) *big.Int {
		value, _ := new(big.Int).SetString(s, 10)
		return value
	}
	p := new(big.Int).Lsh(big.NewInt(1), 448)
	p.Sub(p, new(big.Int).Lsh(big.NewInt(1), 224)).Sub(p, big.NewInt(1))
	l := new(big.Int).Lsh(big.NewInt(1), 446)
	l.Sub(l, decimal("13818066809895115352007386748515426880336692474882178609894547503885"))
	return ed448{
		p:  p,
		d:  new(big.Int).Sub(p, big.NewInt(39081)),
		l:  l,
		bx: decimal("224580040295924300187604334099896036246789641632564134246125461686950415467406032909029192869357953282578032075146446173674602635247710"),
		by: decimal("298819210078481492676017930443930673437544040154080242095928241372331506189835876003536878655418784733982303233503462500531545062832660"),
	}
}

// edPoint is an affine edwards448 point; the neutral element is (0, 1).
type edPoint struct {
	x, y *big.Int
}

// ed448Key is an Ed448 public key in encoded and decoded form.
type ed448Key struct {
	encoded []byte
	a       edPoint
}

// newEd448Key decodes a 57-byte Ed448 public key.
func newEd448Key(encoded []byte) (*ed448Key, error) {
	c := ed448Params()
	a, ok := c.decode(encoded)
	if !ok {
		return nil, errors.New("the Ed448 key is not a valid curve point")
	}
	return &ed448Key{encoded: slices.Clone(encoded), a: a}, nil
}

// littleEndian reads b as a little-endian unsigned integer.
func littleEndian(b []byte) *big.Int {
	reversed := slices.Clone(b)
	slices.Reverse(reversed)
	return new(big.Int).SetBytes(reversed)
}

// decode recovers a point from its RFC 8032 section 5.2.3 encoding.
func (c ed448) decode(encoded []byte) (edPoint, bool) {
	if len(encoded) != ed448Size {
		return edPoint{}, false
	}
	raw := slices.Clone(encoded)
	sign := uint(raw[ed448Size-1] >> 7)
	raw[ed448Size-1] &^= 0x80
	y := littleEndian(raw)
	if y.Cmp(c.p) >= 0 {
		return edPoint{}, false
	}
	// x^2 = (y^2 - 1) / (d*y^2 - 1); since p = 3 mod 4 the root candidate is u^3 * v * (u^5 * v^3)^((p-3)/4).
	yy := new(big.Int).Mul(y, y)
	yy.Mod(yy, c.p)
	u := new(big.Int).Sub(yy, big.NewInt(1))
	u.Mod(u, c.p)
	v := new(big.Int).Mul(c.d, yy)
	v.Sub(v, big.NewInt(1)).Mod(v, c.p)
	u3 := new(big.Int).Exp(u, big.NewInt(3), c.p)
	u5v3 := new(big.Int).Exp(u, big.NewInt(5), c.p)
	u5v3.Mul(u5v3, new(big.Int).Exp(v, big.NewInt(3), c.p)).Mod(u5v3, c.p)
	power := new(big.Int).Sub(c.p, big.NewInt(3))
	power.Rsh(power, 2)
	x := new(big.Int).Exp(u5v3, power, c.p)
	x.Mul(x, u3).Mul(x, v).Mod(x, c.p)
	check := new(big.Int).Mul(x, x)
	check.Mul(check, v).Mod(check, c.p)
	if check.Cmp(u) != 0 {
		return edPoint{}, false
	}
	if x.Sign() == 0 && sign == 1 {
		return edPoint{}, false
	}
	if x.Bit(0) != sign {
		x.Sub(c.p, x)
	}
	return edPoint{x: x, y: y}, true
}

// add returns a + b with the complete edwards448 addition law.
func (c ed448) add(a, b edPoint) edPoint {
	x1y2 := new(big.Int).Mul(a.x, b.y)
	y1x2 := new(big.Int).Mul(a.y, b.x)
	x1x2 := new(big.Int).Mul(a.x, b.x)
	y1y2 := new(big.Int).Mul(a.y, b.y)
	dxy := new(big.Int).Mul(c.d, x1x2)
	dxy.Mul(dxy, y1y2).Mod(dxy, c.p)
	xBottom := new(big.Int).Add(big.NewInt(1), dxy)
	xBottom.Mod(xBottom, c.p)
	yBottom := new(big.Int).Sub(big.NewInt(1), dxy)
	yBottom.Mod(yBottom, c.p)
	x := new(big.Int).Add(x1y2, y1x2)
	x.Mul(x, new(big.Int).ModInverse(xBottom, c.p)).Mod(x, c.p)
	y := new(big.Int).Sub(y1y2, x1x2)
	y.Mul(y, new(big.Int).ModInverse(yBottom, c.p)).Mod(y, c.p)
	return edPoint{x: x, y: y}
}

// mul returns k * point by double-and-add.
func (c ed448) mul(point edPoint, k *big.Int) edPoint {
	out := edPoint{x: big.NewInt(0), y: big.NewInt(1)}
	for i := k.BitLen() - 1; i >= 0; i-- {
		out = c.add(out, out)
		if k.Bit(i) == 1 {
			out = c.add(out, point)
		}
	}
	return out
}

// verify reports whether signature is a valid pure Ed448 signature by key over message with an empty context (RFC 8032 section 5.2.7).
func (key *ed448Key) verify(message, signature []byte) bool {
	if len(signature) != ed448Signature {
		return false
	}
	c := ed448Params()
	r, ok := c.decode(signature[:ed448Size])
	if !ok {
		return false
	}
	s := littleEndian(signature[ed448Size:])
	if s.Cmp(c.l) >= 0 {
		return false
	}
	// dom4(0, "") is "SigEd448" followed by the zero flag octet and the zero context length octet.
	hash := sha3.NewSHAKE256()
	hash.Write([]byte("SigEd448\x00\x00"))
	hash.Write(signature[:ed448Size])
	hash.Write(key.encoded)
	hash.Write(message)
	digest := make([]byte, ed448Signature)
	hash.Read(digest)
	k := littleEndian(digest)
	k.Mod(k, c.l)
	four := big.NewInt(4)
	left := c.mul(c.mul(edPoint{x: c.bx, y: c.by}, s), four)
	right := c.mul(c.add(r, c.mul(key.a, k)), four)
	return left.x.Cmp(right.x) == 0 && left.y.Cmp(right.y) == 0
}
