package cardsig

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The known-answer tests of this package read published vectors copied byte for byte into testdata:
//   - testdata/wycheproof: ecdsa_secp256k1_sha256_p1363_test.json, ecdh_secp256k1_webcrypto_test.json and ed448_test.json from
//     https://github.com/C2SP/wycheproof/tree/c0cfeee0654850a5f407628a00381e6e685227cd/testvectors_v1, unchanged.
//   - testdata/json-canonicalization: testdata/input/*.json and testdata/output/*.json from
//     https://github.com/cyberphone/json-canonicalization/tree/32a48195b9b20fe67b1795e39e4509f14d860b45, unchanged.
//   - testdata/rfc8032/ed448.json: every vector of RFC 8032 sections 7.4 and 7.5, extracted mechanically from
//     https://www.rfc-editor.org/rfc/rfc8032.txt (hex lines joined, page headers dropped) and checked against an independent Ed448
//     implementation and against the copies in Wycheproof's ed448_test.json.
//   - testdata/rfc8785: the section 3.2.2 sample, its section 3.2.4 bytes, the section 3.2.3 sorting sample with its expected order and
//     the Appendix B number table, extracted mechanically from https://www.rfc-editor.org/rfc/rfc8785.txt.
//   - testdata/jose/examples.json: the JWS examples and keys of RFC 7515 Appendices A.2, A.3, A.4, A.6.4 and E, RFC 8037 Appendices A.1
//     and A.4 and RFC 7520 sections 3.1, 3.4, 4.1, 4.2 and 4.3, extracted mechanically from the rfc-editor.org texts (line breaks inside
//     values removed) and verified with an independent JOSE-capable implementation before they were stored.

// vectorFile reads a file under testdata.
func vectorFile(t testing.TB, parts ...string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(append([]string{"testdata"}, parts...)...))
	if err != nil {
		t.Fatalf("reading the test vectors: %v", err)
	}
	return raw
}

// vectorJSON decodes a JSON file under testdata into into.
func vectorJSON(t testing.TB, into any, parts ...string) {
	t.Helper()
	if err := json.Unmarshal(vectorFile(t, parts...), into); err != nil {
		t.Fatalf("parsing the test vectors in %s: %v", filepath.Join(parts...), err)
	}
}

// unhex decodes a hexadecimal vector field, failing the test with the vector's name when the field is malformed.
func unhex(t testing.TB, name, text string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(text)
	if err != nil {
		t.Fatalf("%s: the hexadecimal field %q does not decode: %v", name, text, err)
	}
	return raw
}

// unbase64 decodes a base64url field without padding, failing the test with the vector's name when the field is malformed.
func unbase64(t testing.TB, name, text string) []byte {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil {
		t.Fatalf("%s: the base64url field %q does not decode: %v", name, text, err)
	}
	return raw
}

// b64 encodes raw as unpadded base64url, the encoding of every binary JOSE member.
func b64(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

// flipped returns a copy of raw with bit number bit inverted, counting from the least significant bit of the first octet.
func flipped(raw []byte, bit int) []byte {
	out := slices.Clone(raw)
	out[bit/8] ^= 1 << (bit % 8)
	return out
}

// wycheproofFile is the outer shape of a Wycheproof vector file.
type wycheproofFile[G any] struct {
	Algorithm     string `json:"algorithm"`
	NumberOfTests int    `json:"numberOfTests"`
	TestGroups    []G    `json:"testGroups"`
}

// wycheproofTest is one signature verification case of a Wycheproof vector file.
type wycheproofTest struct {
	ID      int      `json:"tcId"`
	Comment string   `json:"comment"`
	Flags   []string `json:"flags"`
	Msg     string   `json:"msg"`
	Sig     string   `json:"sig"`
	Result  string   `json:"result"`
}

// wants reports whether the case expects verification to succeed, failing the test on a result this file does not use.
func (c wycheproofTest) wants(t testing.TB, file string) bool {
	t.Helper()
	switch c.Result {
	case "valid":
		return true
	case "invalid":
		return false
	}
	t.Fatalf("Wycheproof %s tcId %d: unexpected result %q, want \"valid\" or \"invalid\"", file, c.ID, c.Result)
	return false
}
