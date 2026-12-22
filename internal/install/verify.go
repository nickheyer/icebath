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

// SignatureSuffix is the file extension for detached signature files.
const SignatureSuffix = ".sig"

// Keyed reports whether this build includes any trusted release-signing keys.
func Keyed() bool {
	return len(trusted()) > 0
}

// Checked returns a user-facing summary of how this build verifies releases.
func Checked() string {
	if Keyed() {
		return "Releases are verified using trusted signatures on their checksums and SHA-256 digests."
	}
	return "This build includes no release signing key, so releases are verified by digest alone."
}

// Verify validates signature over data against non-retired trusted ECDSA P-256 or Ed25519 keys at published time.
func Verify(what string, data, signature []byte, published time.Time) error {
	if !Keyed() {
		return fmt.Errorf("This build does not include a signing key to verify %s.", what)
	}
	text := strings.TrimSpace(string(signature))
	if text == "" {
		return fmt.Errorf("Signature for %s is empty and untrusted.", what)
	}
	sig, err := base64.StdEncoding.DecodeString(text)
	if err != nil {
		return fmt.Errorf("Signature for %s is not valid base64 and untrusted.", what)
	}
	digest := sha256.Sum256(data)
	var retired bool
	var broken []string
	keys := trusted()
	for _, key := range keys {
		public, err := parseKey(key.PEM)
		if err != nil {
			broken = append(broken, fmt.Sprintf("key added %s is invalid: %v", key.Added.Format(time.DateOnly), err))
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
		return fmt.Errorf("%s was signed with a key retired before its publication date and is untrusted.", what)
	case len(broken) == len(keys):
		return fmt.Errorf("All trusted keys failed to parse (%s); cannot verify %s.", strings.Join(broken, "; "), what)
	}
	return fmt.Errorf("%s is not signed by a trusted key.", what)
}

// parseKey decodes a PKIX PEM ECDSA P-256 or Ed25519 public key.
func parseKey(text string) (any, error) {
	block, _ := pem.Decode([]byte(text))
	if block == nil {
		return nil, errors.New("not valid PEM")
	}
	public, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	switch k := public.(type) {
	case *ecdsa.PublicKey:
		if k.Curve.Params().Name != "P-256" {
			return nil, fmt.Errorf("The release signing key uses the ECDSA curve %s, and icebath accepts only P-256.", k.Curve.Params().Name)
		}
		return k, nil
	case ed25519.PublicKey:
		return k, nil
	}
	return nil, fmt.Errorf("unsupported key type %T; expected ECDSA P-256 or Ed25519", public)
}
