package cardsig

import (
	"errors"
	"math/big"
)

// k1 holds the secp256k1 domain parameters (SEC 2 section 2.4.1): y^2 = x^3 + 7 over the prime field p, with base point (gx, gy) of
// prime order n. The standard library has no secp256k1, and verification only handles public values, so plain big.Int arithmetic is
// enough.
type k1 struct {
	p, n, gx, gy *big.Int
}

// k1Params returns fresh secp256k1 parameters.
func k1Params() k1 {
	hex := func(s string) *big.Int {
		value, _ := new(big.Int).SetString(s, 16)
		return value
	}
	return k1{
		p:  hex("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEFFFFFC2F"),
		n:  hex("FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFEBAAEDCE6AF48A03BBFD25E8CD0364141"),
		gx: hex("79BE667EF9DCBBAC55A06295CE870B07029BFCDB2DCE28D959F2815B16F81798"),
		gy: hex("483ADA7726A3C4655DA4FBFC0E1108A8FD17B448A68554199C47D08FFB10D4B8"),
	}
}

// k1Point is an affine secp256k1 point; nil coordinates are the point at infinity.
type k1Point struct {
	x, y *big.Int
}

func (p k1Point) infinite() bool { return p.x == nil }

// k1Key is a secp256k1 public key.
type k1Key struct {
	q k1Point
}

// newK1Key checks that (x, y) lies on secp256k1 and returns it as a key.
func newK1Key(x, y []byte) (*k1Key, error) {
	c := k1Params()
	px, py := new(big.Int).SetBytes(x), new(big.Int).SetBytes(y)
	if px.Cmp(c.p) >= 0 || py.Cmp(c.p) >= 0 {
		return nil, errors.New("the secp256k1 key is outside the field")
	}
	left := new(big.Int).Mul(py, py)
	left.Mod(left, c.p)
	right := new(big.Int).Mul(px, px)
	right.Mul(right, px).Add(right, big.NewInt(7)).Mod(right, c.p)
	if left.Cmp(right) != 0 {
		return nil, errors.New("the secp256k1 key is not on the curve")
	}
	return &k1Key{q: k1Point{x: px, y: py}}, nil
}

// add returns a + b.
func (c k1) add(a, b k1Point) k1Point {
	switch {
	case a.infinite():
		return b
	case b.infinite():
		return a
	}
	var slope *big.Int
	if a.x.Cmp(b.x) == 0 {
		sum := new(big.Int).Add(a.y, b.y)
		if sum.Mod(sum, c.p).Sign() == 0 {
			return k1Point{}
		}
		// Doubling: slope = 3x^2 / 2y.
		top := new(big.Int).Mul(a.x, a.x)
		top.Mul(top, big.NewInt(3))
		bottom := new(big.Int).Lsh(a.y, 1)
		bottom.Mod(bottom, c.p)
		slope = top.Mul(top, new(big.Int).ModInverse(bottom, c.p))
	} else {
		top := new(big.Int).Sub(b.y, a.y)
		bottom := new(big.Int).Sub(b.x, a.x)
		bottom.Mod(bottom, c.p)
		slope = top.Mul(top, new(big.Int).ModInverse(bottom, c.p))
	}
	slope.Mod(slope, c.p)
	x := new(big.Int).Mul(slope, slope)
	x.Sub(x, a.x).Sub(x, b.x).Mod(x, c.p)
	y := new(big.Int).Sub(a.x, x)
	y.Mul(y, slope).Sub(y, a.y).Mod(y, c.p)
	return k1Point{x: x, y: y}
}

// mul returns k * point by double-and-add.
func (c k1) mul(point k1Point, k *big.Int) k1Point {
	out := k1Point{}
	for i := k.BitLen() - 1; i >= 0; i-- {
		out = c.add(out, out)
		if k.Bit(i) == 1 {
			out = c.add(out, point)
		}
	}
	return out
}

// verify reports whether (r, s) is a valid ECDSA signature by key over digest (SEC 1 section 4.1.4).
func (key *k1Key) verify(digest []byte, r, s *big.Int) bool {
	c := k1Params()
	if r.Sign() <= 0 || s.Sign() <= 0 || r.Cmp(c.n) >= 0 || s.Cmp(c.n) >= 0 {
		return false
	}
	e := new(big.Int).SetBytes(digest)
	if excess := len(digest)*8 - c.n.BitLen(); excess > 0 {
		e.Rsh(e, uint(excess))
	}
	w := new(big.Int).ModInverse(s, c.n)
	u1 := new(big.Int).Mul(e, w)
	u1.Mod(u1, c.n)
	u2 := new(big.Int).Mul(r, w)
	u2.Mod(u2, c.n)
	sum := c.add(c.mul(k1Point{x: c.gx, y: c.gy}, u1), c.mul(key.q, u2))
	if sum.infinite() {
		return false
	}
	v := new(big.Int).Mod(sum.x, c.n)
	return v.Cmp(r) == 0
}
