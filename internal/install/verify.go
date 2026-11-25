package install

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Suffix of the file beside a signed file that holds its signature
const SignatureSuffix = ".sig"

// Whether this build carries a key to check the signature of a release with; without one a release is checked by its digests alone
func Keyed() bool {
	return len(trusted) > 0
}

// What this build checks a release by, as a person reads it
func Checked() string {
	if Keyed() {
		return "Releases are checked by the signature of their checksums, made with a key this build trusts, and by their digests."
	}
	return "This build carries no key to check the signature of a release with, so releases are checked by their digests alone."
}

// Checks the signature of data, published at the time: base64 as cosign writes it, of ECDSA P-256 over the SHA-256 of the data or of
// Ed25519 over the data, made by a key this build trusts that was not retired by then. An error a person reads when no such key made it
func Verify(what string, data, signature []byte, published time.Time) error {
	if !Keyed() {
		return fmt.Errorf("This build carries no key to check the signature of %s with.", what)
	}
	text := strings.TrimSpace(string(signature))
	if text == "" {
		return fmt.Errorf("The signature of %s is empty, so it was not trusted.", what)
	}
	sig, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return fmt.Errorf("The signature of %s is not base64, so it was not trusted.", what)
	}
	digest := sha256.Sum256(data)
	var retired bool
	var broken []string
	for _, key := range trusted {
		public, err := parseKey(key.PEM)
		if err != nil {
			broken = append(broken, fmt.Sprintf("the key added %s does not read: %v", key.Added.Format(time.DateOnly), err))
			continue
		}
		var ok bool
		switch k := public.(type) {
		case *ecdsa.PublicKey:
			ok = ecdsa.VerifyASN1(k, digest[:], sig)
		case ed25519.PublicKey:
			ok = len(sig) == ed25519.SignatureSize && ed25519.Verify(k, data, sig)
		}
		if !ok {
			continue
		}
		if !key.Retired.IsZero() && !published.IsZero() && published.After(key.Retired) {
			retired = true
			continue
		}
		return nil
	}
	switch {
	case retired:
		return fmt.Errorf("The signature of %s was made with a key this build retired before it was published, so it was not trusted.", what)
	case len(broken) == len(trusted):
		return fmt.Errorf("No key this build trusts reads (%s), so the signature of %s can't be checked.", strings.Join(broken, "; "), what)
	}
	return fmt.Errorf("The signature of %s was not made by a key this build trusts, so it was not trusted.", what)
}

// Public key of PKIX PEM, ECDSA P-256 or Ed25519
func parseKey(text string) (any, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("it is no PEM")
	}
	public, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	switch k := public.(type) {
	case *ecdsa.PublicKey:
		if k.Curve.Params().Name != "P-256" {
			return nil, fmt.Errorf("an ECDSA key of %s rather than P-256", k.Curve.Params().Name)
		}
		return k, nil
	case ed25519.PublicKey:
		return k, nil
	}
	return nil, fmt.Errorf("a %T rather than ECDSA P-256 or Ed25519", public)
}
