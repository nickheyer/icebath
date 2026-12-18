package cardsig

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/asn1"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// joseExamples is testdata/jose/examples.json: published JWS examples with the JWKs that verify them.
type joseExamples struct {
	Keys    map[string]map[string]string `json:"keys"`
	Compact []struct {
		Source string `json:"source"`
		Key    string `json:"key"`
		JWS    string `json:"jws"`
	} `json:"compact"`
	General struct {
		Source string   `json:"source"`
		Keys   []string `json:"keys"`
		JWS    struct {
			Payload    string                       `json:"payload"`
			Signatures []map[string]json.RawMessage `json:"signatures"`
		} `json:"jws"`
	} `json:"general"`
	Critical struct {
		Source string `json:"source"`
		JWS    string `json:"jws"`
	} `json:"critical"`
}

// loadJOSE reads the published JWS examples.
func loadJOSE(t testing.TB) joseExamples {
	t.Helper()
	var examples joseExamples
	vectorJSON(t, &examples, "jose", "examples.json")
	if len(examples.Compact) != 7 || len(examples.General.JWS.Signatures) != 2 || len(examples.Keys) != 6 {
		t.Fatalf("JOSE examples: loaded %d compact, %d general and %d keys, want 7, 2 and 6", len(examples.Compact),
			len(examples.General.JWS.Signatures), len(examples.Keys))
	}
	return examples
}

// publicJWK returns jwk without its private members.
func publicJWK(jwk map[string]string) map[string]string {
	out := maps.Clone(jwk)
	for _, private := range []string{"d", "p", "q", "dp", "dq", "qi"} {
		delete(out, private)
	}
	return out
}

// trust loads keys as trust anchors through Load, the way operators configure them. Keys sharing a kid collapse into one signer, as the
// two RFC 7520 example keys do.
func trust(t testing.TB, keys ...map[string]string) Signers {
	t.Helper()
	jwks, err := json.Marshal(map[string]any{"keys": keys})
	if err != nil {
		t.Fatalf("encoding the trusted JWKS: %v", err)
	}
	handles := map[string]bool{}
	for i, key := range keys {
		handle := key["kid"]
		if handle == "" {
			handle = fmt.Sprintf("\x00%d", i)
		}
		handles[handle] = true
	}
	signers, err := Load(string(jwks))
	if err != nil || len(signers) != len(handles) {
		t.Fatalf("loading the trusted JWKS %s: %d signers (%v), want %d", jwks, len(signers), err, len(handles))
	}
	return signers
}

// entryOf builds a JWS "signatures" entry from its members.
func entryOf(t testing.TB, members map[string]any) map[string]json.RawMessage {
	t.Helper()
	out := map[string]json.RawMessage{}
	for name, value := range members {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatalf("encoding the entry member %s: %v", name, err)
		}
		out[name] = raw
	}
	return out
}

// TestPublishedJWSExamples runs the published JWS examples of RFC 7515 (RS256, ES256, ES512), RFC 8037 (EdDSA with Ed25519) and RFC 7520
// (RS256, PS384, ES512) through the package's JWS entry check with the published JWKs loaded as trust anchors. Each must verify, and fail
// after a flipped bit in the signature or in the payload, and against every other published key.
func TestPublishedJWSExamples(t *testing.T) {
	t.Parallel()
	examples := loadJOSE(t)
	for _, example := range examples.Compact {
		t.Run(example.Source, func(t *testing.T) {
			parts := strings.Split(example.JWS, ".")
			if len(parts) != 3 {
				t.Fatalf("%s: the JWS has %d parts, want 3", example.Source, len(parts))
			}
			protected, payload := parts[0], parts[1]
			signature := unbase64(t, example.Source, parts[2])
			signers := trust(t, publicJWK(examples.Keys[example.Key]))
			entry := func(signature []byte) map[string]json.RawMessage {
				return entryOf(t, map[string]any{"protected": protected, "signature": b64(signature)})
			}
			if !verifyEntry(entry(signature), payload, signers) {
				t.Errorf("%s: the published JWS did not verify against its published key, want it to verify", example.Source)
			}
			if verifyEntry(entry(flipped(signature, 0)), payload, signers) {
				t.Errorf("%s: the JWS verified with bit 0 of the signature flipped, want it refused", example.Source)
			}
			if verifyEntry(entry(signature), b64(flipped(unbase64(t, example.Source, payload), 0)), signers) {
				t.Errorf("%s: the JWS verified with bit 0 of the payload flipped, want it refused", example.Source)
			}
			var others []map[string]string
			for name, key := range examples.Keys {
				if name != example.Key {
					others = append(others, publicJWK(key))
				}
			}
			if verifyEntry(entry(signature), payload, trust(t, others...)) {
				t.Errorf("%s: the JWS verified against keys that did not sign it, want it refused", example.Source)
			}
		})
	}
	t.Run(examples.General.Source, func(t *testing.T) {
		general := examples.General
		var both []map[string]string
		for _, name := range general.Keys {
			both = append(both, publicJWK(examples.Keys[name]))
		}
		for i, entry := range general.JWS.Signatures {
			if !verifyEntry(entry, general.JWS.Payload, trust(t, both...)) {
				t.Errorf("%s signature %d: did not verify against the published keys, want it to verify", general.Source, i)
			}
			// Each signature verifies only against its own key: the RS256 one with the RSA key, the ES256 one with the P-256 key.
			if verifyEntry(entry, general.JWS.Payload, trust(t, publicJWK(examples.Keys[general.Keys[1-i]]))) {
				t.Errorf("%s signature %d: verified against the other signature's key, want it refused", general.Source, i)
			}
		}
	})
	t.Run(examples.Critical.Source, func(t *testing.T) {
		// RFC 7515 Appendix E: this JWS must be rejected by every implementation (it is also unsigned, with "alg" "none").
		parts := strings.Split(examples.Critical.JWS, ".")
		if len(parts) != 3 {
			t.Fatalf("%s: the JWS has %d parts, want 3", examples.Critical.Source, len(parts))
		}
		var all []map[string]string
		for _, key := range examples.Keys {
			all = append(all, publicJWK(key))
		}
		if verifyEntry(entryOf(t, map[string]any{"protected": parts[0], "signature": parts[2]}), parts[1], trust(t, all...)) {
			t.Errorf("%s: the JWS was accepted, want it rejected", examples.Critical.Source)
		}
	})
}

// sampleCard is an A2A Agent Card with the members canonicalization has to normalize: escapes, non-ASCII text, HTML-sensitive text and
// numbers in non-canonical forms.
const sampleCard = `{
  "protocolVersion": "1.0",
  "name": "Résumé Agent ☃",
  "description": "Plans trips </script> & answers \"quoted\" questions\n",
  "url": "https://agent.example/a2a",
  "version": "2.4.1",
  "capabilities": {"streaming": true, "pushNotifications": false},
  "defaultInputModes": ["text/plain"],
  "defaultOutputModes": ["text/plain", "application/json"],
  "skills": [{"id": "plan", "name": "Plan", "tags": ["travel", "😀"], "examples": ["Book 2 rooms"]}],
  "limits": {"timeout": 1.50, "large": 1E21, "small": 0.0000001, "count": -0}
}`

// cardKey signs JWS signing inputs for the end-to-end card tests and carries the public JWK that verifies them.
type cardKey struct {
	jwk  map[string]string
	sign func(t testing.TB, alg string, input []byte) []byte
}

// withKid returns the key's public JWK with a "kid" and, when alg is not blank, an "alg" pin.
func (k cardKey) withKid(kid, alg string) map[string]string {
	out := maps.Clone(k.jwk)
	out["kid"] = kid
	if alg != "" {
		out["alg"] = alg
	}
	return out
}

// jwsHashes names the digest of every RSA and ECDSA JWS algorithm (RFC 7518 sections 3.3 to 3.5).
var jwsHashes = map[string]crypto.Hash{"RS256": crypto.SHA256, "RS384": crypto.SHA384, "RS512": crypto.SHA512, "PS256": crypto.SHA256,
	"PS384": crypto.SHA384, "PS512": crypto.SHA512, "ES256": crypto.SHA256, "ES384": crypto.SHA384, "ES512": crypto.SHA512}

// jwsDigest hashes input with the digest alg names.
func jwsDigest(t testing.TB, alg string, input []byte) (crypto.Hash, []byte) {
	t.Helper()
	hash, ok := jwsHashes[alg]
	if !ok {
		t.Fatalf("no digest is defined for %s", alg)
	}
	writer := hash.New()
	writer.Write(input)
	return hash, writer.Sum(nil)
}

// bigField decodes a base64url JWK member as an unsigned integer.
func bigField(t testing.TB, jwk map[string]string, name string) *big.Int {
	t.Helper()
	return new(big.Int).SetBytes(unbase64(t, "JWK member "+name, jwk[name]))
}

// rsaCardKey is the RSA key of RFC 7515 Appendix A.2, signing RS* with RSASSA-PKCS1-v1_5 and PS* with RSASSA-PSS whose salt is as long
// as the digest (RFC 7518 section 3.5).
func rsaCardKey(t testing.TB, examples joseExamples) cardKey {
	t.Helper()
	jwk := examples.Keys["rfc7515-a2"]
	private := &rsa.PrivateKey{
		PublicKey: rsa.PublicKey{N: bigField(t, jwk, "n"), E: int(bigField(t, jwk, "e").Int64())},
		D:         bigField(t, jwk, "d"),
		Primes:    []*big.Int{bigField(t, jwk, "p"), bigField(t, jwk, "q")},
	}
	if err := private.Validate(); err != nil {
		t.Fatalf("RFC 7515 Appendix A.2 RSA key: %v", err)
	}
	private.Precompute()
	return cardKey{jwk: publicJWK(jwk), sign: func(t testing.TB, alg string, input []byte) []byte {
		hash, sum := jwsDigest(t, alg, input)
		var signature []byte
		var err error
		if strings.HasPrefix(alg, "PS") {
			signature, err = rsa.SignPSS(rand.Reader, private, hash, sum, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
		} else {
			signature, err = rsa.SignPKCS1v15(nil, private, hash, sum)
		}
		if err != nil {
			t.Fatalf("signing with the RSA key under %s: %v", alg, err)
		}
		return signature
	}}
}

// ecCardKey is an ECDSA key from its private scalar, signing deterministically (RFC 6979) and encoding the signature as the fixed-width
// R || S of RFC 7518 section 3.4.
func ecCardKey(t testing.TB, curve elliptic.Curve, d []byte) cardKey {
	t.Helper()
	private, err := ecdsa.ParseRawPrivateKey(curve, d)
	if err != nil {
		t.Fatalf("%s private key: %v", curve.Params().Name, err)
	}
	point, err := private.PublicKey.Bytes()
	if err != nil {
		t.Fatalf("%s public key: %v", curve.Params().Name, err)
	}
	size := (curve.Params().BitSize + 7) / 8
	jwk := map[string]string{"kty": "EC", "crv": curve.Params().Name, "x": b64(point[1 : 1+size]), "y": b64(point[1+size:])}
	return cardKey{jwk: jwk, sign: func(t testing.TB, alg string, input []byte) []byte {
		hash, sum := jwsDigest(t, alg, input)
		der, err := private.Sign(nil, sum, hash)
		if err != nil {
			t.Fatalf("signing with the %s key under %s: %v", curve.Params().Name, alg, err)
		}
		var parsed struct{ R, S *big.Int }
		if _, err := asn1.Unmarshal(der, &parsed); err != nil {
			t.Fatalf("decoding the %s signature: %v", curve.Params().Name, err)
		}
		return append(parsed.R.FillBytes(make([]byte, size)), parsed.S.FillBytes(make([]byte, size))...)
	}}
}

// cardKeys holds one signing key per key type for the end-to-end card tests, and a P-256 key nobody trusts. Every key is published
// except the P-384 and untrusted ones, which RFC 7515, 7520 and 8037 do not provide and which are derived from fixed labels instead.
type cardKeys struct {
	rsa, p256, p384, p521, k1, ed25519, ed448, untrusted cardKey
}

// newCardKeys builds the end-to-end signing keys.
func newCardKeys(t testing.TB) cardKeys {
	t.Helper()
	examples := loadJOSE(t)
	var keys cardKeys
	keys.rsa = rsaCardKey(t, examples)
	keys.p256 = ecCardKey(t, elliptic.P256(), unbase64(t, "RFC 7515 Appendix A.3 d", examples.Keys["rfc7515-a3"]["d"]))
	scalar := sha512.Sum384([]byte("cardsig end-to-end P-384 key"))
	keys.p384 = ecCardKey(t, elliptic.P384(), scalar[:])
	untrusted := sha256.Sum256([]byte("cardsig end-to-end untrusted P-256 key"))
	keys.untrusted = ecCardKey(t, elliptic.P256(), untrusted[:])
	keys.p521 = ecCardKey(t, elliptic.P521(), unbase64(t, "RFC 7515 Appendix A.4 d", examples.Keys["rfc7515-a4"]["d"]))
	for name, want := range map[string]map[string]string{"rfc7515-a3": keys.p256.jwk, "rfc7515-a4": keys.p521.jwk} {
		if got := examples.Keys[name]; got["x"] != want["x"] || got["y"] != want["y"] {
			t.Fatalf("JOSE example key %s: d gives the point (%s, %s), want the published (%s, %s)", name, want["x"], want["y"], got["x"], got["y"])
		}
	}

	ed25519JWK := examples.Keys["rfc8037-a1"]
	ed25519Private := ed25519.NewKeyFromSeed(unbase64(t, "RFC 8037 Appendix A.1 d", ed25519JWK["d"]))
	keys.ed25519 = cardKey{jwk: publicJWK(ed25519JWK), sign: func(_ testing.TB, _ string, input []byte) []byte {
		return ed25519.Sign(ed25519Private, input)
	}}

	var blank rfc8032Vector
	for _, v := range rfc8032Vectors(t) {
		if v.Label == "Blank" {
			blank = v
		}
	}
	ed448Secret := unhex(t, blank.name(), blank.SecretKey)
	ed448Public, _ := ed448Sign(ed448Secret, 0, nil, nil)
	keys.ed448 = cardKey{jwk: map[string]string{"kty": "OKP", "crv": "Ed448", "x": b64(ed448Public)},
		sign: func(_ testing.TB, _ string, input []byte) []byte {
			_, signature := ed448Sign(ed448Secret, 0, nil, input)
			return signature
		}}

	ecdh := ecdhWebcrypto(t)
	first := ecdh.TestGroups[0].Tests[0]
	if first.ID != 1 || first.Result != "valid" {
		t.Fatalf("Wycheproof ecdh_secp256k1_webcrypto_test.json: the first case is tcId %d (%s), want the valid tcId 1", first.ID, first.Result)
	}
	k1Private := new(big.Int).SetBytes(unbase64(t, "Wycheproof ECDH tcId 1 d", first.Private.D))
	keys.k1 = cardKey{jwk: map[string]string{"kty": "EC", "crv": "secp256k1", "x": first.Private.X, "y": first.Private.Y},
		sign: func(_ testing.TB, _ string, input []byte) []byte {
			return k1Sign(k1Private, input)
		}}
	return keys
}

// signEntry signs the RFC 8785 form of card (without its "signatures") under the protected header with key, and returns the JWS
// "signatures" entry.
func signEntry(t testing.TB, card string, header map[string]any, key cardKey) map[string]any {
	t.Helper()
	canonical, err := Canonical([]byte(card))
	if err != nil {
		t.Fatalf("canonicalizing the card to sign: %v", err)
	}
	headerJSON, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("encoding the protected header: %v", err)
	}
	protected := b64(headerJSON)
	alg, _ := header["alg"].(string)
	return map[string]any{"protected": protected, "signature": b64(key.sign(t, alg, []byte(protected+"."+b64(canonical))))}
}

// withSignatures returns card with a top-level "signatures" member holding entries, leaving the card's own text as it was.
func withSignatures(t testing.TB, card string, entries ...map[string]any) []byte {
	t.Helper()
	list, err := json.Marshal(append([]map[string]any{}, entries...))
	if err != nil {
		t.Fatalf("encoding the signatures: %v", err)
	}
	return []byte(strings.TrimSuffix(strings.TrimSpace(card), "}") + `,"signatures":` + string(list) + "}")
}

// reformatted re-encodes a card with its members reordered, its whitespace removed and its HTML characters escaped, which leaves the
// RFC 8785 form, and so every signature, unchanged.
func reformatted(t testing.TB, card []byte) []byte {
	t.Helper()
	var value any
	if err := json.Unmarshal(card, &value); err != nil {
		t.Fatalf("decoding the card: %v", err)
	}
	out, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding the card: %v", err)
	}
	return out
}

// TestCheckAcceptsEveryAlgorithm signs the sample card with every algorithm the package accepts and checks it through Load and Check:
// it verifies as served and after a re-encoding that keeps its canonical form, and is refused once a signed member changes.
func TestCheckAcceptsEveryAlgorithm(t *testing.T) {
	t.Parallel()
	keys := newCardKeys(t)
	cases := []struct {
		name, alg string
		key       cardKey
	}{
		{"RS256", "RS256", keys.rsa}, {"RS384", "RS384", keys.rsa}, {"RS512", "RS512", keys.rsa},
		{"PS256", "PS256", keys.rsa}, {"PS384", "PS384", keys.rsa}, {"PS512", "PS512", keys.rsa},
		{"ES256", "ES256", keys.p256}, {"ES384", "ES384", keys.p384}, {"ES512", "ES512", keys.p521},
		{"ES256K", "ES256K", keys.k1}, {"EdDSA with Ed25519", "EdDSA", keys.ed25519}, {"EdDSA with Ed448", "EdDSA", keys.ed448},
	}
	covered := map[string]bool{}
	for _, each := range cases {
		covered[each.alg] = true
		t.Run(each.name, func(t *testing.T) {
			t.Parallel()
			signers := trust(t, each.key.withKid("card-signer", ""))
			card := withSignatures(t, sampleCard, signEntry(t, sampleCard, map[string]any{"alg": each.alg, "kid": "card-signer"}, each.key))
			if ok, reason := Check(card, signers, true); !ok {
				t.Errorf("%s card: refused (%s), want it verified", each.name, reason)
			}
			if ok, reason := Check(reformatted(t, card), signers, true); !ok {
				t.Errorf("%s card re-encoded with the same canonical form: refused (%s), want it verified", each.name, reason)
			}
			tampered := bytes.Replace(card, []byte(`"version": "2.4.1"`), []byte(`"version": "2.4.2"`), 1)
			if bytes.Equal(tampered, card) {
				t.Fatalf("%s card: the version member to tamper with was not found", each.name)
			}
			if ok, reason := Check(tampered, signers, true); ok {
				t.Errorf("%s card with a changed version after signing: accepted (%s), want it refused", each.name, reason)
			}
		})
	}
	for _, alg := range slices.Sorted(slices.Values(algorithms)) {
		if !covered[alg] {
			t.Errorf("the package accepts %s, but no end-to-end case signs a card with it", alg)
		}
	}
}

// TestCheckRefuses checks the signatures a card must never be trusted on, each next to the same construction that does verify where one
// exists, so a refusal cannot come from a broken fixture.
func TestCheckRefuses(t *testing.T) {
	t.Parallel()
	keys := newCardKeys(t)
	rsaJWK, p256JWK := keys.rsa.withKid("rsa", ""), keys.p256.withKid("p256", "")
	sign := func(alg string, key cardKey, extra map[string]any) map[string]any {
		header := map[string]any{"alg": alg}
		maps.Copy(header, extra)
		return signEntry(t, sampleCard, header, key)
	}
	canonical, err := Canonical([]byte(sampleCard))
	if err != nil {
		t.Fatalf("canonicalizing the card: %v", err)
	}
	// relabel signs with signingAlg and then claims claimedAlg in the protected header, which the signature also covers.
	relabel := func(claimedAlg, signingAlg string, key cardKey) map[string]any {
		protected := b64(fmt.Appendf(nil, `{"alg":%q}`, claimedAlg))
		return map[string]any{"protected": protected, "signature": b64(key.sign(t, signingAlg, []byte(protected+"."+b64(canonical))))}
	}
	hsHeader := b64([]byte(`{"alg":"HS256"}`))
	mac := hmac.New(sha256.New, unbase64(t, "RSA modulus", rsaJWK["n"]))
	mac.Write([]byte(hsHeader + "." + b64(canonical)))
	noneHeader := b64([]byte(`{"alg":"none"}`))
	otherCard := strings.Replace(sampleCard, `"2.4.1"`, `"9.9.9"`, 1)

	type refusal struct {
		what    string
		card    []byte
		signers Signers
	}
	refusals := []refusal{
		{"alg none with an empty signature", withSignatures(t, sampleCard, map[string]any{"protected": noneHeader, "signature": ""}),
			trust(t, rsaJWK)},
		{"alg none with a signature", withSignatures(t, sampleCard, map[string]any{"protected": noneHeader, "signature": b64([]byte("x"))}),
			trust(t, rsaJWK)},
		{"HS256 keyed with the trusted RSA modulus", withSignatures(t, sampleCard, map[string]any{"protected": hsHeader,
			"signature": b64(mac.Sum(nil))}), trust(t, rsaJWK)},
		{"ES256 claimed over an RS256 signature, only the RSA key trusted", withSignatures(t, sampleCard,
			relabel("ES256", "RS256", keys.rsa)), trust(t, rsaJWK)},
		{"RS256 claimed over an ES256 signature, only the P-256 key trusted", withSignatures(t, sampleCard,
			relabel("RS256", "ES256", keys.p256)), trust(t, p256JWK)},
		{"EdDSA claimed over an ES256 signature, only the P-256 key trusted", withSignatures(t, sampleCard,
			relabel("EdDSA", "ES256", keys.p256)), trust(t, p256JWK)},
		{"PS256 claimed over an RS256 signature", withSignatures(t, sampleCard, relabel("PS256", "RS256", keys.rsa)), trust(t, rsaJWK)},
		{"RS384 claimed over an RS256 signature", withSignatures(t, sampleCard, relabel("RS384", "RS256", keys.rsa)), trust(t, rsaJWK)},
		{"ES384 claimed over an ES256 signature by the P-256 key", withSignatures(t, sampleCard, relabel("ES384", "ES256", keys.p256)),
			trust(t, p256JWK)},
		{"ES256K claimed over an ES256 signature by the P-256 key", withSignatures(t, sampleCard, relabel("ES256K", "ES256", keys.p256)),
			trust(t, p256JWK)},
		{"ES256 claimed over an ES256K signature by the secp256k1 key", withSignatures(t, sampleCard, relabel("ES256", "ES256K", keys.k1)),
			trust(t, keys.k1.withKid("k1", ""))},
		{"a valid RS256 signature for a key pinned to RS384", withSignatures(t, sampleCard, sign("RS256", keys.rsa, nil)),
			trust(t, keys.rsa.withKid("rsa", "RS384"))},
		{"a valid signature naming the unknown critical header exp", withSignatures(t, sampleCard,
			sign("ES256", keys.p256, map[string]any{"crit": []string{"exp"}, "exp": 1363284000})), trust(t, p256JWK)},
		{"a valid signature with an empty critical list", withSignatures(t, sampleCard, sign("ES256", keys.p256, map[string]any{"crit": []string{}})),
			trust(t, p256JWK)},
		{"a valid signature for a key marked for encryption", withSignatures(t, sampleCard, sign("ES256", keys.p256, nil)),
			trust(t, map[string]string{"kty": "EC", "crv": "P-256", "x": p256JWK["x"], "y": p256JWK["y"], "use": "enc"})},
		{"a signature over another card", withSignatures(t, sampleCard, signEntry(t, otherCard, map[string]any{"alg": "ES256"}, keys.p256)),
			trust(t, p256JWK)},
		{"a signature by an untrusted key naming the trusted kid", withSignatures(t, sampleCard,
			sign("ES256", keys.untrusted, map[string]any{"kid": "p256"})), trust(t, p256JWK)},
		{"a protected header that is not base64url", withSignatures(t, sampleCard, map[string]any{"protected": "e30*",
			"signature": sign("ES256", keys.p256, nil)["signature"]}), trust(t, p256JWK)},
		{"a protected header that is not a JSON object", withSignatures(t, sampleCard, map[string]any{"protected": b64([]byte(`["ES256"]`)),
			"signature": sign("ES256", keys.p256, nil)["signature"]}), trust(t, p256JWK)},
	}
	// RFC 7517 section 4.3 key_ops: a key whose operations leave out "verify", or whose list is malformed, is not used.
	for _, ops := range []string{`["sign"]`, `[]`, `"verify"`} {
		jwks := fmt.Sprintf(`{"keys":[{"kty":"EC","crv":"P-256","x":%q,"y":%q,"key_ops":%s}]}`, p256JWK["x"], p256JWK["y"], ops)
		signers, err := Load(jwks)
		if err != nil {
			t.Fatalf("loading %s: %v", jwks, err)
		}
		refusals = append(refusals, refusal{"a valid signature for a key with key_ops " + ops,
			withSignatures(t, sampleCard, sign("ES256", keys.p256, nil)), signers})
	}
	// Only the first maxSignatures entries are checked, so a valid signature after them is never reached.
	wrong := signEntry(t, otherCard, map[string]any{"alg": "ES256", "kid": "p256"}, keys.p256)
	valid := sign("ES256", keys.p256, map[string]any{"kid": "p256"})
	crowded := func(at int) []map[string]any {
		entries := slices.Repeat([]map[string]any{wrong}, maxSignatures)
		return slices.Insert(entries, at, valid)
	}
	refusals = append(refusals, refusal{fmt.Sprintf("a valid signature after %d failing ones", maxSignatures),
		withSignatures(t, sampleCard, crowded(maxSignatures)...), trust(t, p256JWK)})
	for _, each := range refusals {
		if ok, reason := Check(each.card, each.signers, false); ok {
			t.Errorf("card with %s: accepted (%s), want it refused", each.what, reason)
		}
	}

	acceptances := []refusal{
		{"a valid RS256 signature for a key pinned to RS256", withSignatures(t, sampleCard, sign("RS256", keys.rsa, nil)),
			trust(t, keys.rsa.withKid("rsa", "RS256"))},
		{"a valid signature without a critical header", withSignatures(t, sampleCard, sign("ES256", keys.p256, nil)), trust(t, p256JWK)},
		{"a valid signature for a key marked for signing", withSignatures(t, sampleCard, sign("ES256", keys.p256, nil)),
			trust(t, map[string]string{"kty": "EC", "crv": "P-256", "x": p256JWK["x"], "y": p256JWK["y"], "use": "sig"})},
		{"a valid signature whose kid names another trusted key", withSignatures(t, sampleCard,
			sign("ES256", keys.p256, map[string]any{"kid": "rsa"})), trust(t, rsaJWK, p256JWK)},
		{"a valid signature for a key without a kid", withSignatures(t, sampleCard, sign("ES256", keys.p256, nil)), trust(t, keys.p256.jwk)},
		{fmt.Sprintf("a valid signature as entry %d after %d failing ones", maxSignatures, maxSignatures-1),
			withSignatures(t, sampleCard, crowded(maxSignatures - 1)[:maxSignatures]...), trust(t, p256JWK)},
		{"a valid signature next to a forged one", withSignatures(t, sampleCard, wrong, valid), trust(t, p256JWK)},
	}
	keyOps, err := Load(fmt.Sprintf(`{"keys":[{"kty":"EC","crv":"P-256","x":%q,"y":%q,"key_ops":["sign","verify"]}]}`, p256JWK["x"],
		p256JWK["y"]))
	if err != nil {
		t.Fatalf("loading a key with key_ops: %v", err)
	}
	acceptances = append(acceptances, refusal{`a valid signature for a key with key_ops ["sign","verify"]`,
		withSignatures(t, sampleCard, sign("ES256", keys.p256, nil)), keyOps})
	for _, each := range acceptances {
		if ok, reason := Check(each.card, each.signers, true); !ok {
			t.Errorf("card with %s: refused (%s), want it verified", each.what, reason)
		}
	}
}

// TestCheckUnprotectedHeader checks the optional unprotected "header" member of a JWS entry (RFC 7515 section 7.2.1). The JOSE Header is
// the union of both headers, which must be JSON objects with disjoint names (section 5.2 step 3), and "crit" must be integrity protected
// (section 4.1.11), so an entry breaking either rule is invalid however good its signature. The fix these refusals need in verifyEntry
// is proposed in _work/notes/w5/seams/TW1-cardsig-unprotected-header.md.
func TestCheckUnprotectedHeader(t *testing.T) {
	t.Parallel()
	keys := newCardKeys(t)
	signers := trust(t, keys.p256.withKid("p256", ""))
	entry := func(header any) map[string]any {
		out := signEntry(t, sampleCard, map[string]any{"alg": "ES256"}, keys.p256)
		out["header"] = header
		return out
	}
	refusals := []struct {
		what   string
		header any
	}{
		{"an unknown critical header in the unprotected header", map[string]any{"crit": []string{"exp"}, "exp": 1363284000}},
		{"alg repeated in the unprotected header", map[string]any{"alg": "ES256"}},
		{"an unprotected header that is not a JSON object", "p256"},
	}
	for _, each := range refusals {
		if ok, reason := Check(withSignatures(t, sampleCard, entry(each.header)), signers, false); ok {
			t.Errorf("RFC 7515 sections 4.1.11 and 5.2, entry with %s: accepted (%s), want it refused (see "+
				"_work/notes/w5/seams/TW1-cardsig-unprotected-header.md)", each.what, reason)
		}
	}
	// The shape of RFC 7515 Appendix A.6: the kid travels in the unprotected header.
	if ok, reason := Check(withSignatures(t, sampleCard, entry(map[string]any{"kid": "p256"})), signers, true); !ok {
		t.Errorf("entry with its kid in the unprotected header: refused (%s), want it verified", reason)
	}
}

// TestCheckPolicy checks the trust decisions Check makes around verification: what happens without a card, without trust anchors,
// without signatures, and with a forged signature when signatures are not required.
func TestCheckPolicy(t *testing.T) {
	t.Parallel()
	keys := newCardKeys(t)
	signers := trust(t, keys.p256.withKid("p256", ""))
	signed := withSignatures(t, sampleCard, signEntry(t, sampleCard, map[string]any{"alg": "ES256"}, keys.p256))
	forged := withSignatures(t, sampleCard, signEntry(t, sampleCard, map[string]any{"alg": "ES256"}, keys.untrusted))
	cases := []struct {
		what    string
		card    []byte
		signers Signers
		require bool
		want    bool
	}{
		{"no card, signatures not required", nil, signers, false, true},
		{"no card, signatures required", nil, signers, true, false},
		{"a card that is not a JSON object, signatures not required", []byte(`[1]`), signers, false, true},
		{"a card that is not a JSON object, signatures required", []byte(`[1]`), signers, true, false},
		{"no trust anchors, unsigned card", []byte(sampleCard), nil, false, true},
		{"no trust anchors, signed card", signed, nil, false, true},
		{"no trust anchors, signatures required", signed, nil, true, false},
		{"unsigned card, signatures not required", []byte(sampleCard), signers, false, true},
		{"unsigned card, signatures required", []byte(sampleCard), signers, true, false},
		{"an empty signature list, signatures required", withSignatures(t, sampleCard), signers, true, false},
		{"a forged signature, signatures not required", forged, signers, false, false},
		{"a valid signature, signatures not required", signed, signers, false, true},
		{"a valid signature, signatures required", signed, signers, true, true},
		{"a valid signature on a card that does not canonicalize", []byte(strings.TrimSuffix(string(signed), "}") + `,"name":"duplicate"}`),
			signers, false, false},
	}
	for _, each := range cases {
		if ok, reason := Check(each.card, each.signers, each.require); ok != each.want {
			t.Errorf("%s: Check returned %v (%s), want %v", each.what, ok, reason, each.want)
		}
	}
}

// TestLoad checks how trust anchors are read: inline or from a file (with or without a UTF-8 byte order mark), every key member the
// verifier reads, a key without a kid kept under its own handle, and the inputs that are not a usable JWKS.
func TestLoad(t *testing.T) {
	t.Parallel()
	jwks := `{"keys":[
		{"kty":"EC","crv":"P-256","kid":"one","use":"sig","alg":"ES256","key_ops":["verify"],"x":"AA","y":"AQ"},
		{"kty":"RSA","n":"AQAB","e":"AQAB"},
		"not a key",
		{"kty":"OKP","crv":"Ed448","kid":"","x":"Ag","key_ops":"verify"}
	]}`
	check := func(source string, signers Signers, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", source, err)
		}
		want := Signers{
			"one":         {Kty: "EC", Crv: "P-256", Use: "sig", Alg: "ES256", Pinned: true, Ops: []string{"verify"}, X: "AA", Y: "AQ"},
			"\x00nokid-1": {Kty: "RSA", N: "AQAB", E: "AQAB"},
			"\x00nokid-3": {Kty: "OKP", Crv: "Ed448", Ops: []string{}, X: "Ag"},
		}
		if len(signers) != len(want) {
			t.Fatalf("%s: loaded %d signers, want %d", source, len(signers), len(want))
		}
		for id, key := range want {
			got, ok := signers[id]
			if !ok || got.Kty != key.Kty || got.Crv != key.Crv || got.Use != key.Use || got.Alg != key.Alg || got.Pinned != key.Pinned ||
				!slices.Equal(got.Ops, key.Ops) || (got.Ops == nil) != (key.Ops == nil) || got.N != key.N || got.E != key.E ||
				got.X != key.X || got.Y != key.Y {
				t.Errorf("%s: signer %q = %+v, want %+v", source, id, got, key)
			}
		}
	}
	signers, err := Load("  " + jwks + "\n")
	check("inline JWKS", signers, err)
	path := filepath.Join(t.TempDir(), "signers.json")
	if err := os.WriteFile(path, []byte("\xef\xbb\xbf"+jwks), 0o600); err != nil {
		t.Fatalf("writing the JWKS file: %v", err)
	}
	signers, err = Load(path)
	check("JWKS file with a byte order mark", signers, err)

	if signers, err := Load(" \n"); signers != nil || err != nil {
		t.Errorf("blank trust anchors: got %v (%v), want no signers and no error", signers, err)
	}
	for _, bad := range []string{filepath.Join(t.TempDir(), "missing.json"), `{"keys":`, `{}`, `{"keys":{}}`, `{"keys":null}`} {
		if signers, err := Load(bad); err == nil {
			t.Errorf("trust anchors %q: loaded %v, want an error", bad, signers)
		}
	}
}
