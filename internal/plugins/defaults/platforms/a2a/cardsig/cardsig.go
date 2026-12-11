// Package cardsig verifies A2A Agent Card signatures (A2A v1.0 section 8.4): a JWS (RFC 7515) with a detached payload over the RFC 8785
// canonical form of the card without its "signatures" member. An unverified card is attacker-controlled data, so once trust anchors are
// configured a card whose signature does not verify against one of them is refused.
package cardsig

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"
)

// maxSignatures bounds how many "signatures" entries of one card are checked, so a hostile card cannot spend minutes of CPU on
// thousands of entries. Real cards carry one signature per signer.
const maxSignatures = 32

// Key is a trusted JSON Web Key (RFC 7517) reduced to the members signature verification reads.
type Key struct {
	// Key type, curve, and intended use ("sig" or "enc", blank when the key does not say)
	Kty, Crv, Use string
	// Algorithm the key is pinned to, and whether it carried an "alg" member at all
	Alg    string
	Pinned bool
	// Operations the key permits, nil when it does not limit them
	Ops []string
	// Base64url members: the RSA modulus and exponent, and the EC or OKP coordinates
	N, E, X, Y string
}

// Signers maps a key ID to a trusted key. A key without a "kid" is kept under a synthetic handle and is still tried.
type Signers map[string]Key

// algorithms lists the JWS algorithms a card signature may use. "none" and the symmetric HS* family are never accepted: card keys are
// public, so an HMAC "verification" would accept anyone who knows the public key.
var algorithms = map[string]bool{"RS256": true, "RS384": true, "RS512": true, "PS256": true, "PS384": true, "PS512": true,
	"ES256": true, "ES256K": true, "ES384": true, "ES512": true, "EdDSA": true}

// textMember reads the JSON string member name of object, or "" with false when it is missing or not a string.
func textMember(object map[string]json.RawMessage, name string) (string, bool) {
	raw, ok := object[name]
	if !ok {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

// keyOf reads one JWKS entry.
func keyOf(object map[string]json.RawMessage) Key {
	text := func(name string) string {
		value, _ := textMember(object, name)
		return value
	}
	key := Key{Kty: text("kty"), Crv: text("crv"), Use: text("use"), N: text("n"), E: text("e"), X: text("x"), Y: text("y")}
	key.Alg, key.Pinned = textMember(object, "alg")
	if raw, ok := object["key_ops"]; ok {
		// A malformed operation list permits nothing rather than everything.
		if json.Unmarshal(raw, &key.Ops) != nil {
			key.Ops = []string{}
		}
	}
	return key
}

// Load parses trust anchors: an inline JWKS object ({"keys": [...]}) or the path to a file holding one. Blank input gives no signers. An
// error says why the value is unusable; callers treat that as no signers, so a misconfiguration fails inert rather than blocking every
// peer, unless signatures are required.
func Load(raw string) (Signers, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	text := []byte(raw)
	if !strings.HasPrefix(raw, "{") {
		read, err := os.ReadFile(raw)
		if err != nil {
			return nil, fmt.Errorf("the trusted signers file %s could not be read: %w", raw, err)
		}
		text = []byte(strings.TrimPrefix(string(read), "\xef\xbb\xbf"))
	}
	var set map[string]json.RawMessage
	if err := json.Unmarshal(text, &set); err != nil {
		return nil, fmt.Errorf("the trusted signers are not a valid JWKS JSON object: %w", err)
	}
	var keys []json.RawMessage
	if json.Unmarshal(set["keys"], &keys) != nil || keys == nil {
		return nil, errors.New(`the trusted signers must be a JWKS object with a "keys" array`)
	}
	out := Signers{}
	for i, each := range keys {
		var object map[string]json.RawMessage
		if json.Unmarshal(each, &object) != nil || object == nil {
			continue
		}
		id, _ := textMember(object, "kid")
		if id == "" {
			id = "\x00nokid-" + strconv.Itoa(i)
		}
		out[id] = keyOf(object)
	}
	return out, nil
}

// Check reports whether a peer's card may be trusted and why. raw is the card as served, or nil when it could not be fetched.
//   - With no signers configured nothing can be verified, so the card is accepted, unless require asks for a verification that is
//     impossible.
//   - A card that carries signatures must have one that verifies against a signer, even when require is off: a present but invalid
//     signature is the forged-card attack and is never accepted silently.
//   - An unsigned card is refused only when require is on.
func Check(raw []byte, signers Signers, require bool) (bool, string) {
	if raw == nil {
		return !require, "the Agent Card could not be fetched, so no signature can be verified"
	}
	var card map[string]json.RawMessage
	if err := json.Unmarshal(raw, &card); err != nil || card == nil {
		return !require, "the Agent Card is not a JSON object, so no signature can be verified"
	}
	var signatures []json.RawMessage
	json.Unmarshal(card["signatures"], &signatures)
	signed := len(signatures) > 0
	if len(signers) == 0 {
		switch {
		case require:
			return false, "signed cards are required but no trusted signers are configured"
		case signed:
			log.Warn().Msg("A peer's A2A Agent Card carries a signature, but no trusted signers are configured, so it was not verified")
			return true, "unverified: no trusted signers configured"
		}
		return true, "no signature to verify"
	}
	if !signed {
		if require {
			return false, "the card has no signatures and trusted signers are configured"
		}
		return true, "unsigned card accepted because signed cards are not required"
	}
	canonical, err := Canonical(raw)
	if err != nil {
		return false, "the card could not be canonicalized: " + err.Error()
	}
	payload := base64.RawURLEncoding.EncodeToString(canonical)
	for _, each := range signatures[:min(len(signatures), maxSignatures)] {
		var entry map[string]json.RawMessage
		if json.Unmarshal(each, &entry) == nil && verifyEntry(entry, payload, signers) {
			return true, "signature verified against a trusted signer"
		}
	}
	return false, "no signature verified against a trusted signer (forged card or unknown key)"
}

// decode reads base64url text with or without padding.
func decode(text string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(text, "="))
}

// verifyEntry checks one JWS "signatures" entry against the signers. The kid in the protected header is chosen by the card author, so
// it is only a hint: the matching key is tried first, then every other trusted key. Each try is a real signature check against a key the
// operator configured, so a forged kid cannot help an attacker.
func verifyEntry(entry map[string]json.RawMessage, payload string, signers Signers) bool {
	protected, _ := textMember(entry, "protected")
	signed, _ := textMember(entry, "signature")
	if protected == "" || signed == "" {
		return false
	}
	headerJSON, err := decode(protected)
	if err != nil {
		return false
	}
	signature, err := decode(signed)
	if err != nil {
		return false
	}
	var header map[string]json.RawMessage
	if json.Unmarshal(headerJSON, &header) != nil || header == nil {
		return false
	}
	// RFC 7515 section 4.1.11: a JWS naming critical extensions the recipient does not understand is refused, and this verifier
	// understands none.
	if _, critical := header["crit"]; critical {
		return false
	}
	alg, _ := textMember(header, "alg")
	if !algorithms[alg] {
		return false
	}
	kid, _ := textMember(header, "kid")
	// RFC 7515 section 5.2 step 3: the JOSE Header is the union of the protected header and the optional unprotected "header" member,
	// both complete JSON objects whose names do not overlap. "crit" must be integrity protected (section 4.1.11), so an unprotected one
	// makes the JWS invalid.
	if raw, present := entry["header"]; present {
		var unprotected map[string]json.RawMessage
		if json.Unmarshal(raw, &unprotected) != nil || unprotected == nil {
			return false
		}
		for name := range unprotected {
			if _, both := header[name]; both || name == "crit" {
				return false
			}
		}
		if kid == "" {
			kid, _ = textMember(unprotected, "kid")
		}
	}
	input := []byte(protected + "." + payload)
	candidates := make([]Key, 0, len(signers))
	if key, ok := signers[kid]; ok && kid != "" {
		candidates = append(candidates, key)
	}
	for id, key := range signers {
		if id != kid || kid == "" {
			candidates = append(candidates, key)
		}
	}
	for _, key := range candidates {
		// A key pinned to another algorithm, marked for encryption, or not permitted to verify is never used for a signature.
		if key.Pinned && key.Alg != alg || key.Use != "" && key.Use != "sig" || key.Ops != nil && !slices.Contains(key.Ops, "verify") {
			continue
		}
		ok, err := verifyWith(key, alg, input, signature)
		if err != nil {
			// A configured key that cannot be used is a configuration error worth seeing, but another key may still verify.
			log.Warn().Err(err).Str("kid", kid).Msg("A trusted A2A signer could not verify an Agent Card signature")
			continue
		}
		if ok {
			return true
		}
	}
	return false
}

// hashFor returns the digest algorithm an RS, PS or ES algorithm name carries.
func hashFor(alg string) crypto.Hash {
	switch {
	case strings.HasSuffix(alg, "384"):
		return crypto.SHA384
	case strings.HasSuffix(alg, "512"):
		return crypto.SHA512
	}
	return crypto.SHA256
}

// digest hashes input with hash.
func digest(hash crypto.Hash, input []byte) []byte {
	switch hash {
	case crypto.SHA384:
		sum := sha512.Sum384(input)
		return sum[:]
	case crypto.SHA512:
		sum := sha512.Sum512(input)
		return sum[:]
	}
	sum := sha256.Sum256(input)
	return sum[:]
}

// field decodes a base64url JWK member.
func field(name, text string) ([]byte, error) {
	if text == "" {
		return nil, fmt.Errorf("the JWK has no %q member", name)
	}
	value, err := decode(text)
	if err != nil {
		return nil, fmt.Errorf("the JWK member %q is not base64url: %w", name, err)
	}
	return value, nil
}

// curves gives the JWS curve name and coordinate size each ES algorithm requires (RFC 7518 section 3.4, RFC 8812 section 3.2).
var curves = map[string]struct {
	name string
	size int
}{"ES256": {"P-256", 32}, "ES384": {"P-384", 48}, "ES512": {"P-521", 66}, "ES256K": {"secp256k1", 32}}

// verifyWith checks signature over input with key under alg. An error means the key itself is unusable for alg.
func verifyWith(key Key, alg string, input, signature []byte) (bool, error) {
	switch {
	case strings.HasPrefix(alg, "RS") || strings.HasPrefix(alg, "PS"):
		if key.Kty != "RSA" {
			return false, fmt.Errorf("an %s signature needs an RSA key, not %q", alg, key.Kty)
		}
		n, err := field("n", key.N)
		if err != nil {
			return false, err
		}
		e, err := field("e", key.E)
		if err != nil {
			return false, err
		}
		exponent := new(big.Int).SetBytes(e)
		if !exponent.IsInt64() || exponent.Int64() < 3 || exponent.Int64() > 1<<31-1 {
			return false, errors.New("the RSA key has an unusable public exponent")
		}
		public := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(exponent.Int64())}
		hash := hashFor(alg)
		if strings.HasPrefix(alg, "RS") {
			return rsa.VerifyPKCS1v15(public, hash, digest(hash, input), signature) == nil, nil
		}
		return rsa.VerifyPSS(public, hash, digest(hash, input), signature, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) == nil, nil
	case strings.HasPrefix(alg, "ES"):
		if key.Kty != "EC" {
			return false, fmt.Errorf("an %s signature needs an EC key, not %q", alg, key.Kty)
		}
		want := curves[alg]
		if key.Crv != want.name {
			return false, fmt.Errorf("an %s signature needs a %s key, not %q", alg, want.name, key.Crv)
		}
		x, err := field("x", key.X)
		if err != nil {
			return false, err
		}
		y, err := field("y", key.Y)
		if err != nil {
			return false, err
		}
		if len(x) != want.size || len(y) != want.size {
			return false, fmt.Errorf("the %s key coordinates must be %d bytes", want.name, want.size)
		}
		// JWS carries the fixed-width R || S concatenation, never DER.
		if len(signature) != 2*want.size {
			return false, nil
		}
		r, s := new(big.Int).SetBytes(signature[:want.size]), new(big.Int).SetBytes(signature[want.size:])
		hashed := digest(hashFor(alg), input)
		if alg == "ES256K" {
			public, err := newK1Key(x, y)
			if err != nil {
				return false, err
			}
			return public.verify(hashed, r, s), nil
		}
		curve := map[string]elliptic.Curve{"ES256": elliptic.P256(), "ES384": elliptic.P384(), "ES512": elliptic.P521()}[alg]
		public, err := ecdsa.ParseUncompressedPublicKey(curve, append(append([]byte{4}, x...), y...))
		if err != nil {
			return false, fmt.Errorf("the %s key is not a valid curve point: %w", want.name, err)
		}
		return ecdsa.Verify(public, hashed, r, s), nil
	case alg == "EdDSA":
		if key.Kty != "OKP" {
			return false, fmt.Errorf("an EdDSA signature needs an OKP key, not %q", key.Kty)
		}
		x, err := field("x", key.X)
		if err != nil {
			return false, err
		}
		switch key.Crv {
		case "Ed25519":
			if len(x) != ed25519.PublicKeySize {
				return false, errors.New("the Ed25519 key must be 32 bytes")
			}
			return ed25519.Verify(ed25519.PublicKey(x), input, signature), nil
		case "Ed448":
			public, err := newEd448Key(x)
			if err != nil {
				return false, err
			}
			return public.verify(input, signature), nil
		}
		return false, fmt.Errorf("an EdDSA signature needs an Ed25519 or Ed448 key, not %q", key.Crv)
	}
	return false, fmt.Errorf("the algorithm %s is not supported", alg)
}
