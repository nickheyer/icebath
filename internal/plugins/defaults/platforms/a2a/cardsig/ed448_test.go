package cardsig

import (
	"bytes"
	"crypto/sha3"
	"fmt"
	"math/big"
	"slices"
	"testing"
)

// rfc8032Vector is one test vector of RFC 8032 section 7.4 (Ed448) or 7.5 (Ed448ph), all fields hexadecimal.
type rfc8032Vector struct {
	Section   string `json:"section"`
	Label     string `json:"label"`
	Algorithm string `json:"algorithm"`
	SecretKey string `json:"secretKey"`
	PublicKey string `json:"publicKey"`
	Message   string `json:"message"`
	Context   string `json:"context"`
	Signature string `json:"signature"`
}

// name labels the vector the way the RFC does.
func (v rfc8032Vector) name() string {
	return fmt.Sprintf("RFC 8032 section %s %q (%s)", v.Section, v.Label, v.Algorithm)
}

// phflag is the dom4 prehash flag of the vector's algorithm.
func (v rfc8032Vector) phflag() byte {
	if v.Algorithm == "Ed448ph" {
		return 1
	}
	return 0
}

// pure reports whether the vector is a plain Ed448 signature with an empty context, the only form JWS EdDSA uses (RFC 8037 section 3.1).
func (v rfc8032Vector) pure() bool {
	return v.Algorithm == "Ed448" && v.Context == ""
}

// rfc8032Vectors loads every RFC 8032 Ed448 and Ed448ph vector and checks that none went missing.
func rfc8032Vectors(t testing.TB) []rfc8032Vector {
	t.Helper()
	var vectors []rfc8032Vector
	vectorJSON(t, &vectors, "rfc8032", "ed448.json")
	labels := make([]string, 0, len(vectors))
	for _, v := range vectors {
		labels = append(labels, v.Label)
	}
	want := []string{"Blank", "1 octet", "1 octet (with context)", "11 octets", "12 octets", "13 octets", "64 octets", "256 octets",
		"1023 octets", "TEST abc", "TEST abc (with context)"}
	if !slices.Equal(labels, want) {
		t.Fatalf("RFC 8032 vectors: loaded %q, want %q", labels, want)
	}
	return vectors
}

// shake256 returns size octets of SHAKE256 over the concatenation of parts.
func shake256(size int, parts ...[]byte) []byte {
	hash := sha3.NewSHAKE256()
	for _, part := range parts {
		hash.Write(part)
	}
	out := make([]byte, size)
	hash.Read(out)
	return out
}

// dom4 is the RFC 8032 section 5.2 domain prefix for a prehash flag and a context.
func dom4(phflag byte, context []byte) []byte {
	return append(append([]byte("SigEd448"), phflag, byte(len(context))), context...)
}

// ed448Prehash applies PH: the identity for Ed448, SHAKE256(M, 64) for Ed448ph (RFC 8032 section 5.2).
func ed448Prehash(phflag byte, message []byte) []byte {
	if phflag == 1 {
		return shake256(64, message)
	}
	return message
}

// ed448Encode encodes a point as RFC 8032 section 5.2.2 describes: y in 57 little-endian octets with the low bit of x in the top bit.
func ed448Encode(point edPoint) []byte {
	out := point.y.FillBytes(make([]byte, ed448Size))
	slices.Reverse(out)
	out[ed448Size-1] |= byte(point.x.Bit(0)) << 7
	return out
}

// ed448Holds reports whether signature satisfies the RFC 8032 section 5.2.7 check [4][S]B = [4]R + [4][k]A under dom4(phflag, context),
// computed with the package's point decoding and group arithmetic. It covers the context and prehash vectors, which the pure verifier
// rightly refuses.
func ed448Holds(public []byte, phflag byte, context, message, signature []byte) bool {
	c := ed448Params()
	a, ok := c.decode(public)
	if !ok || len(signature) != ed448Signature {
		return false
	}
	r, ok := c.decode(signature[:ed448Size])
	if !ok {
		return false
	}
	s := littleEndian(signature[ed448Size:])
	if s.Cmp(c.l) >= 0 {
		return false
	}
	k := littleEndian(shake256(ed448Signature, dom4(phflag, context), signature[:ed448Size], public, ed448Prehash(phflag, message)))
	k.Mod(k, c.l)
	four := big.NewInt(4)
	left := c.mul(c.mul(edPoint{x: c.bx, y: c.by}, s), four)
	right := c.mul(c.add(r, c.mul(a, k)), four)
	return left.x.Cmp(right.x) == 0 && left.y.Cmp(right.y) == 0
}

// ed448Sign derives the public key of a 57-octet secret (RFC 8032 section 5.2.5) and signs message under dom4(phflag, context) (section
// 5.2.6) with the package's group arithmetic. Ed448 signing is deterministic, so the output must equal the published signatures.
func ed448Sign(secret []byte, phflag byte, context, message []byte) (public, signature []byte) {
	c := ed448Params()
	base := edPoint{x: c.bx, y: c.by}
	h := shake256(ed448Signature, secret)
	pruned := slices.Clone(h[:ed448Size])
	pruned[0] &= 0xfc
	pruned[ed448Size-1] = 0
	pruned[ed448Size-2] |= 0x80
	s := littleEndian(pruned)
	public = ed448Encode(c.mul(base, s))
	dom := dom4(phflag, context)
	prehashed := ed448Prehash(phflag, message)
	r := littleEndian(shake256(ed448Signature, dom, h[ed448Size:], prehashed))
	r.Mod(r, c.l)
	encodedR := ed448Encode(c.mul(base, r))
	k := littleEndian(shake256(ed448Signature, dom, encodedR, public, prehashed))
	k.Mul(k, s).Add(k, r).Mod(k, c.l)
	encodedS := k.FillBytes(make([]byte, ed448Size))
	slices.Reverse(encodedS)
	return public, append(encodedR, encodedS...)
}

// TestEd448RFC8032 checks every pure Ed448 vector of RFC 8032 section 7.4 through the verifier the JWS path uses, and that one flipped
// bit in the message, in R or in S makes each of them fail.
func TestEd448RFC8032(t *testing.T) {
	t.Parallel()
	pure := 0
	for _, v := range rfc8032Vectors(t) {
		if !v.pure() {
			continue
		}
		pure++
		t.Run(v.Label, func(t *testing.T) {
			t.Parallel()
			name := v.name()
			key, err := newEd448Key(unhex(t, name, v.PublicKey))
			if err != nil {
				t.Fatalf("%s: the published public key was refused: %v", name, err)
			}
			message, signature := unhex(t, name, v.Message), unhex(t, name, v.Signature)
			if !key.verify(message, signature) {
				t.Errorf("%s: the published signature did not verify, want it to verify", name)
			}
			// The empty message has no bit to flip, so its mutation is the one-octet message 0x00.
			changed := []byte{0}
			if len(message) > 0 {
				changed = flipped(message, 0)
			}
			mutations := []struct {
				what               string
				message, signature []byte
			}{
				{"message bit 0 flipped", changed, signature},
				{"R bit 0 flipped", message, flipped(signature, 0)},
				{"S bit 0 flipped", message, flipped(signature, 8*ed448Size)},
			}
			for _, m := range mutations {
				if key.verify(m.message, m.signature) {
					t.Errorf("%s with %s: the signature verified, want it refused", name, m.what)
				}
			}
		})
	}
	if pure != 8 {
		t.Errorf("RFC 8032 section 7.4: %d pure Ed448 vectors were checked, want 8", pure)
	}
}

// TestEd448RFC8032ContextAndPrehash covers the RFC 8032 vectors JWS EdDSA cannot carry: "1 octet (with context)" of section 7.4 and both
// Ed448ph vectors of section 7.5. JWS EdDSA is pure Ed448 with an empty context, so the package's verifier must refuse each of them (a
// context or prehash signature accepted as a pure one would break domain separation). Their own verification equation, with the
// published context and prehash, must still hold on the package's curve arithmetic, and fail after a flipped bit.
func TestEd448RFC8032ContextAndPrehash(t *testing.T) {
	t.Parallel()
	checked := 0
	for _, v := range rfc8032Vectors(t) {
		if v.pure() {
			continue
		}
		checked++
		t.Run(v.Label, func(t *testing.T) {
			t.Parallel()
			name := v.name()
			public := unhex(t, name, v.PublicKey)
			context, message, signature := unhex(t, name, v.Context), unhex(t, name, v.Message), unhex(t, name, v.Signature)
			key, err := newEd448Key(public)
			if err != nil {
				t.Fatalf("%s: the published public key was refused: %v", name, err)
			}
			if key.verify(message, signature) {
				t.Errorf("%s: the pure Ed448 verifier accepted a signature made with phflag %d and context %q, want it refused", name,
					v.phflag(), context)
			}
			if !ed448Holds(public, v.phflag(), context, message, signature) {
				t.Errorf("%s: the RFC 8032 section 5.2.7 equation with phflag %d and context %q does not hold on the package's curve "+
					"arithmetic, want it to hold", name, v.phflag(), context)
			}
			if ed448Holds(public, v.phflag(), context, flipped(message, 0), signature) ||
				ed448Holds(public, v.phflag(), context, message, flipped(signature, 0)) ||
				ed448Holds(public, v.phflag(), context, message, flipped(signature, 8*ed448Size)) {
				t.Errorf("%s: the verification equation still holds after a flipped bit in the message, R or S, want it to fail", name)
			}
		})
	}
	if checked != 3 {
		t.Errorf("RFC 8032: %d context or prehash vectors were checked, want 3", checked)
	}
}

// TestEd448RFC8032KeysAndSignatures derives every RFC 8032 Ed448 and Ed448ph public key from its published secret and re-creates every
// published signature on the package's curve arithmetic. Matching all eleven proves the scalar multiplication and the point encoding,
// and proves the signer the end-to-end card tests use.
func TestEd448RFC8032KeysAndSignatures(t *testing.T) {
	t.Parallel()
	for _, v := range rfc8032Vectors(t) {
		t.Run(v.Label, func(t *testing.T) {
			t.Parallel()
			name := v.name()
			public, signature := ed448Sign(unhex(t, name, v.SecretKey), v.phflag(), unhex(t, name, v.Context), unhex(t, name, v.Message))
			if want := unhex(t, name, v.PublicKey); !bytes.Equal(public, want) {
				t.Errorf("%s: derived public key %x, want %x", name, public, want)
			}
			if want := unhex(t, name, v.Signature); !bytes.Equal(signature, want) {
				t.Errorf("%s: produced signature %x, want %x", name, signature, want)
			}
		})
	}
}

// eddsaGroup is a test group of Wycheproof's EdDSA verification vectors.
type eddsaGroup struct {
	PublicKey struct {
		Curve string `json:"curve"`
		PK    string `json:"pk"`
	} `json:"publicKey"`
	PublicKeyJWK struct {
		Kty string `json:"kty"`
		Crv string `json:"crv"`
		X   string `json:"x"`
	} `json:"publicKeyJwk"`
	Tests []wycheproofTest `json:"tests"`
}

// TestEd448Wycheproof runs every case of Wycheproof's ed448_test.json through the JWS EdDSA path with the group's JWK: valid signatures,
// the RFC 8032 known answers, the context vector (invalid for a pure verifier), truncated and padded signatures, every modified bit of R,
// non-canonical encodings of R, and S replaced by S + L, S + 2^446 and similar.
func TestEd448Wycheproof(t *testing.T) {
	t.Parallel()
	const file = "ed448_test.json"
	var vectors wycheproofFile[eddsaGroup]
	vectorJSON(t, &vectors, "wycheproof", file)
	total := 0
	for _, group := range vectors.TestGroups {
		if group.PublicKey.Curve != "edwards448" || group.PublicKeyJWK.Crv != "Ed448" {
			t.Fatalf("Wycheproof %s: a group uses curve %q (JWK %q), want edwards448", file, group.PublicKey.Curve, group.PublicKeyJWK.Crv)
		}
		key := Key{Kty: group.PublicKeyJWK.Kty, Crv: group.PublicKeyJWK.Crv, X: group.PublicKeyJWK.X}
		if raw := unbase64(t, file, key.X); !bytes.Equal(raw, unhex(t, file, group.PublicKey.PK)) {
			t.Fatalf("Wycheproof %s: the group JWK x %q does not match its public key %s", file, key.X, group.PublicKey.PK)
		}
		for _, c := range group.Tests {
			total++
			t.Run(fmt.Sprintf("tcId %d", c.ID), func(t *testing.T) {
				t.Parallel()
				name := fmt.Sprintf("Wycheproof %s tcId %d (%q, flags %v)", file, c.ID, c.Comment, c.Flags)
				want := c.wants(t, file)
				got, err := verifyWith(key, "EdDSA", unhex(t, name, c.Msg), unhex(t, name, c.Sig))
				if err != nil {
					t.Fatalf("%s: the group key was refused: %v", name, err)
				}
				if got != want {
					t.Errorf("%s: verification returned %v, want %v (result %q)", name, got, want, c.Result)
				}
			})
		}
	}
	if total != vectors.NumberOfTests || total != 87 {
		t.Errorf("Wycheproof %s: ran %d cases, the file declares %d, want 87", file, total, vectors.NumberOfTests)
	}
}

// TestEd448KeyRefusal checks that public keys RFC 8032 section 5.2.3 cannot decode are refused as unusable keys rather than tried.
func TestEd448KeyRefusal(t *testing.T) {
	t.Parallel()
	c := ed448Params()
	littleEndianBytes := func(value *big.Int, sign bool) []byte {
		out := value.FillBytes(make([]byte, ed448Size))
		slices.Reverse(out)
		if sign {
			out[ed448Size-1] |= 0x80
		}
		return out
	}
	// The smallest y whose x^2 = (y^2 - 1) / (d y^2 - 1) is a quadratic non-residue, found with the Jacobi symbol so the case does not
	// depend on the package's square root.
	nonSquare := big.NewInt(2)
	for ; ; nonSquare.Add(nonSquare, big.NewInt(1)) {
		yy := new(big.Int).Mul(nonSquare, nonSquare)
		u := new(big.Int).Sub(yy, big.NewInt(1))
		v := new(big.Int).Mul(c.d, yy)
		v.Sub(v, big.NewInt(1)).Mod(v, c.p)
		x2 := u.Mul(u, new(big.Int).ModInverse(v, c.p)).Mod(u, c.p)
		if big.Jacobi(x2, c.p) == -1 {
			break
		}
	}
	allOnes := bytes.Repeat([]byte{0xff}, ed448Size)
	allOnes[ed448Size-1] = 0x7f
	cases := []struct {
		what string
		x    []byte
	}{
		{"56 octets", make([]byte, ed448Size-1)},
		{"58 octets", make([]byte, ed448Size+1)},
		{"y = p", littleEndianBytes(c.p, false)},
		{"y = p + 1", littleEndianBytes(new(big.Int).Add(c.p, big.NewInt(1)), false)},
		{"unused bits 448 to 454 set", allOnes},
		{"y = 1 with the sign of x set (x = 0 has no negative)", littleEndianBytes(big.NewInt(1), true)},
		{fmt.Sprintf("y = %s, which has no x on the curve", nonSquare), littleEndianBytes(nonSquare, false)},
	}
	signature := make([]byte, ed448Signature)
	for _, each := range cases {
		if _, err := newEd448Key(each.x); err == nil {
			t.Errorf("RFC 8032 section 5.2.3, public key with %s: newEd448Key accepted it, want it refused", each.what)
		}
		if _, err := verifyWith(Key{Kty: "OKP", Crv: "Ed448", X: b64(each.x)}, "EdDSA", []byte("input"), signature); err == nil {
			t.Errorf("RFC 8032 section 5.2.3, public key with %s: the JWS path used it, want an unusable-key error", each.what)
		}
	}
}
