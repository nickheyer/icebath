package cardsig

import (
	"crypto/sha256"
	"fmt"
	"math/big"
	"slices"
	"testing"
)

// ecdsaGroup is a test group of Wycheproof's IEEE P1363 ECDSA verification vectors.
type ecdsaGroup struct {
	PublicKey struct {
		Curve        string `json:"curve"`
		Uncompressed string `json:"uncompressed"`
	} `json:"publicKey"`
	SHA   string           `json:"sha"`
	Tests []wycheproofTest `json:"tests"`
}

// TestES256KWycheproof runs every case of Wycheproof's ecdsa_secp256k1_sha256_p1363_test.json, the fixed-width R || S form JWS ES256K
// carries (RFC 8812 section 3.2), through the package's ES256K path with each group's key as a JWK. The file covers plain valid
// signatures, r and s of 0, 1, n - 1, n, n + 1, p and p + 1, r + n and s + n, the point at infinity during verification, high-s
// signatures (valid in this encoding, as with upstream's verifier, which hands ES256K to OpenSSL through PyJWT and accepts high s),
// wrong-length signatures, and the EdgeCaseShamirMultiplication, SpecialCaseHash, ArithmeticError and PointDuplication edge cases.
func TestES256KWycheproof(t *testing.T) {
	t.Parallel()
	const file = "ecdsa_secp256k1_sha256_p1363_test.json"
	var vectors wycheproofFile[ecdsaGroup]
	vectorJSON(t, &vectors, "wycheproof", file)
	total := 0
	flags := map[string]int{}
	for _, group := range vectors.TestGroups {
		if group.PublicKey.Curve != "secp256k1" || group.SHA != "SHA-256" {
			t.Fatalf("Wycheproof %s: a group uses %s with %s, want secp256k1 with SHA-256", file, group.PublicKey.Curve, group.SHA)
		}
		point := unhex(t, file, group.PublicKey.Uncompressed)
		if len(point) != 65 || point[0] != 4 {
			t.Fatalf("Wycheproof %s: the uncompressed public key %s is not 65 octets starting with 04", file, group.PublicKey.Uncompressed)
		}
		key := Key{Kty: "EC", Crv: "secp256k1", X: b64(point[1:33]), Y: b64(point[33:])}
		for _, c := range group.Tests {
			total++
			for _, flag := range c.Flags {
				flags[flag]++
			}
			t.Run(fmt.Sprintf("tcId %d", c.ID), func(t *testing.T) {
				t.Parallel()
				name := fmt.Sprintf("Wycheproof %s tcId %d (%q, flags %v)", file, c.ID, c.Comment, c.Flags)
				want := c.wants(t, file)
				got, err := verifyWith(key, "ES256K", unhex(t, name, c.Msg), unhex(t, name, c.Sig))
				if err != nil {
					t.Fatalf("%s: the group key %s was refused: %v", name, group.PublicKey.Uncompressed, err)
				}
				if got != want {
					t.Errorf("%s: verification returned %v, want %v (result %q)", name, got, want, c.Result)
				}
			})
		}
	}
	if total != vectors.NumberOfTests || total != 252 {
		t.Errorf("Wycheproof %s: ran %d cases, the file declares %d, want 252", file, total, vectors.NumberOfTests)
	}
	for _, flag := range []string{"ValidSignature", "InvalidSignature", "RangeCheck", "IntegerOverflow", "ModifiedInteger", "SignatureSize",
		"EdgeCaseShamirMultiplication", "SpecialCaseHash", "ArithmeticError", "PointDuplication", "ModularInverse", "SmallRandS",
		"EdgeCasePublicKey"} {
		if flags[flag] == 0 {
			t.Errorf("Wycheproof %s: no case carries the flag %s", file, flag)
		}
	}
}

// ecdhWebcryptoGroup is a test group of Wycheproof's ECDH vectors with JWK keys. The JWKs name secp256k1 "P-256K", the WebCrypto name.
type ecdhWebcryptoGroup struct {
	Curve string `json:"curve"`
	Tests []struct {
		ID      int      `json:"tcId"`
		Comment string   `json:"comment"`
		Flags   []string `json:"flags"`
		Public  struct {
			Kty string `json:"kty"`
			Crv string `json:"crv"`
			X   string `json:"x"`
			Y   string `json:"y"`
		} `json:"public"`
		Private struct {
			D string `json:"d"`
			X string `json:"x"`
			Y string `json:"y"`
		} `json:"private"`
		Shared string `json:"shared"`
		Result string `json:"result"`
	} `json:"tests"`
}

// ecdhWebcrypto loads Wycheproof's ecdh_secp256k1_webcrypto_test.json.
func ecdhWebcrypto(t testing.TB) wycheproofFile[ecdhWebcryptoGroup] {
	t.Helper()
	var vectors wycheproofFile[ecdhWebcryptoGroup]
	vectorJSON(t, &vectors, "wycheproof", "ecdh_secp256k1_webcrypto_test.json")
	return vectors
}

// TestK1WycheproofECDH uses Wycheproof's secp256k1 ECDH vectors as known answers for the package's secp256k1 arithmetic and key checks:
//   - every valid case: the public key is accepted, [d]G equals the published public point of d, and the x-coordinate of [d]Q equals the
//     published shared secret (the cases include points that hit doubling and addition-chain edge cases);
//   - every public point that is not on the curve, including (0, 0), is refused as a key (the point at infinity has no JWK encoding, and
//     (0, 0) is how a careless encoder writes it);
//   - every key of another curve is refused for ES256K.
func TestK1WycheproofECDH(t *testing.T) {
	t.Parallel()
	const file = "ecdh_secp256k1_webcrypto_test.json"
	vectors := ecdhWebcrypto(t)
	total, offCurve, otherCurve := 0, 0, 0
	signature := slices.Repeat([]byte{1}, 64)
	for _, group := range vectors.TestGroups {
		if group.Curve != "P-256K" {
			t.Fatalf("Wycheproof %s: a group uses curve %q, want P-256K", file, group.Curve)
		}
		for _, c := range group.Tests {
			total++
			name := fmt.Sprintf("Wycheproof %s tcId %d (%q, flags %v)", file, c.ID, c.Comment, c.Flags)
			if c.Result != "valid" {
				if c.Result != "invalid" {
					t.Fatalf("%s: unexpected result %q", name, c.Result)
				}
				x, y := unbase64(t, name, c.Public.X), unbase64(t, name, c.Public.Y)
				if c.Public.Crv != "P-256K" {
					otherCurve++
					key := Key{Kty: c.Public.Kty, Crv: c.Public.Crv, X: c.Public.X, Y: c.Public.Y}
					if _, err := verifyWith(key, "ES256K", []byte("input"), signature); err == nil {
						t.Errorf("%s: a %s key was used for ES256K, want an unusable-key error", name, c.Public.Crv)
					}
					continue
				}
				offCurve++
				if _, err := newK1Key(x, y); err == nil {
					t.Errorf("%s: the public point (%x, %x) was accepted, want it refused as not on secp256k1", name, x, y)
				}
				key := Key{Kty: "EC", Crv: "secp256k1", X: c.Public.X, Y: c.Public.Y}
				if _, err := verifyWith(key, "ES256K", []byte("input"), signature); err == nil {
					t.Errorf("%s: the JWS path used the off-curve key, want an unusable-key error", name)
				}
				continue
			}
			t.Run(fmt.Sprintf("tcId %d", c.ID), func(t *testing.T) {
				t.Parallel()
				curve := k1Params()
				public, err := newK1Key(unbase64(t, name, c.Public.X), unbase64(t, name, c.Public.Y))
				if err != nil {
					t.Fatalf("%s: the valid public key was refused: %v", name, err)
				}
				d := new(big.Int).SetBytes(unbase64(t, name, c.Private.D))
				own := curve.mul(k1Point{x: curve.gx, y: curve.gy}, d)
				wantX, wantY := new(big.Int).SetBytes(unbase64(t, name, c.Private.X)), new(big.Int).SetBytes(unbase64(t, name, c.Private.Y))
				switch {
				case own.infinite():
					t.Errorf("%s: [d]G is the point at infinity, want (%x, %x)", name, wantX, wantY)
				case own.x.Cmp(wantX) != 0 || own.y.Cmp(wantY) != 0:
					t.Errorf("%s: [d]G = (%x, %x), want (%x, %x)", name, own.x, own.y, wantX, wantY)
				}
				shared := curve.mul(public.q, d)
				if shared.infinite() {
					t.Fatalf("%s: [d]Q is the point at infinity, want x = %s", name, c.Shared)
				}
				if got := fmt.Sprintf("%064x", shared.x); got != c.Shared {
					t.Errorf("%s: x([d]Q) = %s, want %s", name, got, c.Shared)
				}
			})
		}
	}
	if total != vectors.NumberOfTests || total != 496 || offCurve != 18 || otherCurve != 5 {
		t.Errorf("Wycheproof %s: ran %d cases (%d off-curve keys, %d other-curve keys), the file declares %d, want 496 (18, 5)", file, total,
			offCurve, otherCurve, vectors.NumberOfTests)
	}
}

// TestK1KeyRefusal checks the coordinate rules the curve equation alone does not cover: a coordinate at or above p is refused even when
// its residue would satisfy the equation, and JWK coordinates of the wrong width are refused for ES256K (RFC 8812 section 3.1 with RFC
// 7518 section 6.2.1.2).
func TestK1KeyRefusal(t *testing.T) {
	t.Parallel()
	c := k1Params()
	// The generator with p added to y: y mod p is on the curve, but the encoding is not canonical. It needs 33 octets, so the check runs on
	// the curve key constructor directly, and x = p (which reduces to 0) checks the x bound within 32 octets.
	if _, err := newK1Key(c.gx.Bytes(), new(big.Int).Add(c.gy, c.p).Bytes()); err == nil {
		t.Errorf("secp256k1 key (Gx, Gy + p): accepted, want it refused as outside the field")
	}
	if _, err := newK1Key(c.p.Bytes(), c.gy.FillBytes(make([]byte, 32))); err == nil {
		t.Errorf("secp256k1 key (p, Gy): accepted, want it refused as outside the field")
	}
	signature := slices.Repeat([]byte{1}, 64)
	gx, gy := c.gx.FillBytes(make([]byte, 32)), c.gy.FillBytes(make([]byte, 32))
	for _, each := range []struct {
		what string
		x, y []byte
	}{
		{"x of 31 octets", gx[1:], gy},
		{"y of 33 octets", gx, append([]byte{0}, gy...)},
	} {
		key := Key{Kty: "EC", Crv: "secp256k1", X: b64(each.x), Y: b64(each.y)}
		if _, err := verifyWith(key, "ES256K", []byte("input"), signature); err == nil {
			t.Errorf("secp256k1 JWK with %s: the JWS path used it, want an unusable-key error", each.what)
		}
	}
	// The generator itself is a valid key, so the refusals above are about the encoding and not the point.
	if _, err := verifyWith(Key{Kty: "EC", Crv: "secp256k1", X: b64(gx), Y: b64(gy)}, "ES256K", []byte("input"), signature); err != nil {
		t.Errorf("secp256k1 JWK of the generator: refused (%v), want it usable", err)
	}
}

// k1Sign signs input under ES256K (SEC 1 section 4.1.3 over SHA-256, encoded as R || S) with the private scalar d on the package's curve
// arithmetic. The nonce is derived from d and the digest, so the signature is reproducible. The end-to-end card tests use it with a
// published Wycheproof key pair whose [d]G TestK1WycheproofECDH checks.
func k1Sign(d *big.Int, input []byte) []byte {
	c := k1Params()
	sum := sha256.Sum256(input)
	e := new(big.Int).SetBytes(sum[:])
	for counter := byte(0); ; counter++ {
		seed := sha256.Sum256(append(append(d.FillBytes(make([]byte, 32)), sum[:]...), counter))
		k := new(big.Int).SetBytes(seed[:])
		k.Mod(k, c.n)
		if k.Sign() == 0 {
			continue
		}
		r := c.mul(k1Point{x: c.gx, y: c.gy}, k).x
		r = new(big.Int).Mod(r, c.n)
		if r.Sign() == 0 {
			continue
		}
		s := new(big.Int).Mul(r, d)
		s.Add(s, e).Mul(s, new(big.Int).ModInverse(k, c.n)).Mod(s, c.n)
		if s.Sign() == 0 {
			continue
		}
		return append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	}
}
